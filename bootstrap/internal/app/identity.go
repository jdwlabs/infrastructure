package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/discovery"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

// proxmoxVMs says which machine a VMID is.
type proxmoxVMs interface {
	VMUUID(ctx context.Context, vmid int) (uuid string, exists bool, err error)
}

// sshProxmoxVMs asks the Proxmox hosts of the tfvars.
type sshProxmoxVMs struct{ cfg *types.Config }

func (p sshProxmoxVMs) VMUUID(ctx context.Context, vmid int) (string, bool, error) {
	scanner := discovery.NewScanner(p.cfg.ProxmoxSSHUser, p.cfg.ProxmoxNodeIPs, p.cfg.InsecureSSH)
	defer scanner.Close()
	if p.cfg.ProxmoxSSHKeyPath != "" {
		if err := scanner.SetPrivateKey(p.cfg.ProxmoxSSHKeyPath); err != nil {
			return "", false, err
		}
	}
	return scanner.VMUUID(ctx, vmid)
}

func (app *App) proxmoxAPI() proxmoxVMs {
	if app.proxmox != nil {
		return app.proxmox
	}
	return sshProxmoxVMs{app.Cfg}
}

// errIdentity marks a node that could not be proved to be the VM it stands for.
// No flag lets a removal past it.
var errIdentity = errors.New("cannot prove which machine this is")

// machineProbeTimeout bounds each question to the machine at an address.
var machineProbeTimeout = 20 * time.Second

// nodeIdentity is what is known of the node recorded for a VM.
type nodeIdentity struct {
	// name is the Kubernetes node proved to be the VM.
	name string
	// lookupErr says why there is no name; kubectl.ErrNodeGone if none is needed.
	lookupErr error
	// confirmed: the machine at the address said over Talos that it is the VM.
	confirmed bool
}

// identifyNode proves that what is recorded at ip for vmid is that VM, before
// anything is done by the address. The proof is the SMBIOS UUID Proxmox holds
// for the VM, against the one the Kubernetes node and the machine report. nodes
// is nil for a caller that only drains. It only reads.
func (app *App) identifyNode(
	ctx context.Context,
	k8sClient *kubectl.Client,
	nodes removalTalos,
	vmid types.VMID,
	ip net.IP,
	recorded []net.IP,
) (nodeIdentity, error) {
	refuse := func(format string, args ...any) (nodeIdentity, error) {
		return nodeIdentity{}, fmt.Errorf("%w: VMID %d, recorded at %s: "+format+
			". Nothing was done to what is there; check the VM's address and the bootstrap record",
			append([]any{errIdentity, vmid, ip}, args...)...)
	}

	name, lookupErr := k8sClient.NodeToDrain(ctx, ip, recorded)
	if err := ctx.Err(); err != nil {
		return nodeIdentity{}, err
	}
	gone := errors.Is(lookupErr, kubectl.ErrNodeGone)
	id := nodeIdentity{name: name, lookupErr: lookupErr}
	// With no node to drain and nothing else to do, a failed lookup is a failed drain.
	if nodes == nil && lookupErr != nil && !gone {
		return id, nil
	}

	uuid, exists, err := app.proxmoxAPI().VMUUID(ctx, int(vmid))
	if err != nil {
		return refuse("the VM's identity could not be read from Proxmox: %w", err)
	}
	listed := "no Kubernetes node is listed there"
	if name != "" {
		listed = "Kubernetes node " + name + " is listed there"
	}

	if nodes != nil {
		probeCtx, cancel := context.WithTimeout(ctx, machineProbeTimeout)
		machine, machineErr := nodes.SystemUUID(probeCtx, ip)
		cancel()
		switch {
		case machineErr == nil && !exists:
			return refuse("Proxmox has no such VM, yet a server answers there with system UUID %s (%s)", machine, listed)
		case machineErr == nil && !strings.EqualFold(machine, uuid):
			return refuse("the server answering there is another one: system UUID %q, the VM has %q (%s)", machine, uuid, listed)
		case machineErr == nil:
			id.confirmed = true
		default:
			// A node that answers but will not say what it is must not be taken for absent.
			probeCtx, cancel := context.WithTimeout(ctx, machineProbeTimeout)
			_, versionErr := nodes.NodeVersion(probeCtx, ip)
			cancel()
			if versionErr == nil {
				return refuse("a server answers there but its system UUID could not be read: %w", machineErr)
			}
		}
		if err := ctx.Err(); err != nil {
			return nodeIdentity{}, err
		}
	}

	switch {
	case lookupErr == nil:
		if !exists {
			return refuse("Proxmox has no such VM, yet node %s is listed there; if that is the VM's leftover, "+
				"run `kubectl --context %s delete node %s` first", name, app.Cfg.ClusterName, name)
		}
		uuids, err := k8sClient.NodeSystemUUIDs(ctx)
		if err != nil {
			return refuse("the system UUID of node %s could not be read: %w", name, err)
		}
		if !strings.EqualFold(uuids[name], uuid) {
			return refuse("node %s listed there is not the VM: system UUID %q, the VM has %q", name, uuids[name], uuid)
		}
	case gone && exists:
		// Gone only if no listed node is the VM under some other address.
		uuids, err := k8sClient.NodeSystemUUIDs(ctx)
		if err != nil {
			return refuse("the system UUIDs of the nodes could not be read: %w", err)
		}
		for node, other := range uuids {
			if other == "" {
				return refuse("node %s reports no system UUID, so it may be the VM", node)
			}
			if strings.EqualFold(other, uuid) {
				return refuse("the VM's node is %s, which is listed under another address", node)
			}
		}
	case !gone && !id.confirmed:
		return refuse("no node could be matched and the machine did not answer: %w", lookupErr)
	}
	return id, nil
}

// identifyDeparting vets every node of a plan before any of them is touched.
func (app *App) identifyDeparting(
	ctx context.Context,
	k8sClient *kubectl.Client,
	nodes removalTalos,
	deployed *types.ClusterState,
	plan *types.ReconcilePlan,
) error {
	recorded := recordedAddresses(deployed)
	departing := slices.Concat(plan.RemoveWorkers, plan.RemoveControlPlanes)
	for _, node := range slices.Concat(deployed.Workers, deployed.ControlPlanes) {
		if node.IP == nil || !slices.Contains(departing, node.VMID) {
			continue
		}
		if _, err := app.identifyNode(ctx, k8sClient, nodes, node.VMID, node.IP, recorded); err != nil {
			return err
		}
	}
	return nil
}

// removalProgress is how far a removal got with its current node.
type removalProgress struct{ name, state string }

// removalStopped adds to the error of a stopped removal what the run changed and
// how to go on.
func (app *App) removalStopped(err error, removed []types.VMID, vmid types.VMID, progress removalProgress, next string) error {
	done := "none"
	if len(removed) > 0 {
		done = fmt.Sprintf("VMIDs %v", removed)
	}
	state := progress.state
	if state == "" {
		state = "untouched"
	}
	current := fmt.Sprintf("VMID %d: %s", vmid, state)
	if progress.name != "" && progress.state != "" {
		current += fmt.Sprintf(" (to put it back to work: kubectl --context %s uncordon %s)", app.Cfg.ClusterName, progress.name)
	}
	return fmt.Errorf("%w\nAlready removed from the cluster and the record: %s.\n%s.\n%s", err, done, current, next)
}
