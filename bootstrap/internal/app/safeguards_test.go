package app

import (
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const degradedVolume = "pvc-1\tdegraded\n"

func TestUpdateConfigs_ChecksAgainBeforeEachNode(t *testing.T) {
	c := bothWorkers(t)
	c.talos.afterDryRun = func() {
		if len(applies(t, c)) > 0 {
			c.set(t, "nodes", "worker-0 NotReady <none> 1d v1.36.0 127.0.0.20 <none> Talos\n"+
				"worker-1 Ready <none> 1d v1.36.0 127.0.0.21 <none> Talos\n")
		}
	}

	err := c.reconfigure(t, twoUpdates)

	require.ErrorContains(t, err, "cannot spare VMID 301")
	assert.Len(t, applies(t, c), 1)
}

func TestUpdateConfigs_WaitsForEtcdOfAControlPlane(t *testing.T) {
	c := reconfigurableControlPlanes(t)
	c.talos.unready = func(address string) bool {
		if address == "127.0.0.10" && strings.Contains(strings.Join(applies(t, c), "\n"), address) {
			c.talos.silent = []string{address}
		}
		return false
	}

	err := controlPlaneUpdate(t, c)

	require.ErrorContains(t, err, "VMID 200 was sent its config and is not back")
	assert.Len(t, applies(t, c), 2, "the worker and the first control plane")
}

func TestUpdateConfigs_RebootsNothingWhileAVolumeIsDegraded(t *testing.T) {
	c := bothWorkers(t)
	c.talos.reboots = []string{"127.0.0.20"}
	c.set(t, "volumes", degradedVolume)

	err := c.reconfigure(t, twoUpdates)

	require.ErrorContains(t, err, "degraded Longhorn volume")
	assert.Empty(t, applies(t, c))
	assert.Equal(t, -1, firstCall(c.calls(t), "kubectl --context test drain"))
}

func TestUpdateConfigs_WaitsForTheVolumesAfterANode(t *testing.T) {
	c := bothWorkers(t)
	c.talos.unready = func(string) bool {
		if len(applies(t, c)) > 0 {
			c.set(t, "volumes", degradedVolume)
		}
		return false
	}

	err := c.reconfigure(t, twoUpdates)

	require.ErrorContains(t, err, "VMID 300 is back, but")
	assert.Len(t, applies(t, c), 1)
}

func TestUpdateConfigs_StopsAtARebootThePlanDidNotShow(t *testing.T) {
	c := bothWorkers(t)
	c.talos.reboots = []string{"127.0.0.20"}
	plan := twoUpdates
	plan.Reboots = map[types.VMID]bool{300: false, 301: false}

	err := c.reconfigure(t, plan)

	require.ErrorContains(t, err, "would now reboot, which the plan did not show")
	assert.Empty(t, applies(t, c))
}
