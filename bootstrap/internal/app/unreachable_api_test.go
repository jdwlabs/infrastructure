package app

import (
	"context"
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

// breakTool makes a stand-in binary fail.
func (c *liveCluster) breakTool(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, name), []byte("#!/bin/sh\nexit 1\n"), 0755))
}

func TestReconcile_UnreachableAPIKeepsTheRecord(t *testing.T) {
	for _, tt := range []struct {
		name        string
		autoApprove bool
		answer      string
	}{
		{name: "declined", answer: "n"},
		{name: "auto-approve does not confirm", autoApprove: true, answer: "y"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.breakTool(t, "kubectl")
			c.breakTool(t, "talosctl")
			c.talos.dead = "127.0.0.10"
			c.app.Cfg.AutoApprove = tt.autoApprove
			answerPrompts(t, tt.answer)
			before := c.state(t)
			mgr := state.NewManager(c.app.Cfg, c.app.Logger)
			desired, err := mgr.LoadDesiredState(context.Background())
			require.NoError(t, err)
			deployed, err := mgr.LoadDeployedState(context.Background())
			require.NoError(t, err)

			err = c.app.executePlan(context.Background(), &types.ReconcilePlan{}, desired, deployed,
				map[types.VMID]*types.LiveNode{200: {VMID: 200, IP: net.ParseIP("127.0.0.10")}},
				mgr, nil, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))

			assert.ErrorContains(t, err, "bootstrap record is unchanged")
			assert.Equal(t, before, c.state(t))
			assert.True(t, deployed.BootstrapCompleted)
			assert.Len(t, deployed.ControlPlanes, 1)
			assert.Len(t, deployed.Workers, 2)
		})
	}
}

// The client failing says nothing about a control plane that still answers.
func TestReconcile_NoRebuildWhileAControlPlaneAnswers(t *testing.T) {
	for _, tt := range []struct {
		name    string
		arrange func(t *testing.T, c *liveCluster)
		cause   string
	}{
		{name: "its Kubernetes port", cause: "did not say which it is", arrange: func(t *testing.T, c *liveCluster) {
			c.talos.dead = "127.0.0.10"
			listener, err := net.Listen("tcp", "127.0.0.10:6443")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
		}},
		{name: "its etcd members", cause: "connection refused", arrange: func(*testing.T, *liveCluster) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.breakTool(t, "kubectl")
			c.breakTool(t, "talosctl")
			c.app.Cfg.AutoApprove = false
			answerPrompts(t, "y")
			tt.arrange(t, c)
			before := c.state(t)
			mgr := state.NewManager(c.app.Cfg, c.app.Logger)
			desired, err := mgr.LoadDesiredState(context.Background())
			require.NoError(t, err)
			deployed, err := mgr.LoadDeployedState(context.Background())
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			err = c.app.executePlan(ctx, &types.ReconcilePlan{}, desired, deployed,
				map[types.VMID]*types.LiveNode{200: {VMID: 200, IP: net.ParseIP("127.0.0.10")}},
				mgr, nil, talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))

			assert.ErrorContains(t, err, "no rebuild is offered")
			assert.ErrorContains(t, err, "apply-config --file <file> --dry-run")
			assert.ErrorContains(t, err, tt.cause, "the real error is not shown")
			assert.NotContains(t, c.console.String(), "Clear the bootstrap record")
			assert.Equal(t, before, c.state(t))
			assert.Len(t, deployed.ControlPlanes, 1)
		})
	}
}
