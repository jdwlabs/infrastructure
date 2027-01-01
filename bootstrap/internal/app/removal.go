package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

// removalTalos is the part of the Talos API that taking a node out of the
// cluster needs.
type removalTalos interface {
	GetEtcdMembers(ctx context.Context, endpoint net.IP) ([]talos.EtcdMember, error)
	GetEtcdMemberIDByIP(ctx context.Context, endpoint, nodeIP net.IP) (uint64, error)
	RemoveEtcdMember(ctx context.Context, endpoint net.IP, memberID uint64) error
	ResetNode(ctx context.Context, ip net.IP, graceful bool) error
	NodeVersion(ctx context.Context, ip net.IP) (string, error)
	SystemUUID(ctx context.Context, ip net.IP) (string, error)
}

// removalAPI is the Talos API that node removals go through.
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

// controlPlaneRemoval is what the departing control planes may be removed with.
type controlPlaneRemoval struct {
	// endpoint is a control plane that stays and answered.
	endpoint net.IP
	// gone holds the departing control planes that are no longer etcd members.
	gone map[types.VMID]bool
}

// checkControlPlaneRemoval decides whether the departing control planes can all
// leave. It only reads. The member list is read once, so each removal it
// approves is subtracted here: the live list does not shrink until the work
// runs.
func checkControlPlaneRemoval(
	ctx context.Context,
	nodes removalTalos,
	recorded []types.NodeState,
	departing []types.VMID,
) (controlPlaneRemoval, error) {
	var removal controlPlaneRemoval
	if len(departing) == 0 {
		return removal, nil
	}
	refuse := func(format string, args ...any) (controlPlaneRemoval, error) {
		return controlPlaneRemoval{}, fmt.Errorf("quorum safety check failed: "+format, args...)
	}

	var staying, leaving []types.NodeState
	for _, cp := range recorded {
		if slices.Contains(departing, cp.VMID) {
			leaving = append(leaving, cp)
		} else {
			staying = append(staying, cp)
		}
	}
	if len(staying) == 0 {
		return refuse("no recorded control plane would remain")
	}

	// Any of them may be the dead one, so ask until one answers.
	var members []talos.EtcdMember
	var failures []error
	for _, cp := range staying {
		list, err := nodes.GetEtcdMembers(ctx, cp.IP)
		if err == nil {
			removal.endpoint, members = cp.IP, list
			break
		}
		failures = append(failures, fmt.Errorf("VMID %d: %w", cp.VMID, err))
	}
	if removal.endpoint == nil {
		return refuse("no staying control plane gave the etcd members: %w", errors.Join(failures...))
	}

	// A departing control plane missing from the list is only taken as removed
	// when every member is one that stays. Otherwise it may be a member under
	// an address the record no longer has.
	unaccounted := slices.ContainsFunc(members, func(member talos.EtcdMember) bool {
		return !slices.ContainsFunc(staying, func(cp types.NodeState) bool {
			_, ok := talos.FindEtcdMember([]talos.EtcdMember{member}, cp.IP)
			return ok
		})
	})
	removal.gone = make(map[types.VMID]bool)
	for _, cp := range leaving {
		if slices.ContainsFunc(staying, func(other types.NodeState) bool { return other.IP.Equal(cp.IP) }) {
			return refuse("VMID %d is recorded with the address of a control plane that stays", cp.VMID)
		}
		if _, ok := talos.FindEtcdMember(members, cp.IP); ok {
			continue
		}
		if unaccounted {
			return refuse("VMID %d is not among the etcd members by its recorded address, and not every member is accounted for", cp.VMID)
		}
		removal.gone[cp.VMID] = true
	}

	healthy, count := len(members), len(recorded)-len(removal.gone)
	toRemove := len(departing) - len(removal.gone)
	for i := range toRemove {
		if err := talos.RemovalQuorum(healthy, count); err != nil {
			return refuse("removal %d/%d: %w", i+1, toRemove, err)
		}
		healthy--
		count--
	}
	return removal, nil
}
