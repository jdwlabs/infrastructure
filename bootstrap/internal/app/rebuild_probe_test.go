package app

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rebuild runs a reconcile whose kubeconfig cannot be refreshed, over a record
// with these control planes, answering yes if it offers to rebuild.
func (c *liveCluster) rebuild(t *testing.T, controlPlanes []types.NodeState) error {
	t.Helper()
	c.breakTool(t, "kubectl")
	c.breakTool(t, "talosctl")
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "n")
	recorded := c.deployed(t)
	recorded.ControlPlanes = controlPlanes
	c.record(t, recorded)
	ctx := context.Background()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	return c.app.executePlan(ctx, &types.ReconcilePlan{}, desired, deployed, map[types.VMID]*types.LiveNode{},
		mgr, nil, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))
}

func TestReconcile_NoRebuildUnlessEveryControlPlaneWasAsked(t *testing.T) {
	first := types.NodeState{VMID: 200, IP: net.ParseIP("127.0.0.10")}
	for name, tt := range map[string]struct {
		second  types.NodeState
		arrange func(*fakeTalos)
		want    string
	}{
		"first hangs, second answers": {types.NodeState{VMID: 201, IP: net.ParseIP("127.0.0.11")},
			func(f *fakeTalos) { f.hung = "127.0.0.10" }, "control plane 127.0.0.11 answers"},
		"one has no address": {types.NodeState{VMID: 201},
			func(f *fakeTalos) { f.dead = "127.0.0.10" }, "VMID(s) [201] could not be asked"},
		"only Talos answers": {types.NodeState{VMID: 201, IP: net.ParseIP("127.0.0.11")},
			func(f *fakeTalos) { f.membersErr = errors.New("etcd is down") }, "control plane 127.0.0.10 answers"},
	} {
		t.Run(name, func(t *testing.T) {
			saved := controlPlaneProbeTimeout
			controlPlaneProbeTimeout = 100 * time.Millisecond
			t.Cleanup(func() { controlPlaneProbeTimeout = saved })
			c := newLiveCluster(t)
			tt.arrange(c.talos)

			err := c.rebuild(t, []types.NodeState{first, tt.second})

			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, c.console.String(), "Clear the bootstrap record")
		})
	}
}
