package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pendingNotice = "already removed, VM still to delete"

// failApply makes the next applies fail without the pause between attempts.
func (c *liveCluster) failApply(t *testing.T) {
	t.Helper()
	saved := applyRetryDelay
	applyRetryDelay = 0
	t.Cleanup(func() { applyRetryDelay = saved })
	c.set(t, "apply-fails", "")
}

// requireRetryPasses runs up again and expects it to get through the apply.
func (c *liveCluster) requireRetryPasses(t *testing.T) {
	t.Helper()
	c.set(t, "calls", "")
	c.console.Reset()

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "configuration incomplete")
	require.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
	assert.Contains(t, c.console.String(), pendingNotice)
}

func TestRunUp_RetryAfterFailedEtcdRemoval(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.planUp(t, cp2Address, worker1Address)
	c.controlPlanes(t, 2)
	c.talos.removeMemberErr = errors.New("etcd is unreachable")
	require.ErrorContains(t, c.app.RunUp(context.Background(), false), "etcd is unreachable")

	c.talos.removeMemberErr = nil
	c.requireRetryPasses(t)

	calls := c.calls(t)
	assert.Equal(t, -1, firstCall(calls, "talos reset 127.0.0.21"), "removed the worker a second time")
	assert.NotEqual(t, -1, firstCall(calls, "talos reset 127.0.0.12"))
}

func TestRunUp_RetryAfterFailedApply(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.planUp(t, cp2Address, worker1Address)
	c.controlPlanes(t, 2)
	c.failApply(t)
	require.ErrorContains(t, c.app.RunUp(context.Background(), false), "terraform apply failed")

	require.NoError(t, os.Remove(filepath.Join(c.bin, "apply-fails")))
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11")
	c.requireRetryPasses(t)

	calls := c.calls(t)
	assert.Equal(t, -1, firstCall(calls, "talos reset"))
	assert.Equal(t, -1, firstCall(calls, "talos remove-etcd-member"))
}

func TestRunUp_AfterReconcileRemovedTheNodes(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	// The run ends at the load balancer push, which this config cannot do.
	require.ErrorContains(t, c.removeByReconcile(t, &types.ReconcilePlan{
		RemoveWorkers: []types.VMID{301}, RemoveControlPlanes: []types.VMID{202},
	}), "HAProxy IP is required")

	c.planUp(t, cp2Address, worker1Address)
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11")
	c.requireRetryPasses(t)
}

func TestRunDown_AfterRemovedNodeWhoseVMStillExists(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.failApply(t)
	require.ErrorContains(t, c.app.RunUp(context.Background(), false), "terraform apply failed")
	require.NoError(t, os.Remove(filepath.Join(c.bin, "apply-fails")))
	c.set(t, "plan-exit", "0")
	c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, worker0Address, worker1Address))
	c.console.Reset()

	require.NoError(t, c.app.RunDown(context.Background(), true, false))

	assert.Contains(t, c.console.String(), pendingNotice)
}

// notPending are records in which a deleted or existing VMID 301 is not a
// removed node waiting for its VM to go.
var notPending = map[string]func(d *types.ClusterState){
	"unknown VMID": func(*types.ClusterState) {},
	"removed as a control plane": func(d *types.ClusterState) {
		d.RemovedNodes = []types.NodeState{{VMID: 301, Role: types.RoleControlPlane, LeftCluster: true}}
	},
	"later removed as a control plane": func(d *types.ClusterState) {
		d.RemovedNodes = []types.NodeState{
			{VMID: 301, Role: types.RoleWorker, LeftCluster: true},
			{VMID: 301, Role: types.RoleControlPlane, LeftCluster: true},
		}
	},
	"in use as a control plane again": func(d *types.ClusterState) {
		d.RemovedNodes = []types.NodeState{{VMID: 301, Role: types.RoleWorker, LeftCluster: true}}
		d.ControlPlanes = append(d.ControlPlanes, types.NodeState{VMID: 301, IP: net.ParseIP("127.0.0.21")})
	},
	"listed by a bootstrap recovery": func(d *types.ClusterState) {
		d.RemovedNodes = []types.NodeState{{VMID: 301, Role: types.RoleWorker}}
	},
	"removed, then listed by a bootstrap recovery": func(d *types.ClusterState) {
		d.RemovedNodes = []types.NodeState{
			{VMID: 301, Role: types.RoleWorker, LeftCluster: true},
			{VMID: 301, Role: types.RoleWorker},
		}
	},
	"bootstrap not completed": func(d *types.ClusterState) {
		d.BootstrapCompleted = false
		d.RemovedNodes = []types.NodeState{{VMID: 301, Role: types.RoleWorker, LeftCluster: true}}
	},
}

