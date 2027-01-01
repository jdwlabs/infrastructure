package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	etcdres "github.com/siderolabs/talos/pkg/machinery/resources/etcd"
)

// removalTalos is the part of the Talos API that changing a node, or taking it
// out of the cluster, needs.
type removalTalos interface {
	GetEtcdMembers(ctx context.Context, endpoint net.IP) ([]talos.EtcdMember, error)
	GetEtcdStatus(ctx context.Context, ip net.IP) (talos.EtcdStatus, error)
	GetEtcdMemberIDByIP(ctx context.Context, endpoint, nodeIP net.IP) (uint64, error)
	RemoveEtcdMember(ctx context.Context, endpoint net.IP, memberID uint64) error
	ResetNode(ctx context.Context, ip net.IP, graceful bool) error
	NodeVersion(ctx context.Context, ip net.IP) (string, error)
	SystemUUID(ctx context.Context, ip net.IP) (string, error)
	MaintenanceSystemUUID(ctx context.Context, ip net.IP) (string, error)
	DryRunConfig(ctx context.Context, ip net.IP, configPath string) (reboot bool, diff string, err error)
	ApplyRunningConfig(ctx context.Context, ip net.IP, configPath string, reboot bool) error
	MachineReady(ctx context.Context, ip net.IP) error
	BootstrapEtcd(ctx context.Context, ip net.IP) error
	WaitForEtcdHealthy(ctx context.Context, ip net.IP, maxWait time.Duration) error
	ApplyConfigWithRetry(ctx context.Context, ip net.IP, configPath string, role types.Role, maxAttempts int, proof talos.Proof) error
}

// removalAPI is the Talos API that changes to nodes go through.
func (app *App) removalAPI(client *talos.Client) removalTalos {
	if app.removalTalos != nil {
		return app.removalTalos
	}
	return client
}

// requireAddresses refuses to remove a node the record has no address for. It
// could not be drained, reset or found in etcd, only forgotten.
func requireAddresses(deployed *types.ClusterState, plan *types.ReconcilePlan) error {
	for _, group := range []struct {
		departing []types.VMID
		nodes     []types.NodeState
	}{{plan.RemoveWorkers, deployed.Workers}, {plan.RemoveControlPlanes, deployed.ControlPlanes}} {
		for _, node := range group.nodes {
			if !slices.Contains(group.departing, node.VMID) {
				continue
			}
			if node.IP == nil {
				return fmt.Errorf("the bootstrap record has no address for VMID %d, so it cannot be removed from the cluster; "+
					"add its address to the record", node.VMID)
			}
			// DHCP can hand a recorded address on, and every step of a removal goes by it.
			for _, other := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
				if other.VMID != node.VMID && other.IP.Equal(node.IP) {
					return fmt.Errorf("the bootstrap record gives VMID %d, which is to be removed, and VMID %d the same address %s, "+
						"so nothing was done: correct the record for the one that no longer has it, then run again",
						node.VMID, other.VMID, node.IP)
				}
			}
		}
	}
	return nil
}

const lostQuorumGuide = `"Lost etcd quorum" in terraform/README.md`

// etcdProbeTimeout bounds each question to a control plane. A hung node must
// count as one that does not answer rather than stall the run.
var etcdProbeTimeout = 10 * time.Second

// controlPlaneRemoval is what the departing control planes may be removed with.
type controlPlaneRemoval struct {
	// endpoint is a control plane that stays and answered.
	endpoint net.IP
	// gone holds the departing and replaced control planes that are no etcd members.
	gone map[types.VMID]bool
	// replacedMembers holds the member each replaced control plane leaves behind.
	replacedMembers map[types.VMID]uint64
}

