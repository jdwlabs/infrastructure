package app

import (
	"context"
	"os"
	"path/filepath"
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
