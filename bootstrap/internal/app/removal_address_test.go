package app

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (c *liveCluster) requireNodesAlone(t *testing.T) {
	t.Helper()
	c.requireNothingRemoved(t)
	for _, call := range c.calls(t) {
		assert.NotContains(t, call, " cordon ")
		assert.NotContains(t, call, " delete node ")
	}
}

// reconcileRemoved runs the removals of a reconcile up to the load balancer
// update, which these tests do not configure.
func reconcileRemoved(t *testing.T, c *liveCluster, vmids ...types.VMID) error {
	t.Helper()
	err := c.removeByReconcile(t, &types.ReconcilePlan{RemoveWorkers: vmids})
	if err != nil && strings.Contains(err.Error(), "HAProxy IP is required") {
		return nil
	}
	return err
}

// removals are the ways to take worker-1, VMID 301, out of the cluster.
var removals = map[string]func(*testing.T, *liveCluster) error{
	"up": func(t *testing.T, c *liveCluster) error {
		c.planUp(t, worker1Address)
		return c.app.RunUp(context.Background(), false)
	},
	"reconcile": func(t *testing.T, c *liveCluster) error {
		return reconcileRemoved(t, c, 301)
	},
}

// DHCP gave the address of worker-1 to worker-0, and the record followed.
func TestRemoval_AddressRecordedTwiceIsRefused(t *testing.T) {
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			deployed := c.deployed(t)
			deployed.Workers[0].IP = net.ParseIP("127.0.0.21")
			c.record(t, deployed)

			require.ErrorContains(t, remove(t, c), "the same address 127.0.0.21")

			c.requireNodesAlone(t)
		})
	}
}
