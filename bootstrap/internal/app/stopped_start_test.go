package app

import (
	"context"
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stoppedStart is a first start that stopped after etcd was asked to start, of a
// cluster that wants three control planes.
func stoppedStart(t *testing.T) *liveCluster {
	t.Helper()
	c := neverStarted(t)
	c.controlPlanesWanted(t, 3)
	recorded := c.deployed(t)
	recorded.ControlPlanes, recorded.Workers = recorded.ControlPlanes[:1], nil
	c.record(t, recorded)
	// Nothing runs yet, so nothing answers.
	c.talos.membersErr = assert.AnError
	c.talos.etcdWaitErr = context.DeadlineExceeded

	require.ErrorContains(t, startingRuns["reconcile"](c), "wait for etcd healthy")

	c.talos.etcdWaitErr = nil
	c.talos.bootstrapErr = talos.ErrEtcdStarted
	return c
}

// etcd may be too slow or too broken to list its members when the next run asks.
func TestBootstrap_StartsNoSecondEtcdBesideARecordedControlPlane(t *testing.T) {
	c := stoppedStart(t)

	err := startingRuns["reconcile"](c)

	require.ErrorContains(t, err, "etcd at 127.0.0.10 says it was already started")
	assert.Equal(t, -1, firstCall(c.calls(t), "talos apply"))
	assert.Equal(t, -1, firstCall(c.calls(t), "talos bootstrap 127.0.0.11"))
	assert.False(t, c.deployed(t).BootstrapCompleted)
}

func TestBootstrap_LeavesAStoppedFirstStartToTheOperator(t *testing.T) {
	for name, run := range startingRuns {
		t.Run(name, func(t *testing.T) {
			c := stoppedStart(t)
			c.talos.membersErr = nil
			c.talos.members = etcdMembers("127.0.0.10")
			before := c.state(t)

			err := run(c)

			require.ErrorContains(t, err, "etcd at 127.0.0.10 answers with 1 member(s)")
			assert.ErrorContains(t, err, `follow "A first start that stopped" in terraform/README.md`)
			assert.ErrorContains(t, err, `"bootstrap_completed": true in clusters/test/state/bootstrap-state.json`)
			assert.Empty(t, applies(t, c))
			assert.Equal(t, before, c.state(t))
		})
	}
}

// The record is saved before etcd starts, so the node to check is in it.
func TestBootstrap_RecordsTheNodeBeforeStartingEtcd(t *testing.T) {
	c := newLiveCluster(t)
	c.record(t, types.ClusterState{ClusterName: "test"})
	c.talos.bootstrapErr = assert.AnError
	deployed := c.deployed(t)
	deployed.ControlPlanes = []types.NodeState{{VMID: 200, IP: net.ParseIP("127.0.0.10")}}

	err := c.app.bootstrapEtcdAndWait(context.Background(), talos.NewClient(c.app.Cfg),
		state.NewManager(c.app.Cfg, c.app.Logger), &deployed, deployed.ControlPlanes[0].IP, 200)

	require.Error(t, err)
	require.Len(t, c.deployed(t).ControlPlanes, 1)
	assert.Equal(t, types.VMID(200), c.deployed(t).ControlPlanes[0].VMID)
}
