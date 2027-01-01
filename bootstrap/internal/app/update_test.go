package app

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bothWorkers is a cluster of workers only, both to be reconfigured, which needs
// no load balancer to get that far.
func bothWorkers(t *testing.T) *liveCluster {
	t.Helper()
	c := newLiveCluster(t)
	c.generatesConfigs(t)
	c.wantsBothWorkers(t)
	recorded := c.deployed(t)
	recorded.ControlPlanes = nil
	c.record(t, recorded)
	return c
}

func (c *liveCluster) reconfigure(t *testing.T, plan types.ReconcilePlan) error {
	t.Helper()
	ctx := context.Background()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	return c.app.executePlan(ctx, &plan, desired, deployed, nil, mgr, nil,
		talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))
}

var twoUpdates = types.ReconcilePlan{UpdateConfigs: []types.VMID{301, 300}}

// applies are the configs sent, in order.
func applies(t *testing.T, c *liveCluster) []string {
	t.Helper()
	var sent []string
	for _, call := range c.calls(t) {
		if rest, ok := strings.CutPrefix(call, "talos apply "); ok {
			sent = append(sent, rest)
		}
	}
	return sent
}

func TestReconcile_StopsAtTheFirstNodeThatDoesNotComeBack(t *testing.T) {
	for name, tt := range map[string]struct {
		arrange func(*liveCluster)
		want    string
	}{
		"Talos is not ready": {
			arrange: func(c *liveCluster) {
				c.talos.unready = func(string) bool { return len(applies(t, c)) > 0 }
			},
			want: "not ready",
		},
		"it never reboots": {
			arrange: func(c *liveCluster) { c.talos.reboots, c.talos.stuck = []string{"127.0.0.20"}, []string{"127.0.0.20"} },
			want:    "has not reported a new boot",
		},
		"the send fails": {
			arrange: func(c *liveCluster) { c.talos.applyErr = errors.New("refused") },
			want:    "applying its config failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := bothWorkers(t)
			tt.arrange(c)
			before := c.state(t)

			err := c.reconfigure(t, twoUpdates)

			require.ErrorContains(t, err, tt.want)
			assert.ErrorContains(t, err, "Not given a new config: VMIDs [301]")
			assert.Len(t, applies(t, c), 1)
			assert.NotContains(t, c.state(t), "config_hash", "recorded as done: %s", before)
		})
	}
}

func TestReconcile_SendsTheNextConfigOnlyOnceTheLastNodeIsBack(t *testing.T) {
	c := bothWorkers(t)
	c.talos.reboots = []string{"127.0.0.20"}

	require.NoError(t, c.reconfigure(t, twoUpdates))

	assert.Equal(t, []string{"127.0.0.20 reboot=true", "127.0.0.21 reboot=false"}, applies(t, c))
	calls := c.calls(t)
	order := []string{
		"kubectl drain worker-0", "talos apply 127.0.0.20",
		"kubectl uncordon worker-0", "talos apply 127.0.0.21",
	}
	var at []int
	for _, call := range order {
		at = append(at, firstCall(calls, call))
		require.NotEqual(t, -1, at[len(at)-1], "%s: %v", call, calls)
	}
	assert.True(t, slices.IsSorted(at), "%v at %v", order, at)
	assert.Equal(t, -1, firstCall(calls, "kubectl drain worker-1"), "it does not reboot")
}

func TestReconcile_LeavesARebootedNodeThatIsNotBackCordoned(t *testing.T) {
	c := bothWorkers(t)
	c.talos.reboots = []string{"127.0.0.20"}
	c.talos.unready = func(string) bool { return len(applies(t, c)) > 0 }

	err := c.reconfigure(t, twoUpdates)

	require.ErrorContains(t, err, "still cordoned")
	assert.Equal(t, -1, firstCall(c.calls(t), "kubectl uncordon"))
}

func TestReconcile_ChangesNothingWhileAnotherNodeIsNotReady(t *testing.T) {
	c := bothWorkers(t)
	c.set(t, "nodes", "worker-0 NotReady <none> 1d v1.36.0 127.0.0.20 <none> Talos\n"+
		"worker-1 Ready <none> 1d v1.36.0 127.0.0.21 <none> Talos\n")

	// worker-0 is not Ready, so worker-1 may not be touched; worker-0 itself may.
	err := c.reconfigure(t, types.ReconcilePlan{UpdateConfigs: []types.VMID{301}})

	require.ErrorContains(t, err, "cannot spare VMID 301")
	assert.Empty(t, applies(t, c))
}

// controlPlaneUpdate drives the updates alone, as the rest of a run needs a load
// balancer once there are control planes.
func controlPlaneUpdate(t *testing.T, c *liveCluster) error {
	t.Helper()
	ctx := context.Background()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	return c.app.updateConfigs(ctx, &types.ReconcilePlan{UpdateConfigs: []types.VMID{200, 201, 202, 300}},
		desired, deployed, mgr, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))
}

