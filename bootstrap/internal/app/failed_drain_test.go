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

// failDrains makes every drain fail and leaves the other kubectl calls working.
func (c *liveCluster) failDrains(t *testing.T) {
	t.Helper()
	script := `#!/bin/sh
case "$*" in *" drain "*)
	echo "kubectl $*" >> "$(dirname "$0")/calls"
	echo "cannot evict pod: disruption budget" >&2
	exit 1
;;
esac
` + fakeKubectl[len("#!/bin/sh\n"):]
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(script), 0755))
}

func TestRunUp_FailedDrainStopsBeforeReset(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)
	c.planUp(t, worker1Address)
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "--allow-failed-drain")
	calls := c.calls(t)
	assert.Equal(t, -1, firstCall(calls, "talos reset"))
	assert.Equal(t, -1, firstCall(calls, "terraform apply"))
	assert.Equal(t, before, c.state(t))
}

func TestRunDown_FailedDrainStopsBeforeDestroy(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)
	before := c.state(t)

	err := c.app.RunDown(context.Background(), false, false)

	require.ErrorContains(t, err, "--allow-failed-drain")
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
	assert.Equal(t, before, c.state(t))
}

func TestRunDown_AllowFailedDrainDestroysAnyway(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)
	c.app.Cfg.AllowFailedDrain = true

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
}

// kubernetesWithout lists the cluster with one node's line missing.
func (c *liveCluster) kubernetesWithout(t *testing.T, node string) {
	t.Helper()
	var kept []string
	for _, line := range strings.Split(fakeKubectl, "\n") {
		if !strings.Contains(line, `echo "`+node+" ") {
			kept = append(kept, line)
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(strings.Join(kept, "\n")), 0755))
}

// A run that stopped between deleting a node and recording it is rerun.
func TestRunUp_NodeAlreadyGoneFromKubernetesIsRemoved(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesWithout(t, "worker-1")
	c.planUp(t, worker1Address)

	// The reconcile that follows the apply needs a fuller configuration.
	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "configuration incomplete")
	calls := c.calls(t)
	assert.NotEqual(t, -1, firstCall(calls, "talos reset 127.0.0.21"))
	assert.NotEqual(t, -1, firstCall(calls, "terraform apply"))
}

func TestRunDown_NodeAlreadyGoneFromKubernetesIsDestroyed(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesWithout(t, "worker-1")

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestRunUp_FailedNodeLookupStops(t *testing.T) {
	for name, getNodes := range map[string]string{"kubectl fails": "exit 1", "no node listed": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			script := "#!/bin/sh\ncase \"$*\" in *\"get nodes\"*) " + getNodes + " ;; esac\n"
			require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(script), 0755))
			c.planUp(t, worker1Address)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "--allow-failed-drain")
			assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
		})
	}
}
