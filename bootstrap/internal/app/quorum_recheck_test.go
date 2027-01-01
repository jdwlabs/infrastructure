package app

import (
	"context"
	"net"
	"os"
	"strings"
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
	allowSeveralVMs(t)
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

// lostDuringDrain loses a staying member once a node has been drained.
type lostDuringDrain struct {
	*fakeTalos
}

func (f lostDuringDrain) GetEtcdMembers(context.Context, net.IP) ([]talos.EtcdMember, error) {
	calls, err := os.ReadFile(f.calls)
	if err != nil {
		return nil, err
	}
	if strings.Contains(string(calls), " drain cp-2 ") {
		return etcdMembers("127.0.0.10", "127.0.0.12"), nil
	}
	return etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12"), nil
}

// requireStoppedAfterTheDrain fails unless cp-2 was drained and then left alone.
func (c *liveCluster) requireStoppedAfterTheDrain(t *testing.T) {
	t.Helper()
	// Reconcile and up name the kubectl context differently.
	calls := c.calls(t)
	all := strings.Join(calls, "\n")
	assert.Contains(t, all, " drain cp-2 ")
	assert.Equal(t, -1, firstCall(calls, "talos remove-etcd-member"))
	assert.Equal(t, -1, firstCall(calls, "talos reset 127.0.0.12"))
	assert.NotContains(t, all, " delete node cp-2")
}

func TestRunUp_RechecksQuorumAfterTheDrain(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	c.planUp(t, cp2Address)
	c.app.removalTalos = lostDuringDrain{c.talos}

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "would violate etcd quorum")
	c.requireStoppedAfterTheDrain(t)
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestReconcile_RechecksQuorumAfterTheDrain(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	c.app.removalTalos = lostDuringDrain{c.talos}
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(context.Background())
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(context.Background())
	require.NoError(t, err)

	err = c.app.executePlan(context.Background(), &types.ReconcilePlan{RemoveControlPlanes: []types.VMID{202}},
		desired, deployed, nil, mgr, nil, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))

	require.ErrorContains(t, err, "would violate etcd quorum")
	c.requireStoppedAfterTheDrain(t)
	assert.Len(t, deployed.ControlPlanes, 3)
}
