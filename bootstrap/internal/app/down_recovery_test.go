package app

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partlyDestroyed leaves the state without worker-0, which the record lists.
func partlyDestroyed(t *testing.T, c *liveCluster) {
	t.Helper()
	c.set(t, "state-list", cp0Address+"\n"+worker1Address+"\n"+devVMAddress+"\n")
	c.set(t, "state.json", stateShowJSON(t, cp0Address, worker1Address))
	c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, worker1Address))
}

func TestRunDown_FinishesAPartlyCompletedDestroy(t *testing.T) {
	c := newLiveCluster(t)
	partlyDestroyed(t, c)

	require.NoError(t, c.app.RunDown(context.Background(), true, false))

	assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
	assert.Contains(t, c.console.String(), "lists VMID(s) [300]")
}

func TestRunDown_PlanWithAnUnrecordedVMStops(t *testing.T) {
	for name, force := range map[string]bool{"plain": false, "force": true} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, worker0Address, cp1Address))
			before := c.state(t)

			err := c.app.RunDown(context.Background(), false, force)

			require.ErrorContains(t, err, "destroy plan deletes Talos VM(s) [201]")
			c.requireUntouched(t, before)
		})
	}
}

func TestRunInfraDestroy_FailedApplyNeverFallsBackToAnUncheckedDestroy(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "apply-fails", "")

	err := c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, true, false)

	require.ErrorContains(t, err, "terraform apply")
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform destroy"))
}

func TestRunInfraDestroy_RefusedPlanNeverFallsBackToAnUncheckedDestroy(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "plan-exit", "1")

	err := c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, true, false)

	require.Error(t, err)
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform destroy"))
}

func TestRunInfraDestroy_UnrecordedVMsStop(t *testing.T) {
	c := newLiveCluster(t)
	c.record(t, types.ClusterState{ClusterName: "test", BootstrapCompleted: true,
		ControlPlanes: []types.NodeState{{VMID: 900}}})
	c.app.Cfg.DestroyUnrecordedVMs = true
	before := c.state(t)

	err := c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, true, false)

	require.ErrorContains(t, err, "talops down --destroy-unrecorded-vms")
	c.requireUntouched(t, before)
}

func TestRunInfraDestroy_UnrecordedVMInThePlanStops(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, cp1Address, devVMAddress))
	before := c.state(t)

	err := c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, true, false)

	require.ErrorContains(t, err, "destroy plan deletes Talos VM(s) [201]")
	c.requireUntouched(t, before)
}

func TestRunInfraDestroy_NoTalosVMsWithARecordedClusterStops(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "state-list", devVMAddress+"\n")
	c.set(t, "plan.json", destroyPlanJSON(t, devVMAddress))
	before := c.state(t)

	err := c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, true, false)

	require.ErrorContains(t, err, "lists no Talos nodes")
	c.requireUntouched(t, before)
}

func TestRunInfraDestroy_SaysToClearTheRecord(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "state-after", "")

	require.NoError(t, c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, true, false))

	assert.Contains(t, c.console.String(), "talops down --clear-record")
}

func TestRunDown_FailedApplyPrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "apply-fails", "")

	require.Error(t, c.app.RunDown(context.Background(), false, false))

	out := c.console.String()
	assert.Contains(t, out, "HOW TO RECOVER")
	assert.Contains(t, out, "VMID 300 on pve1 (Kubernetes node worker-0)")
	assert.Contains(t, out, "qm start 300")
	assert.Contains(t, out, "kubectl --context test uncordon worker-1")
	assert.Contains(t, out, "talops down --skip-drain")
	assert.Contains(t, out, "talops down --clear-record")
}

func TestRunDown_FailedDrainPrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)

	require.Error(t, c.app.RunDown(context.Background(), false, false))

	assert.Contains(t, c.console.String(), "kubectl --context test uncordon worker-0")
}

func TestRunDown_CancelledAfterTheDrainPrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)

	err := c.app.RunDown(c.cancelDuring(t, "drain worker-0"), false, false)

	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, c.console.String(), "kubectl --context test uncordon worker-0")
}

func TestRunDown_UnreadableFinalStatePrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "lose-state-after", "")

	require.Error(t, c.app.RunDown(context.Background(), true, false))

	out := c.console.String()
	assert.Contains(t, out, "qm status 200")
	assert.NotContains(t, out, "uncordon", "nothing was drained")
}

func TestRunDown_RunAfterAnUnreadableStateSaysHowToGoOn(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "state-unreadable", "")

	err := c.app.RunDown(context.Background(), true, false)

	require.ErrorContains(t, err, "state list` working, then run the command again")
	require.ErrorContains(t, err, "[200 300 301]")
	require.ErrorContains(t, err, "talops down --clear-record")
}

func TestRunDown_RunAfterTheVMsAreGoneNamesThem(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "state-list", devVMAddress+"\n")

	err := c.app.RunDown(context.Background(), true, false)

	require.ErrorContains(t, err, "lists none of VMIDs [200 300 301]")
}

func TestRunDown_RefusalBeforeAnyNodeIsTouchedPrintsNoRecovery(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "plan-exit", "1")

	require.Error(t, c.app.RunDown(context.Background(), false, false))

	assert.NotContains(t, c.console.String(), "HOW TO RECOVER")
}

// Nothing was drained or powered off, so there is nothing to recover from.
func TestRunDown_IdentityRefusalPrintsNoRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesLists(t, listedControlPlane, [2]string{"worker-0", "127.0.0.21"})

	require.ErrorContains(t, c.app.RunDown(context.Background(), false, false), "no node was drained")

	assert.NotContains(t, c.console.String(), "HOW TO RECOVER")
}

func TestRunUp_FailedApplyAfterRemovalPrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.set(t, "apply-fails", "")
	saved := applyRetryDelay
	applyRetryDelay = time.Millisecond
	t.Cleanup(func() { applyRetryDelay = saved })

	require.Error(t, c.app.RunUp(context.Background(), false))

	out := c.console.String()
	assert.Contains(t, out, "VMID 301 (127.0.0.21, Kubernetes node worker-1)")
	assert.Contains(t, out, "talops up")
	assert.Contains(t, out, "qm start 301")
	assert.NotContains(t, out, "uncordon")
}

func TestRunUp_FailedDrainPrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.failDrains(t)

	require.Error(t, c.app.RunUp(context.Background(), false))

	assert.Contains(t, c.console.String(), "kubectl --context test uncordon worker-1")
}

func TestReconcile_FailedRemovalPrintsRecoverySteps(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)

	require.Error(t, c.reconcileRemoval(t, context.Background(), 202))

	assert.Contains(t, c.console.String(), "kubectl --context test uncordon cp-2")
}

// A silent machine is taken out of the cluster, which must not read as wiped.
func TestRunUp_RecoveryStepsTellResetFromNotReset(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.withoutWorkers(t)
	c.talos.machines = map[string]string{"127.0.0.20": ""}
	c.planUp(t, worker0Address, worker1Address)
	c.set(t, "apply-fails", "")
	saved := applyRetryDelay
	applyRetryDelay = time.Millisecond
	t.Cleanup(func() { applyRetryDelay = saved })

	require.Error(t, c.app.RunUp(context.Background(), false))

	out := c.console.String()
	_, notReset, ok := strings.Cut(out, "Taken out of the cluster but NOT reset:")
	require.True(t, ok, out)
	reset, _, _ := strings.Cut(out[strings.Index(out, "Already reset"):], "Taken out")
	assert.Contains(t, notReset, "VMID 300")
	assert.Contains(t, reset, "VMID 301")
	assert.NotContains(t, reset, "VMID 300")
}

// reconcilable gives the cluster what reconcile needs to get as far as its plan,
// with node configs that count as current so that none is generated.
func (c *liveCluster) reconcilable(t *testing.T) {
	t.Helper()
	defaults := types.TestConfig()
	c.app.Cfg.ControlPlaneEndpoint = defaults.ControlPlaneEndpoint
	c.app.Cfg.HAProxyIP = defaults.HAProxyIP
	c.app.Cfg.KubernetesVersion = defaults.KubernetesVersion
	c.app.Cfg.TalosVersion = defaults.TalosVersion
	c.app.Cfg.InstallerImage = defaults.InstallerImage
	c.app.Cfg.IngressHTTPNodePort = defaults.IngressHTTPNodePort
	c.app.Cfg.IngressTLSNodePort = defaults.IngressTLSNodePort
	c.app.Cfg.ProxmoxNodeIPs = map[string]net.IP{"pve1": net.ParseIP("127.0.0.1")}
	c.app.Cfg.SkipPreflight = true
	c.app.Cfg.PlanMode = true

	ctx := context.Background()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	require.NoError(t, mgr.LoadTerraformExtras(ctx))
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	talosClient := talos.NewClient(c.app.Cfg)
	for vmid, spec := range desired {
		path := mgr.NodeConfigPath(vmid, spec.Role)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte("config"), 0600))
		hash, err := talosClient.NodeTemplateHash(spec)
		require.NoError(t, err)
		mgr.SetNodeTemplateHash(deployed, vmid, spec.Role, hash)
	}
	c.record(t, *deployed)
	// The plan asks each node to be reconfigured what that takes.
	c.generatesConfigs(t)
}

func TestRunUp_ReconcileLeavesNodesWhoseVMThePlanKeeps(t *testing.T) {
	for name, arrange := range map[string]func(*testing.T, *liveCluster){
		"other changes": func(t *testing.T, c *liveCluster) { c.planUp(t) },
		"no changes":    func(*testing.T, *liveCluster) {},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.reconcilable(t)
			arrange(t, c)

			require.NoError(t, c.app.RunUp(context.Background(), false))

			assert.Contains(t, c.console.String(), "RECONCILIATION PLAN")
			assert.NotContains(t, c.console.String(), "Remove 1 worker")
		})
	}
}

func TestKeepNodes_DropsTheReAddOfAKeptRoleChange(t *testing.T) {
	app := &App{keptVMs: map[types.VMID]bool{300: true}}
	plan := &types.ReconcilePlan{RemoveWorkers: []types.VMID{300, 301}, AddControlPlanes: []types.VMID{300}}

	app.keepNodes(plan)

	assert.Equal(t, []types.VMID{301}, plan.RemoveWorkers)
	assert.Empty(t, plan.AddControlPlanes)
}

// Recovery names only the nodes that were identified and so drained.
func TestRunDown_RecoveryUncordonsOnlyTheNodesItDrained(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesLists(t, listedControlPlane, [2]string{"worker-0", "127.0.0.21"})
	c.app.Cfg.AllowFailedDrain = true
	c.set(t, "apply-fails", "")

	require.Error(t, c.app.RunDown(context.Background(), false, false))

	out := c.console.String()
	assert.Contains(t, out, "uncordon cp-0")
	assert.NotContains(t, out, "uncordon worker-0")
}
