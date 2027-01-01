package app

import (
	"context"
	"testing"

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
