package app

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cordonedWorker = "worker-0 Ready <none> 1d v1.36.0 127.0.0.20 <none> Talos\n" +
	"worker-1 Ready,SchedulingDisabled <none> 1d v1.36.0 127.0.0.21 <none> Talos\n"

const uncordonWorker = "kubectl --context test uncordon worker-1"

func TestReconcile_SendsNoConfigWhileANodeIsLeftCordoned(t *testing.T) {
	for name, vmid := range map[string]types.VMID{"another node": 300, "the cordoned node": 301} {
		t.Run(name, func(t *testing.T) {
			c := bothWorkers(t)
			c.set(t, "nodes", cordonedWorker)

			err := c.reconfigure(t, types.ReconcilePlan{UpdateConfigs: []types.VMID{vmid}})

			require.ErrorContains(t, err, "cordoned node(s) worker-1")
			assert.ErrorContains(t, err, uncordonWorker)
			assert.Empty(t, applies(t, c))
		})
	}
}

func TestReconcile_SaysThatANodeIsLeftCordoned(t *testing.T) {
	t.Run("a run that sends no new config", func(t *testing.T) {
		c := bothWorkers(t)
		c.set(t, "nodes", cordonedWorker)

		require.NoError(t, c.reconfigure(t, types.ReconcilePlan{}))

		assert.Contains(t, c.console.String(), uncordonWorker)
	})
	t.Run("nothing to change", func(t *testing.T) {
		c := bothWorkers(t)
		c.set(t, "nodes", cordonedWorker)
		defaults := types.TestConfig()
		c.app.Cfg.ControlPlaneEndpoint, c.app.Cfg.HAProxyIP = defaults.ControlPlaneEndpoint, defaults.HAProxyIP
		c.app.Cfg.ProxmoxNodeIPs = map[string]net.IP{"pve1": net.ParseIP("127.0.0.1")}
		c.app.Cfg.SkipPreflight = true
		c.app.Cfg.IngressHTTPNodePort, c.app.Cfg.IngressTLSNodePort = defaults.IngressHTTPNodePort, defaults.IngressTLSNodePort
		c.controlPlanesWanted(t, 0)
		c.recordsCurrentConfigs(t)

		require.NoError(t, c.app.RunReconcile(context.Background()))

		assert.Contains(t, c.console.String(), uncordonWorker)
		assert.Empty(t, applies(t, c))
	})
}

func TestReconcilePlan_SaysThatANodeIsLeftCordoned(t *testing.T) {
	c := newLiveCluster(t)
	c.reconcilable(t)
	c.set(t, "nodes", "worker-0 Ready,SchedulingDisabled <none> 1d v1.36.0 127.0.0.20 <none> Talos\n")

	_ = c.app.RunReconcile(context.Background())

	assert.Contains(t, c.console.String(), "kubectl --context test uncordon worker-0")
}

func TestRunUpgrade_StopsWhileANodeIsLeftCordoned(t *testing.T) {
	deps := &mockUpgradeDeps{cordoned: "192.168.1.41"}
	deployed := singleWorkerState()
	deployed.Workers[0].IP = net.ParseIP("192.168.1.41")

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)

	require.ErrorContains(t, err, "uncordon node-192.168.1.41")
	assert.Zero(t, deps.upgradeCount)
}

func TestRunUpgrade_StopsWhenTheNodesCannotBeListed(t *testing.T) {
	deps := &mockUpgradeDeps{listErr: assert.AnError}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)

	require.ErrorContains(t, err, "the nodes could not be listed")
	assert.Zero(t, deps.upgradeCount)
}

// recordsCurrentConfigs records every listed node as configured for what the
// tfvars say now, so that a run sends none a config.
func (c *liveCluster) recordsCurrentConfigs(t *testing.T) {
	t.Helper()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(context.Background())
	require.NoError(t, err)
	deployed := c.deployed(t)
	for vmid, spec := range desired {
		path := mgr.NodeConfigPath(vmid, spec.Role)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte("config"), 0600))
		hash, err := talos.HashFile(path)
		require.NoError(t, err)
		templateHash, err := talos.NewClient(c.app.Cfg).NodeTemplateHash(spec)
		require.NoError(t, err)
		mgr.UpdateNodeState(&deployed, vmid, recordedIP(&deployed, vmid).String(), hash, templateHash, spec.Role)
	}
	c.record(t, deployed)
}