func (c *liveCluster) recordWithout301(t *testing.T, edit func(*types.ClusterState)) {
	t.Helper()
	deployed := c.deployed(t)
	deployed.Workers = deployed.Workers[:1]
	edit(&deployed)
	c.record(t, deployed)
}

func TestRunUp_RemovedEntryThatDoesNotCoverTheVM(t *testing.T) {
	for name, edit := range notPending {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.recordWithout301(t, edit)
			c.planUp(t, worker1Address)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "[301]")
			c.requireNothingRemoved(t)
		})
	}
}

func TestRunDown_RemovedEntryThatDoesNotCoverTheVM(t *testing.T) {
	for name, edit := range notPending {
		// Down compares VMIDs across both roles, so an active one is a match.
		if name == "in use as a control plane again" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.recordWithout301(t, edit)

			err := c.app.RunDown(context.Background(), true, false)

			require.ErrorContains(t, err, "--destroy-unrecorded-vms")
			c.requireNothingRemoved(t)
		})
	}
}

func TestDeployNode_ForgetsAnEarlierRemovalOfTheVMID(t *testing.T) {
	c := newLiveCluster(t)
	c.recordWithout301(t, func(d *types.ClusterState) {
		d.RemovedNodes = []types.NodeState{{VMID: 301, Role: types.RoleWorker, LeftCluster: true}, {VMID: 999, Role: types.RoleWorker, LeftCluster: true}}
	})
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	deployed, err := mgr.LoadDeployedState(context.Background())
	require.NoError(t, err)
	// The apply fails, as it may after the machine has already taken the config.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = c.app.deployNode(ctx, &types.NodeSpec{VMID: 301, Role: types.RoleWorker},
		map[types.VMID]*types.LiveNode{301: {VMID: 301, IP: net.ParseIP("127.0.0.21")}},
		deployed, mgr, nil, talos.NewClient(c.app.Cfg))

	require.ErrorIs(t, err, context.Canceled)
	after := c.deployed(t)
	require.Len(t, after.RemovedNodes, 1)
	assert.Equal(t, types.VMID(999), after.RemovedNodes[0].VMID)

	c.planUp(t, worker1Address)
	require.ErrorContains(t, c.app.RunUp(context.Background(), false), "[301]")
}

func TestRunUp_QuorumHoldsAcrossARetry(t *testing.T) {
	allowSeveralVMs(t)
	for _, keep := range []int{1, 0} {
		t.Run(map[int]string{1: "3 to 1", 0: "3 to 0"}[keep], func(t *testing.T) {
			c := newLiveCluster(t)
			c.planUp(t, cp2Address)
			c.controlPlanes(t, 2)
			c.failApply(t)
			require.ErrorContains(t, c.app.RunUp(context.Background(), false), "terraform apply failed")

			// controlPlanes rewrites the record, so only its tfvars edit is kept.
			removed := c.deployed(t)
			c.controlPlanes(t, keep)
			c.record(t, removed)
			c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11")
			c.planUp(t, []string{cp0Address, cp1Address, cp2Address}[keep:]...)
			c.set(t, "calls", "")

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "quorum safety check failed")
			c.requireNothingRemoved(t)
		})
	}
}

func TestReconcile_FailedRecoveryKeepsTheRecord(t *testing.T) {
	c := newLiveCluster(t)
	before := c.state(t)
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(context.Background())
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(context.Background())
	require.NoError(t, err)
	// A control plane whose APIs don't answer, and a confirmed rebuild.
	c.breakTool(t, "kubectl")
	c.breakTool(t, "talosctl")
	c.talos.dead = "127.0.0.10"
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "y")

	// The deadline ends the retries of the bootstrap that cannot succeed.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err = c.app.executePlan(ctx, &types.ReconcilePlan{}, desired, deployed,
		map[types.VMID]*types.LiveNode{200: {VMID: 200, IP: net.ParseIP("127.0.0.10")}},
		mgr, nil, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))

	require.ErrorContains(t, err, "bootstrap first CP: apply config")
	assert.Equal(t, before, c.state(t))
	require.Len(t, deployed.RemovedNodes, 3)
	for _, node := range deployed.RemovedNodes {
		assert.False(t, node.LeftCluster, "VMID %d never left", node.VMID)
	}
}
