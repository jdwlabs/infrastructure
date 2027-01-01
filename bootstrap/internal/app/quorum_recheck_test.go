package app

import (
	"context"
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// losingMember loses a staying member after the first read of the member list.
type losingMember struct {
	*fakeTalos
	reads int
}

func (f *losingMember) GetEtcdMembers(context.Context, net.IP) ([]talos.EtcdMember, error) {
	f.reads++
	if f.reads == 1 {
		return etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12"), nil
	}
	return etcdMembers("127.0.0.10", "127.0.0.12"), nil
}

func TestRunUp_RechecksQuorumBeforeTheFirstRemoval(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	c.planUp(t, cp2Address, worker1Address)
	c.app.removalTalos = &losingMember{fakeTalos: c.talos}
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "would violate etcd quorum")
	c.requireNothingRemoved(t)
	assert.Equal(t, before, c.state(t))
}

func TestReconcile_RechecksQuorumBeforeRemovingAControlPlane(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	c.app.removalTalos = &losingMember{fakeTalos: c.talos}
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(context.Background())
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(context.Background())
	require.NoError(t, err)

	err = c.app.executePlan(context.Background(),
		&types.ReconcilePlan{RemoveWorkers: []types.VMID{301}, RemoveControlPlanes: []types.VMID{202}},
		desired, deployed, nil, mgr, nil, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))

	require.ErrorContains(t, err, "would violate etcd quorum")
	calls := c.calls(t)
	assert.Equal(t, -1, firstCall(calls, "talos remove-etcd-member"))
	assert.Equal(t, -1, firstCall(calls, "talos reset 127.0.0.12"))
	assert.Len(t, deployed.ControlPlanes, 3)
}
