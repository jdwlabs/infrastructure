package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kubernetesHolds makes the cluster list one node besides cp-0, at an address the
// record does not have.
func (c *liveCluster) kubernetesHolds(t *testing.T, name, status, uuid string) {
	t.Helper()
	script := "#!/bin/sh\necho \"kubectl $*\" >> \"$(dirname \"$0\")/calls\"\ncase \"$*\" in\n" +
		"*systemUUID*) echo \"cp-0 uuid-cp-0\"; echo \"" + name + " " + uuid + "\" ;;\n" +
		"*\"get nodes\"*)\n\techo \"cp-0 Ready control-plane 1d v1 127.0.0.10 <none> Talos\"\n" +
		"\techo \"" + name + " " + status + " <none> 1d v1 127.0.0.99 <none> Talos\" ;;\nesac\n"
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(script), 0755))
}

// staleCleanups are the two commands that clean up stale nodes.
var staleCleanups = map[string]func(*testing.T, *liveCluster) error{
	"prune-nodes": func(_ *testing.T, c *liveCluster) error { return c.app.RunPruneNodes(context.Background()) },
	"reconcile": func(t *testing.T, c *liveCluster) error {
		ctx := context.Background()
		c.app.Cfg.DryRun = true
		mgr := state.NewManager(c.app.Cfg, c.app.Logger)
		desired, err := mgr.LoadDesiredState(ctx)
		require.NoError(t, err)
		deployed, err := mgr.LoadDeployedState(ctx)
		require.NoError(t, err)
		return c.app.executePlan(ctx, &types.ReconcilePlan{}, desired, deployed, nil, mgr, nil,
			talos.NewClient(c.app.Cfg), kubectl.NewClient(c.app.Logger))
	},
}

// removed reports whether the command deleted the node, or would have.
func (c *liveCluster) removedNode(t *testing.T, name string) bool {
	t.Helper()
	deleted := strings.Contains(strings.Join(c.calls(t), "\n"), "delete node "+name)
	return deleted || strings.Contains(c.console.String(), "Would delete stale node "+name)
}

func TestStaleCleanup_KeepsWhatItCannotProveGone(t *testing.T) {
	for name, tt := range map[string]struct {
		status, uuid string
		proxmox      proxmoxVMs
		why          string
	}{
		"cordoned and healthy":  {status: "Ready,SchedulingDisabled", uuid: "uuid-worker-1"},
		"cordoned and NotReady": {status: "NotReady,SchedulingDisabled", uuid: "uuid-other", why: "cordoned"},
		"a recorded VM":         {status: "NotReady", uuid: "uuid-worker-1", why: "it is VMID 301"},
		"no system UUID":        {status: "NotReady", why: "no system UUID"},
		"Proxmox unreadable": {status: "NotReady", uuid: "uuid-other",
			proxmox: &fakeProxmox{err: errors.New("ssh refused")}, why: "ssh refused"},
		"Proxmox has none of the VMs": {status: "NotReady", uuid: "uuid-other",
			proxmox: &fakeProxmox{gone: []int{200, 300, 301}}, why: "has none of these VMs"},
	} {
		for command, clean := range staleCleanups {
			t.Run(name+" "+command, func(t *testing.T) {
				c := newLiveCluster(t)
				c.kubernetesHolds(t, "worker-1", tt.status, tt.uuid)
				if tt.proxmox != nil {
					c.app.proxmox = tt.proxmox
				}

				_ = clean(t, c)

				assert.False(t, c.removedNode(t, "worker-1"))
				assert.Contains(t, c.console.String(), tt.why)
			})
		}
	}
}

func TestStaleCleanup_DeletesANodeThatIsNoVM(t *testing.T) {
	for command, clean := range staleCleanups {
		t.Run(command, func(t *testing.T) {
			c := newLiveCluster(t)
			c.kubernetesHolds(t, "ghost", "NotReady", "uuid-other")

			_ = clean(t, c)

			assert.True(t, c.removedNode(t, "ghost"))
		})
	}
}
