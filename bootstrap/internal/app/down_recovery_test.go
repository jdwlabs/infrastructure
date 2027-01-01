package app

import (
	"context"
	"testing"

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
