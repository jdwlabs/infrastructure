package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withoutWorkers takes both workers out of the tfvars.
func (c *liveCluster) withoutWorkers(t *testing.T) {
	t.Helper()
	tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
	require.NoError(t, err)
	controlPlanes, _, ok := strings.Cut(string(tfvars), "talos_worker_configuration")
	require.True(t, ok)
	require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars,
		[]byte(controlPlanes+"talos_worker_configuration = []\n"), 0644))
}

// failDrainOf makes the drain of one node fail.
func (c *liveCluster) failDrainOf(t *testing.T, node string) {
	t.Helper()
	script := "#!/bin/sh\ncase \"$*\" in *\" drain " + node + " \"*) exit 1 ;; esac\n" + fakeKubectl[len("#!/bin/sh\n"):]
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(script), 0755))
}

func TestRunUp_StopNamesWhatWasRemovedAndHowToGoOn(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.withoutWorkers(t)
	c.failDrainOf(t, "worker-1")
	c.planUp(t, worker0Address, worker1Address)

	err := c.app.RunUp(context.Background(), false)

	for _, want := range []string{
		"Already removed from the cluster and the record: VMIDs [300].",
		"VMID 301: may be cordoned, the drain did not finish",
		"Run the command again first",
		"Terraform has applied nothing",
		"`talops up` again",
	} {
		assert.ErrorContains(t, err, want)
	}
	// The command is printed once, in the recovery steps.
	assert.Equal(t, 1, strings.Count(c.console.String()+err.Error(), "uncordon worker-1"))
}

func TestReconcile_FailedDrainStopsAndSaysSo(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)

	err := removals["reconcile"](t, c)

	require.ErrorContains(t, err, "--allow-failed-drain")
	require.ErrorContains(t, err, "Already removed from the cluster and the record: none.")
	require.ErrorContains(t, err, "`talops reconcile` again")
	assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
	assert.Len(t, c.deployed(t).Workers, 2)
}
