package app

import (
	"context"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// neverStarted is a cluster whose record says so.
func neverStarted(t *testing.T) *liveCluster {
	t.Helper()
	c := newLiveCluster(t)
	c.reconcilable(t)
	c.app.Cfg.PlanMode = false
	recorded := c.deployed(t)
	recorded.BootstrapCompleted = false
	c.record(t, recorded)
	return c
}

var startingRuns = map[string]func(*liveCluster) error{
	"reconcile": func(c *liveCluster) error { return c.app.RunReconcile(context.Background()) },
	"up":        func(c *liveCluster) error { return c.app.RunUp(context.Background(), true) },
}

func TestBootstrap_StopsWhenEtcdWasAlreadyStarted(t *testing.T) {
	for name, run := range startingRuns {
		t.Run(name, func(t *testing.T) {
			c := neverStarted(t)
			before := c.state(t)

			err := run(c)

			require.ErrorContains(t, err, "says it was never started, but etcd at 127.0.0.10 answers with 3 member(s)")
			assert.ErrorContains(t, err, "bootstrap_completed")
			assert.Empty(t, applies(t, c))
			assert.Equal(t, before, c.state(t))
		})
	}
	// etcd that is down answers nothing, and only says so when asked to start.
	t.Run("etcd refuses to start", func(t *testing.T) {
		c := neverStarted(t)
		c.talos.membersErr = assert.AnError
		c.talos.bootstrapErr = talos.ErrEtcdStarted

		err := startingRuns["reconcile"](c)

		require.ErrorContains(t, err, "says it was already started")
		assert.Empty(t, applies(t, c))
		assert.NotContains(t, c.state(t), `"bootstrap_completed": true`)
	})
}

func TestBootstrap_StartsANewCluster(t *testing.T) {
	t.Run("blank machines take their config", func(t *testing.T) {
		c := newLiveCluster(t)
		c.generatesConfigs(t)
		c.talos.membersErr = assert.AnError
		c.record(t, types.ClusterState{ClusterName: "test"})

		err := c.applyTo(t, types.ReconcilePlan{NeedsBootstrap: true, AddControlPlanes: []types.VMID{200}},
			map[types.VMID]*types.LiveNode{200: {VMID: 200, IP: []byte{127, 0, 0, 10}}})

		require.ErrorIs(t, err, errApplied)
		assert.NotEqual(t, -1, firstCall(c.calls(t), "talos apply 127.0.0.10"))
	})
	t.Run("etcd is started where the configs already are", func(t *testing.T) {
		c := neverStarted(t)
		recorded := c.deployed(t)
		recorded.ControlPlanes = recorded.ControlPlanes[:1]
		c.record(t, recorded)
		c.talos.membersErr = assert.AnError

		_ = startingRuns["reconcile"](c)

		assert.NotEqual(t, -1, firstCall(c.calls(t), "talos bootstrap 127.0.0.10"))
		assert.True(t, c.deployed(t).BootstrapCompleted)
	})
}
