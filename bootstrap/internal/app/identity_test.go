package app

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// DHCP gave the address of worker-1 to worker-0, and the record did not follow.
func TestRemoval_AnotherNodeAtTheAddressIsRefused(t *testing.T) {
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.kubernetesLists(t, listedControlPlane, [2]string{"worker-0", "127.0.0.21"})
			c.talos.machines = map[string]string{"127.0.0.21": "uuid-worker-0"}

			err := remove(t, c)

			require.ErrorContains(t, err, "the server answering there is another one")
			require.ErrorContains(t, err, "Kubernetes node worker-0 is listed there")
			c.requireNodesAlone(t)
		})
	}
}

func TestRemoval_UnprovenIdentityChangesNothing(t *testing.T) {
	for name, tt := range map[string]struct {
		arrange func(*testing.T, *liveCluster)
		want    string
	}{
		"another node, machine silent": {func(t *testing.T, c *liveCluster) {
			c.kubernetesLists(t, listedControlPlane, [2]string{"worker-0", "127.0.0.21"})
			c.talos.machines = map[string]string{"127.0.0.21": ""}
		}, "node worker-0 listed there is not the VM"},
		"another server, not in Kubernetes": {func(t *testing.T, c *liveCluster) {
			c.kubernetesLists(t, listedControlPlane, listedWorker)
			c.talos.machines = map[string]string{"127.0.0.21": "uuid-other"}
		}, "uuid-other"},
		"server answers without an identity": {func(_ *testing.T, c *liveCluster) {
			c.talos.uuidErr = errors.New("permission denied")
		}, "could not be read"},
		"Proxmox unreadable": {func(_ *testing.T, c *liveCluster) {
			c.app.proxmox = &fakeProxmox{err: errors.New("ssh refused")}
		}, "ssh refused"},
		"VM deleted, node still listed": {func(_ *testing.T, c *liveCluster) {
			c.app.proxmox = &fakeProxmox{gone: []int{301}}
			c.talos.machines = map[string]string{"127.0.0.21": ""}
		}, "delete node worker-1"},
	} {
		for command, remove := range removals {
			t.Run(name+" "+command, func(t *testing.T) {
				c := newLiveCluster(t)
				tt.arrange(t, c)

				require.ErrorContains(t, remove(t, c), tt.want)

				c.requireNodesAlone(t)
			})
		}
	}
}

// A dead machine is removed from the cluster, and nothing is sent to its address.
func TestRemoval_SilentMachineIsNotReset(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.machines = map[string]string{"127.0.0.21": ""}

	require.NoError(t, removals["reconcile"](t, c))

	assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
	assert.Len(t, c.deployed(t).Workers, 1)
}

// movedDuringDrain hands every address to another machine once a node is drained.
type movedDuringDrain struct{ *fakeTalos }

func (m movedDuringDrain) SystemUUID(ctx context.Context, ip net.IP) (string, error) {
	if calls, err := os.ReadFile(m.calls); err == nil && strings.Contains(string(calls), " drain ") {
		return "uuid-other", nil
	}
	return m.fakeTalos.SystemUUID(ctx, ip)
}

func TestRemoval_AddressTakenDuringTheDrainIsNotReset(t *testing.T) {
	c := newLiveCluster(t)
	c.app.removalTalos = movedDuringDrain{c.talos}

	err := removals["reconcile"](t, c)

	require.ErrorContains(t, err, "the server answering there is another one")
	require.ErrorContains(t, err, "VMID 301: drained and still cordoned")
	assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
	assert.Len(t, c.deployed(t).Workers, 2)
}

func TestRunDown_NodeUnderAnotherRecordedAddressIsNotDrainedAsIt(t *testing.T) {
	for name, nodes := range map[string][][2]string{
		// worker-1 runs where worker-0 was recorded, and worker-0 is off.
		"moved":          {listedControlPlane, {"worker-1", "127.0.0.20"}},
		"shared address": {listedControlPlane, listedWorker, {"worker-9", "127.0.0.20"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.kubernetesLists(t, nodes...)

			require.Error(t, c.app.RunDown(context.Background(), false, false))

			calls := c.calls(t)
			assert.Equal(t, -1, firstCall(calls, "terraform apply"))
			for _, call := range calls {
				assert.NotContains(t, call, "drain worker")
			}
		})
	}
}

func TestRunDown_AllowFailedDrainNeverDrainsAnUnprovenNode(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesLists(t, listedControlPlane, [2]string{"worker-0", "127.0.0.21"})
	c.app.Cfg.AllowFailedDrain = true

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	for _, call := range c.calls(t) {
		assert.NotContains(t, call, "drain worker-0")
	}
}
