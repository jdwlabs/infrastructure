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
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"go.uber.org/zap"
)

// proxmoxVMs says which machine a VMID is.
type proxmoxVMs interface {
	VMUUID(ctx context.Context, vmid int) (uuid string, exists bool, downHost string, err error)
}

// sshProxmoxVMs asks the Proxmox hosts of the tfvars.
type sshProxmoxVMs struct{ cfg *types.Config }

func (p sshProxmoxVMs) VMUUID(ctx context.Context, vmid int) (string, bool, string, error) {
	scanner := discovery.NewScanner(p.cfg.ProxmoxSSHUser, p.cfg.ProxmoxNodeIPs, p.cfg.InsecureSSH)
	defer scanner.Close()
	if p.cfg.ProxmoxSSHKeyPath != "" {
		if err := scanner.SetPrivateKey(p.cfg.ProxmoxSSHKeyPath); err != nil {
			return "", false, "", err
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

// hostDownNote is added to what is said about a VM whose Proxmox host is down.
func hostDownNote(host string) string {
	if host == "" {
		return ""
	}
	return fmt.Sprintf(" (its Proxmox host %s is down)", host)
}

// errIdentity marks a node that could not be proved to be the VM it stands for.
// No flag lets a run past it.
var errIdentity = talos.ErrIdentity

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
	// downHost is the VM's Proxmox host, if that is down.
	downHost string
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
	var downHost string
	refuse := func(format string, args ...any) (nodeIdentity, error) {
		return nodeIdentity{}, fmt.Errorf("%w: VMID %d, recorded at %s: "+format+
			"%s. Nothing was done to what is there; check the VM's address and the bootstrap record",
			append(append([]any{errIdentity, vmid, ip}, args...), hostDownNote(downHost))...)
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

	uuid, exists, downHost, err := app.proxmoxAPI().VMUUID(ctx, int(vmid))
	id.downHost = downHost
	if downHost != "" {
		app.Logger.Warn("the VM's Proxmox host is down; its settings were read from another host",
			zap.Int("vmid", int(vmid)), zap.String("host", downHost))
	}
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

// proveMachine refuses the machine at ip unless it reports, through read, the
// SMBIOS UUID Proxmox holds for vmid. A refusal wraps errIdentity; a failure of
// read does not, as a caller may try that again.
func (app *App) proveMachine(
	ctx context.Context,
	vmid types.VMID,
	ip net.IP,
	read func(context.Context, net.IP) (string, error),
) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: VMID %d, at %s: "+format, append([]any{errIdentity, vmid, ip}, args...)...)
	}
	uuid, exists, downHost, err := app.proxmoxAPI().VMUUID(ctx, int(vmid))
	switch {
	case err != nil:
		return refuse("the VM's identity could not be read from Proxmox: %w", err)
	case !exists:
		return refuse("Proxmox has no such VM")
	}
	probeCtx, cancel := context.WithTimeout(ctx, machineProbeTimeout)
	defer cancel()
	machine, err := read(probeCtx, ip)
	switch {
	case err != nil:
		return fmt.Errorf("the machine at %s did not say which it is%s: %w", ip, hostDownNote(downHost), err)
	case !strings.EqualFold(machine, uuid):
		return refuse("the machine answering there is another one: system UUID %q, the VM has %q%s", machine, uuid, hostDownNote(downHost))
	}
	return nil
}

// unproven makes sure err carries errIdentity and the VM it is about.
func unproven(err error, vmid types.VMID, ip net.IP) error {
	if errors.Is(err, errIdentity) {
		return err
	}
	return fmt.Errorf("%w: VMID %d, at %s: %w", errIdentity, vmid, ip, err)
}

// identityCheck says how to find out what is wrong with an address.
func identityCheck(vmid types.VMID, ip net.IP) string {
	return fmt.Sprintf("Compare `qm config %d` (smbios1, on the Proxmox host that has it) with "+
		"`talosctl -n %s get systeminformation` (add --insecure for a machine in maintenance mode)", vmid, ip)
}

// renewLogin fetches the cluster login from the first recorded control plane
// that is proven to be its VM and gives one.
func (app *App) renewLogin(
	ctx context.Context,
	nodes removalTalos,
	controlPlanes []types.NodeState,
	fetch func(context.Context, net.IP) error,
) error {
	var failures []error
	for _, cp := range controlPlanes {
		if cp.IP == nil {
			failures = append(failures, fmt.Errorf("VMID %d: the record has no address for it", cp.VMID))
			continue
		}
		err := app.proveMachine(ctx, cp.VMID, cp.IP, nodes.SystemUUID)
		if err == nil {
			err = fetch(ctx, cp.IP)
		}
		if err == nil {
			return nil
		}
		failures = append(failures, fmt.Errorf("VMID %d at %s: %w", cp.VMID, cp.IP, err))
		if ctx.Err() != nil {
			break
		}
	}
	if len(failures) == 0 {
		return errors.New("the record lists no control plane")
	}
	return errors.Join(failures...)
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
	return fmt.Errorf("%w\nAlready removed from the cluster and the record: %s.\n%s.\n%s", err, done, current, next)
}
