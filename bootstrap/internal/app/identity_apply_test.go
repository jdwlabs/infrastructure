package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// applyTo runs a plan over a cluster of workers only, which needs no load
// balancer to get as far as the configs.
func (c *liveCluster) applyTo(t *testing.T, plan types.ReconcilePlan, live map[types.VMID]*types.LiveNode) error {
	t.Helper()
	recorded := c.deployed(t)
	recorded.ControlPlanes = nil
	if len(plan.AddWorkers) > 0 {
		recorded.Workers = nil
	}
	c.record(t, recorded)
	ctx := context.Background()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	return c.app.executePlan(ctx, &plan, desired, deployed, live, mgr, nil,
		talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))
}

// generatesConfigs lets the run render a node config, which it does before it
// applies one.
func (c *liveCluster) generatesConfigs(t *testing.T) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"[ \"$1\" = version ] && echo 'Talos v1.99.0'\n" +
		"while [ $# -gt 0 ]; do [ \"$1\" = --output ] && echo config > \"$2\"; shift; done\n"
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "talosctl"), []byte(script), 0755))
	base := []byte("machine:\n  kubelet:\n    image: kubelet:v1.36.0\n  install:\n    image: installer\n")
	for _, name := range []string{"control-plane.yaml", "worker.yaml"} {
		require.NoError(t, os.WriteFile(filepath.Join(c.app.Cfg.SecretsDir, name), base, 0600))
	}
	c.app.Cfg.TalosVersion = "v1.14.4"
	c.app.Cfg.KubernetesVersion, c.app.Cfg.InstallerImage = "v1.36.0", "installer"
}

var wrongMachines = map[string]func(*liveCluster){
	"another machine answers":  func(c *liveCluster) { c.talos.machines = map[string]string{"127.0.0.20": "uuid-devbox"} },
	"the machine says nothing": func(c *liveCluster) { c.talos.uuidErr = errors.New("connection refused") },
	"Proxmox cannot be asked":  func(c *liveCluster) { c.app.proxmox = &fakeProxmox{err: errors.New("no route")} },
	"Proxmox has no such VM":   func(c *liveCluster) { c.app.proxmox = &fakeProxmox{gone: []int{300}} },
}

func TestReconcile_ReconfiguresOnlyTheProvenMachine(t *testing.T) {
	plan := types.ReconcilePlan{UpdateConfigs: []types.VMID{300}}
	for name, arrange := range wrongMachines {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			arrange(c)

			err := c.applyTo(t, plan, nil)

			require.ErrorContains(t, err, "cannot prove which machine this is")
			assert.ErrorContains(t, err, "talops reconcile")
			assert.Equal(t, -1, firstCall(c.calls(t), "talos apply"))
		})
	}
	t.Run("the VM itself", func(t *testing.T) {
		c := newLiveCluster(t)
		c.generatesConfigs(t)

		require.NoError(t, c.applyTo(t, plan, nil))

		assert.NotEqual(t, -1, firstCall(c.calls(t), "talos apply 127.0.0.20"))
	})
}

func TestReconcile_ConfiguresABlankMachineOnlyIfProven(t *testing.T) {
	plan := types.ReconcilePlan{AddWorkers: []types.VMID{300}}
	live := map[types.VMID]*types.LiveNode{300: {VMID: 300, IP: net.ParseIP("127.0.0.20")}}
	for name, arrange := range wrongMachines {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			arrange(c)

			err := c.applyTo(t, plan, live)

			require.ErrorContains(t, err, "cannot prove which machine this is")
			assert.ErrorContains(t, err, "No config was sent to VMID 300")
			assert.Equal(t, -1, firstCall(c.calls(t), "talos apply"))
		})
	}
	t.Run("the VM itself", func(t *testing.T) {
		c := newLiveCluster(t)

		err := c.applyTo(t, plan, live)

		require.ErrorIs(t, err, errApplied)
		calls := c.calls(t)
		asked, applied := firstCall(calls, "talos maintenance-uuid 127.0.0.20"), firstCall(calls, "talos apply 127.0.0.20")
		assert.NotEqual(t, -1, asked)
		assert.Greater(t, applied, asked)
	})
}

func TestReconcile_SaysHowToGoOnWithAServerThatIsOff(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.machines = map[string]string{"127.0.0.20": ""}

	err := c.applyTo(t, types.ReconcilePlan{UpdateConfigs: []types.VMID{300}}, nil)

	require.ErrorContains(t, err, "start its VM or take it out of the tfvars")
}

func TestReconcile_DoesNotSayNothingWasSentAfterAnAttempt(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.movesAfterSend = true

	err := c.applyTo(t, types.ReconcilePlan{AddWorkers: []types.VMID{300}},
		map[types.VMID]*types.LiveNode{300: {VMID: 300, IP: net.ParseIP("127.0.0.20")}})

	require.ErrorContains(t, err, "An earlier attempt sent VMID 300 its config")
	assert.NotContains(t, err.Error(), "No config was sent")
}
