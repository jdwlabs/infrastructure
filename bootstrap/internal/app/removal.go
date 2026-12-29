package app

import (
	"context"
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
}

// removalAPI is the Talos API that node removals go through.
func (app *App) removalAPI(client *talos.Client) removalTalos {
	if app.removalTalos != nil {
		return app.removalTalos
	}
	return client
}

// checkControlPlaneRemoval decides whether the departing control planes can all
// leave, and returns a control plane that stays to carry out the etcd removals.
// It only reads. The member list is read once, so each removal it approves is
// subtracted here: the live list does not shrink until the work runs.
func checkControlPlaneRemoval(
	ctx context.Context,
	nodes removalTalos,
	recorded []types.NodeState,
	departing []types.VMID,
) (net.IP, error) {
	if len(departing) == 0 {
		return nil, nil
	}

	var staying []types.NodeState
	for _, cp := range recorded {
		if !slices.Contains(departing, cp.VMID) {
			staying = append(staying, cp)
		}
	}
	if len(staying) == 0 {
		return nil, fmt.Errorf("quorum safety check failed: no recorded control plane would remain")
	}

	endpoint := staying[0].IP
	members, err := nodes.GetEtcdMembers(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("quorum safety check failed: etcd members: %w", err)
	}

	healthy, count := len(members), len(recorded)
	for i := range departing {
		if err := talos.RemovalQuorum(healthy, count); err != nil {
			return nil, fmt.Errorf("quorum safety check failed for removal %d/%d: %w", i+1, len(departing), err)
		}
		healthy--
		count--
	}
	return endpoint, nil
}