func reconfigurableControlPlanes(t *testing.T) *liveCluster {
	t.Helper()
	c := newLiveCluster(t)
	c.generatesConfigs(t)
	c.controlPlanes(t, 3)
	recorded := c.deployed(t)
	recorded.Workers = recorded.Workers[:1]
	c.record(t, recorded)
	return c
}

func TestUpdateConfigs_WorkersGoBeforeControlPlanes(t *testing.T) {
	c := reconfigurableControlPlanes(t)

	require.NoError(t, controlPlaneUpdate(t, c))

	var addresses []string
	for _, sent := range applies(t, c) {
		address, _, _ := strings.Cut(sent, " ")
		addresses = append(addresses, address)
	}
	assert.Equal(t, []string{"127.0.0.20", "127.0.0.10", "127.0.0.11", "127.0.0.12"}, addresses)
}

func TestUpdateConfigs_KeepsEtcdQuorum(t *testing.T) {
	t.Run("one is already down", func(t *testing.T) {
		c := reconfigurableControlPlanes(t)
		c.talos.silent = []string{"127.0.0.12"}

		err := controlPlaneUpdate(t, c)

		require.ErrorContains(t, err, "etcd quorum needs 2 healthy members")
		assert.Empty(t, applies(t, c))
	})
	t.Run("an alarm after the first", func(t *testing.T) {
		c := reconfigurableControlPlanes(t)
		c.talos.alarms = map[string]string{}
		c.talos.unready = func(string) bool {
			if slices.ContainsFunc(applies(t, c), func(s string) bool { return strings.HasPrefix(s, "127.0.0.10 ") }) {
				c.talos.alarms["127.0.0.10"] = "alarm: NOSPACE"
			}
			return false
		}

		err := controlPlaneUpdate(t, c)

		require.ErrorContains(t, err, "NOSPACE")
		assert.Len(t, applies(t, c), 2, "the worker and one control plane")
	})
}

func TestSelectNodes(t *testing.T) {
	deployed := &types.ClusterState{Workers: []types.NodeState{
		{VMID: 300, IP: net.ParseIP("127.0.0.20")}, {VMID: 301, IP: net.ParseIP("127.0.0.21")},
	}}
	plan := &types.ReconcilePlan{UpdateConfigs: []types.VMID{300, 301}}

	require.NoError(t, selectNodes(plan, deployed, "127.0.0.21"))
	assert.Equal(t, []types.VMID{301}, plan.UpdateConfigs)
	assert.ErrorContains(t, selectNodes(plan, deployed, "127.0.0.99"), "not a deployed node")
}

func TestReconcile_ProvesAgainJustBeforeSending(t *testing.T) {
	c := bothWorkers(t)
	c.talos.afterDryRun = func() { c.talos.machines = map[string]string{"127.0.0.20": "uuid-devbox"} }

	err := c.reconfigure(t, twoUpdates)

	require.ErrorContains(t, err, "cannot prove which machine this is")
	assert.Empty(t, applies(t, c))
}

func TestReconcilePlan_ChecksEveryNodeIsItsVM(t *testing.T) {
	c := newLiveCluster(t)
	c.reconcilable(t)
	c.talos.machines = map[string]string{"127.0.0.20": "uuid-devbox"}

	err := c.app.RunReconcile(context.Background())

	require.ErrorContains(t, err, "cannot prove which machine this is")
	assert.Contains(t, c.console.String(), "VMID 200 at 127.0.0.10: is its VM")
	assert.Contains(t, c.console.String(), "one at a time")
	assert.Empty(t, applies(t, c))
}

func TestUpdateConfigs_NamesTheWayByHandWhenItCannotSpareANode(t *testing.T) {
	c := bothWorkers(t)
	c.set(t, "nodes", "worker-0 NotReady <none> 1d v1.36.0 127.0.0.20 <none> Talos\n"+
		"worker-1 Ready <none> 1d v1.36.0 127.0.0.21 <none> Talos\n")

	err := c.reconfigure(t, types.ReconcilePlan{UpdateConfigs: []types.VMID{301}})

	require.ErrorContains(t, err, "cannot spare VMID 301")
	assert.ErrorContains(t, err, "talosctl -n 127.0.0.21 apply-config --file clusters/test/nodes/node-worker-301.yaml --dry-run")
}

func TestConfigSettle_OutlastsKubernetesNoticingADeadKubelet(t *testing.T) {
	assert.GreaterOrEqual(t, configSettle, 60*time.Second)
	assert.LessOrEqual(t, configSettle, 90*time.Second)
}