// checkControlPlaneRemoval decides whether the departing control planes can all
// leave, and whether the replaced ones can then be destroyed. A replaced one is
// never taken out of etcd, so its member keeps counting towards the majority
// needed. A VMID in replaced that the record does not have is a control plane VM
// to be destroyed unrecorded: any member the record cannot place may be its, so
// all of those count as lost. It only reads. The member list is read once, so each removal it
// approves is subtracted here: the live list does not shrink until the work
// runs.
func checkControlPlaneRemoval(
	ctx context.Context,
	nodes removalTalos,
	recorded []types.NodeState,
	departing, replaced []types.VMID,
) (controlPlaneRemoval, error) {
	var removal controlPlaneRemoval
	if len(departing) == 0 && len(replaced) == 0 {
		return removal, nil
	}
	refuse := func(format string, args ...any) (controlPlaneRemoval, error) {
		return controlPlaneRemoval{}, fmt.Errorf("quorum safety check failed: "+format, args...)
	}

	var staying []types.NodeState
	for _, cp := range recorded {
		switch {
		case !slices.Contains(departing, cp.VMID) && !slices.Contains(replaced, cp.VMID):
			staying = append(staying, cp)
		}
	}
	if len(staying) == 0 {
		return refuse("no recorded control plane would remain. Keep at least one that the plan neither removes " +
			"nor replaces, or run `talops down` to destroy the whole cluster")
	}

	// Two records on one address would have one server answer for both.
	for i, cp := range recorded {
		for _, other := range recorded[:i] {
			if cp.IP != nil && cp.IP.Equal(other.IP) {
				return refuse("VMID %d and VMID %d are recorded with the same address %s; "+
					"correct the record and run again", other.VMID, cp.VMID, cp.IP)
			}
		}
	}

	// A listed member may be dead, so each control plane is asked about itself.
	statuses := make(map[types.VMID]talos.EtcdStatus)
	silent := make(map[types.VMID]error)
	for _, cp := range recorded {
		if cp.IP == nil {
			silent[cp.VMID] = errors.New("the record has no address for it")
			continue
		}
		status, err := probeEtcdStatus(ctx, nodes, cp.IP)
		if err == nil {
			err = status.Healthy()
		}
		if err != nil {
			silent[cp.VMID] = err
			continue
		}
		statuses[cp.VMID] = status
	}
	if err := ctx.Err(); err != nil {
		return refuse("interrupted: %w", err)
	}
	// Each member is counted once, however many addresses lead to it.
	owners := make(map[uint64]types.VMID)
	for _, cp := range recorded {
		status, ok := statuses[cp.VMID]
		if !ok {
			continue
		}
		if other, taken := owners[status.MemberID]; taken {
			return refuse("VMID %d and VMID %d answer as the same etcd member %s; correct the record and run again",
				other, cp.VMID, etcdres.FormatMemberID(status.MemberID))
		}
		owners[status.MemberID] = cp.VMID
	}

	var members []talos.EtcdMember
	var failures []error
	for _, cp := range staying {
		if err := silent[cp.VMID]; err != nil {
			failures = append(failures, fmt.Errorf("VMID %d: %w", cp.VMID, err))
			continue
		}
		list, err := probeEtcdMembers(ctx, nodes, cp.IP)
		if err == nil {
			removal.endpoint, members = cp.IP, list
			break
		}
		failures = append(failures, fmt.Errorf("VMID %d: %w", cp.VMID, err))
	}
	if removal.endpoint == nil {
		return refuse("no staying control plane answered for etcd: %w. Bring one back and run again. "+
			"If etcd has lost its quorum for good, recover it first: see %s",
			errors.Join(failures...), lostQuorumGuide)
	}

	// A member the record does not have makes the count wrong, and may be a
	// control plane under an address the record no longer has.
	var unknown []string
	for _, member := range members {
		if !slices.ContainsFunc(recorded, func(cp types.NodeState) bool {
			_, ok := talos.FindEtcdMember([]talos.EtcdMember{member}, cp.IP)
			return ok
		}) {
			unknown = append(unknown, fmt.Sprintf("%s (%s)", etcdres.FormatMemberID(member.ID),
				strings.TrimSpace(member.Hostname+" "+strings.Join(member.PeerURLs, " "))))
		}
	}
	unrecorded := slices.ContainsFunc(replaced, func(vmid types.VMID) bool {
		return !slices.ContainsFunc(recorded, func(cp types.NodeState) bool { return cp.VMID == vmid })
	})
	if len(unknown) > 0 && !unrecorded {
		return refuse("etcd has members that match no recorded control plane: %s. "+
			"Correct the address in the record, or remove a stale one: never one that `talosctl -n <ip> etcd status` "+
			"of a running server reports. Then `talosctl -n %s etcd remove-member <id>` and run again",
			strings.Join(unknown, ", "), removal.endpoint)
	}

	// One that leaves or is replaced is no member only if none is listed at its
	// address and it does not answer as a listed one. Every member has a record,
	// checked above.
	removal.gone = make(map[types.VMID]bool)
	for _, cp := range recorded {
		isLeaving := slices.Contains(departing, cp.VMID)
		if (!isLeaving && !slices.Contains(replaced, cp.VMID)) || cp.IP == nil {
			continue
		}
		atAddress, listedThere := talos.FindEtcdMember(members, cp.IP)
		status, answers := statuses[cp.VMID]
		answersAsMember := answers && slices.ContainsFunc(members, func(member talos.EtcdMember) bool {
			return member.ID == status.MemberID
		})
		// Removal takes the member listed at the address, so that one must be
		// the one the server says it is.
		if isLeaving && answersAsMember && (!listedThere || atAddress.ID != status.MemberID) {
			return refuse("VMID %d, recorded at %s, answers as etcd member %s, which is listed at another address; "+
				"correct the record or the member's address and run again",
				cp.VMID, cp.IP, etcdres.FormatMemberID(status.MemberID))
		}
		if !listedThere && !answersAsMember {
			removal.gone[cp.VMID] = true
		}
	}

	// A member answers only if the node at its address says it is that member.
	answering := make(map[types.VMID]bool)
	var notAnswering []string
	for _, cp := range recorded {
		if removal.gone[cp.VMID] {
			continue
		}
		status, ok := statuses[cp.VMID]
		listed := slices.ContainsFunc(members, func(member talos.EtcdMember) bool {
			_, at := talos.FindEtcdMember([]talos.EtcdMember{member}, cp.IP)
			return at && member.ID == status.MemberID
		})
		switch {
		case ok && listed:
			answering[cp.VMID] = true
		case ok:
			notAnswering = append(notAnswering, fmt.Sprintf("VMID %d (not an etcd member)", cp.VMID))
		default:
			notAnswering = append(notAnswering, fmt.Sprintf("VMID %d (%v)", cp.VMID, silent[cp.VMID]))
		}
	}

	// A recorded control plane that has not joined still raises the majority needed.
	healthy, count := len(answering), max(len(members), len(recorded)-len(removal.gone))
	var toRemove []types.VMID
	for _, vmid := range departing {
		if !removal.gone[vmid] {
			toRemove = append(toRemove, vmid)
		}
	}
	for i, vmid := range toRemove {
		// Removing a member that does not answer takes no healthy one away.
		after := healthy
		if answering[vmid] {
			after--
		}
		if err := talos.RemovalQuorum(after+1, count); err != nil {
			return refuse("removal %d/%d, VMID %d: %w. Not answering: %s. "+
				"Bring those back, or keep more control planes in the tfvars, then run again. "+
				"If etcd has lost its quorum for good, recover it first: see %s",
				i+1, len(toRemove), vmid, err, cmp.Or(strings.Join(notAnswering, ", "), "none"), lostQuorumGuide)
		}
		healthy = after
		count--
	}

	// Terraform destroys these together, and their members stay behind.
	// Destroying a server that is no member cannot cost quorum.
	if !slices.ContainsFunc(replaced, func(vmid types.VMID) bool { return !removal.gone[vmid] }) {
		return removal, nil
	}
	removal.replacedMembers = make(map[types.VMID]uint64)
	for _, cp := range recorded {
		if !slices.Contains(replaced, cp.VMID) {
			continue
		}
		if member, ok := talos.FindEtcdMember(members, cp.IP); ok {
			removal.replacedMembers[cp.VMID] = member.ID
		}
	}
	for _, vmid := range replaced {
		if answering[vmid] {
			healthy--
		}
	}
	if needed := count/2 + 1; healthy < needed {
		if unrecorded {
			return refuse("destroying VMID(s) %v would violate etcd quorum: %d of %d members are recorded, would stay "+
				"and answer, %d are needed, and a VM the record does not list may hold one of the others. "+
				"Not answering now: %s. Bring those back, or add the unlisted control planes to the record. "+
				"If etcd has lost its quorum for good, recover it first: see %s",
				replaced, healthy, count, needed, cmp.Or(strings.Join(notAnswering, ", "), "none"), lostQuorumGuide)
		}
		return refuse("replacing VMID(s) %v would violate etcd quorum: %d of %d members would still answer, "+
			"%d are needed. Not answering now: %s. Bring those back, or replace one control plane at a time "+
			"and apply its config before the next, as talops does not. "+
			"If etcd has lost its quorum for good, recover it first: see %s",
			replaced, healthy, count, needed, cmp.Or(strings.Join(notAnswering, ", "), "none"), lostQuorumGuide)
	}
	return removal, nil
}

func probeEtcdStatus(ctx context.Context, nodes removalTalos, ip net.IP) (talos.EtcdStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, etcdProbeTimeout)
	defer cancel()
	return nodes.GetEtcdStatus(ctx, ip)
}

func probeEtcdMembers(ctx context.Context, nodes removalTalos, ip net.IP) ([]talos.EtcdMember, error) {
	ctx, cancel := context.WithTimeout(ctx, etcdProbeTimeout)
	defer cancel()
	return nodes.GetEtcdMembers(ctx, ip)
}
