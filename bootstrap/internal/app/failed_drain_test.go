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

// kubernetesLists makes the cluster list these nodes, as name and address. The
// record of a live cluster holds cp-0, worker-0 and worker-1.
func (c *liveCluster) kubernetesLists(t *testing.T, nodes ...[2]string) {
	t.Helper()
	var list, uuids strings.Builder
	for _, node := range nodes {
		uuids.WriteString("\techo \"" + node[0] + " uuid-" + node[0] + "\"\n")
		list.WriteString("\techo \"" + node[0] + " Ready <none> 1d v1.36.0 " + node[1] + " <none> Talos\"\n")
	}
	script := "#!/bin/sh\necho \"kubectl $*\" >> \"$(dirname \"$0\")/calls\"\ncase \"$*\" in\n*systemUUID*)\n" + uuids.String() + "\t;;\n*\"get nodes\"*)\n" +
		list.String() + "\t;;\nesac\n"
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(script), 0755))
}

var (
	listedControlPlane = [2]string{"cp-0", "127.0.0.10"}
	listedWorker       = [2]string{"worker-0", "127.0.0.20"}
)

// A run that stopped between deleting a node and recording it is rerun.
func TestRunUp_NodeAlreadyGoneFromKubernetesIsRemoved(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesLists(t, listedControlPlane, listedWorker)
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
	c.kubernetesLists(t, listedControlPlane, listedWorker)

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
}

// The node may be running under an address the record does not know.
func TestRemoval_NodeUnderAnUnrecordedAddressStops(t *testing.T) {
	for name, run := range map[string]func(*liveCluster) error{
		"up": func(c *liveCluster) error {
			c.planUp(t, worker1Address)
			return c.app.RunUp(context.Background(), false)
		},
		"down": func(c *liveCluster) error { return c.app.RunDown(context.Background(), false, false) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.kubernetesLists(t, listedControlPlane, listedWorker, [2]string{"worker-1", "127.0.0.99"})

			require.ErrorContains(t, run(c), "--allow-failed-drain")

			calls := c.calls(t)
			assert.Equal(t, -1, firstCall(calls, "talos reset"))
			assert.Equal(t, -1, firstCall(calls, "terraform apply"))
		})
	}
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

func TestRemoval_AllowFailedDrainRemovesAnyway(t *testing.T) {
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.failDrains(t)
			c.app.Cfg.AllowFailedDrain = true

			err := remove(t, c)

			// `up` goes on to a reconcile that needs a fuller configuration.
			if name == "up" {
				require.ErrorContains(t, err, "configuration incomplete")
			} else {
				require.NoError(t, err)
			}
			assert.NotEqual(t, -1, firstCall(c.calls(t), "talos reset 127.0.0.21"))
		})
	}
}

func TestRunUp_SaysWhenTheProxmoxHostOfAFailedDrainIsDown(t *testing.T) {
	c := newLiveCluster(t)
	c.app.proxmox = &fakeProxmox{down: "pve2"}
	c.failDrains(t)
	c.planUp(t, worker1Address)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "Proxmox host pve2 is down")
}
