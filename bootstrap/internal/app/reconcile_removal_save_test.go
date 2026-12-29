package app

import (
	"context"
	"encoding/json"
	"errors"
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

func countCalls(calls []string, prefix string) int {
	n := 0
	for _, call := range calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func (c *liveCluster) deployed(t *testing.T) types.ClusterState {
	t.Helper()
	var deployed types.ClusterState
	require.NoError(t, json.Unmarshal([]byte(c.state(t)), &deployed))
	return deployed
}

// removeByReconcile runs the removals of a reconcile over the record as it is.
func (c *liveCluster) removeByReconcile(t *testing.T, plan *types.ReconcilePlan) error {
	t.Helper()
	ctx := context.Background()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	k8s := kubectl.NewClient(c.app.Logger)
	k8s.SetContext("test")
	return c.app.executePlan(ctx, plan, desired, deployed, nil, mgr, nil, talos.NewClient(c.app.Cfg), k8s)
}

func TestReconcile_SavesEachRemovalBeforeAFailure(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	c.talos.removeMemberErr = errors.New("etcd is unreachable")

	err := c.removeByReconcile(t, &types.ReconcilePlan{
		RemoveWorkers: []types.VMID{301}, RemoveControlPlanes: []types.VMID{202},
	})

	require.ErrorContains(t, err, "etcd is unreachable")
	after := c.deployed(t)
	assert.Len(t, after.Workers, 1)
	assert.Len(t, after.ControlPlanes, 3)
}

func TestReconcile_RetryAfterTheSecondControlPlaneFails(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	deployed := c.deployed(t)
	deployed.ControlPlanes = append(deployed.ControlPlanes,
		types.NodeState{VMID: 203, IP: net.ParseIP("127.0.0.13")},
		types.NodeState{VMID: 204, IP: net.ParseIP("127.0.0.14")})
	c.record(t, deployed)
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12", "127.0.0.13", "127.0.0.14")
	c.talos.removeMemberErr, c.talos.removalsBeforeErr = errors.New("etcd is unreachable"), 1
	plan := &types.ReconcilePlan{RemoveControlPlanes: []types.VMID{203, 204}}
	require.ErrorContains(t, c.removeByReconcile(t, plan), "etcd is unreachable")

	require.Len(t, c.deployed(t).ControlPlanes, 4, "the first removal was not recorded")
	c.talos.removeMemberErr = nil
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12", "127.0.0.14")

	err := c.removeByReconcile(t, &types.ReconcilePlan{RemoveControlPlanes: []types.VMID{204}})

	require.ErrorContains(t, err, "HAProxy IP is required")
	assert.Len(t, c.deployed(t).ControlPlanes, 3)
}

func TestReconcile_UnsavedRemovalStopsBeforeTheNextNode(t *testing.T) {
	for name, plan := range map[string]*types.ReconcilePlan{
		"worker":        {RemoveWorkers: []types.VMID{300, 301}},
		"control plane": {RemoveControlPlanes: []types.VMID{201, 202}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.controlPlanes(t, 3)
			deployed := c.deployed(t)
			deployed.ControlPlanes = append(deployed.ControlPlanes,
				types.NodeState{VMID: 203, IP: net.ParseIP("127.0.0.13")},
				types.NodeState{VMID: 204, IP: net.ParseIP("127.0.0.14")})
			c.record(t, deployed)
			c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12", "127.0.0.13", "127.0.0.14")
			// A directory where the temporary file goes makes every save fail.
			require.NoError(t, os.Mkdir(c.stateFile+".tmp", 0700))

			err := c.removeByReconcile(t, plan)

			require.ErrorContains(t, err, "save state after removing VMID")
			assert.Equal(t, 1, countCalls(c.calls(t), "talos reset"))
		})
	}
}
