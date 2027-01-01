package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Three control planes are listed and one of those that stay is dead, so taking
// a healthy one out would leave one answering member of two.
func TestRemoval_ListedButDeadMemberDoesNotCount(t *testing.T) {
	for name, break_ := range map[string]func(*fakeTalos){
		"refuses": func(f *fakeTalos) { f.silent = []string{"127.0.0.11"} },
		"hangs":   func(f *fakeTalos) { f.hung = "127.0.0.11" },
	} {
		t.Run(name, func(t *testing.T) {
			saved := etcdProbeTimeout
			etcdProbeTimeout = 100 * time.Millisecond
			t.Cleanup(func() { etcdProbeTimeout = saved })
			c := newLiveCluster(t)
			c.planUp(t, cp2Address)
			c.controlPlanes(t, 2)
			break_(c.talos)
			before := c.state(t)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "would violate etcd quorum")
			assert.ErrorContains(t, err, "Not answering: VMID 201")
			c.requireNothingRemoved(t)
			assert.Equal(t, before, c.state(t))
		})
	}
}

func TestRemoval_DeadDepartingMemberCanBeRemoved(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	c.talos.silent = []string{"127.0.0.12"}

	removal, err := checkControlPlaneRemoval(context.Background(), c.talos,
		c.deployed(t).ControlPlanes, []types.VMID{202}, nil)

	require.NoError(t, err)
	assert.Equal(t, "127.0.0.10", removal.endpoint.String())
}

// Two control planes leave and one of them is already out of etcd.
func TestRemoval_ComparesMembersWithEveryRecordedControlPlane(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	deployed := c.deployed(t)
	deployed.ControlPlanes = append(deployed.ControlPlanes,
		types.NodeState{VMID: 203, IP: net.ParseIP("127.0.0.13")},
		types.NodeState{VMID: 204, IP: net.ParseIP("127.0.0.14")})
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12", "127.0.0.13")

	removal, err := checkControlPlaneRemoval(context.Background(), c.talos,
		deployed.ControlPlanes, []types.VMID{203, 204}, nil)

	require.NoError(t, err)
	assert.Equal(t, map[types.VMID]bool{204: true}, removal.gone)
}

func TestRemoval_ThreeToOneWithAnUnrecordedMemberIsRefused(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.planUp(t, cp1Address, cp2Address)
	c.controlPlanes(t, 1)
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12", "127.0.0.99")
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "match no recorded control plane")
	c.requireNothingRemoved(t)
	assert.Equal(t, before, c.state(t))
}

// planReplace makes the next deploy plan delete and recreate addresses.
func (c *liveCluster) planReplace(t *testing.T, addresses ...string) {
	t.Helper()
	c.planUp(t, addresses...)
	plan, err := os.ReadFile(filepath.Join(c.bin, "plan.json"))
	require.NoError(t, err)
	c.set(t, "plan.json", strings.ReplaceAll(string(plan), `["delete"]`, `["delete","create"]`))
}

func TestRunUp_ReplacingAControlPlaneIsChecked(t *testing.T) {
	allowSeveralVMs(t)
	for name, tt := range map[string]struct {
		replaced []string
		silent   []string
	}{
		"another is dead": {replaced: []string{cp2Address}, silent: []string{"127.0.0.11"}},
		"two at once":     {replaced: []string{cp1Address, cp2Address}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.planReplace(t, tt.replaced...)
			c.controlPlanes(t, 3)
			c.talos.silent = tt.silent
			before := c.state(t)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "would violate etcd quorum")
			c.requireNothingRemoved(t)
			assert.Equal(t, before, c.state(t))
		})
	}
}

func TestRunUp_ReplacingTheDeadControlPlaneIsAllowed(t *testing.T) {
	c := newLiveCluster(t)
	c.planReplace(t, cp2Address)
	c.controlPlanes(t, 3)
	c.talos.silent = []string{"127.0.0.12"}

	// The reconcile that follows the apply needs a fuller configuration.
	require.ErrorContains(t, c.app.RunUp(context.Background(), false), "configuration incomplete")

	calls := c.calls(t)
	assert.NotEqual(t, -1, firstCall(calls, "terraform apply"))
	assert.Equal(t, -1, firstCall(calls, "talos reset"))
	out := c.console.String()
	assert.Contains(t, out, "Their etcd members are not removed")
	assert.Contains(t, out, "old etcd member 000000000000000c")
	assert.Contains(t, out, "apply-config --insecure --file clusters/test/nodes/node-control-plane-202.yaml")
	assert.Contains(t, out, "Remove only an old ID listed above")
	assert.Contains(t, out, "Never remove an ID that `etcd status` of a running server reports")
}

func TestRunInfraDeploy_ChecksDestroyedControlPlanes(t *testing.T) {
	allowSeveralVMs(t)
	for name, tt := range map[string]struct {
		destroyed, silent []string
		wantErr           string
	}{
		"another is dead": {destroyed: []string{cp2Address}, silent: []string{"127.0.0.11"}, wantErr: "would violate etcd quorum"},
		"two at once":     {destroyed: []string{cp1Address, cp2Address}, wantErr: "would violate etcd quorum"},
		"one of three":    {destroyed: []string{cp2Address}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.planReplace(t, tt.destroyed...)
			c.controlPlanes(t, 3)
			c.talos.silent = tt.silent

			err := c.app.RunInfraDeploy(context.Background(), c.app.Cfg.TerraformDir, false)

			applied := firstCall(c.calls(t), "terraform apply") != -1
			if tt.wantErr == "" {
				require.NoError(t, err)
				assert.True(t, applied)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, applied)
		})
	}
}

func TestRunInfraDeploy_UnrecordedControlPlaneIsRefused(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, cp2Address)

	err := c.app.RunInfraDeploy(context.Background(), c.app.Cfg.TerraformDir, false)

	require.ErrorContains(t, err, "--destroy-unrecorded-vms")
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestReconcile_NoResetAfterAFailedEtcdRemoval(t *testing.T) {
	for name, fail := range map[string]func(*fakeTalos){
		"member not found": func(f *fakeTalos) { f.memberErr = errors.New("not found") },
		"removal fails":    func(f *fakeTalos) { f.removeMemberErr = errors.New("etcd is unreachable") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.controlPlanes(t, 3)
			fail(c.talos)

			err := c.removeByReconcile(t, &types.ReconcilePlan{RemoveControlPlanes: []types.VMID{202}})

			require.ErrorContains(t, err, "remove etcd member of VMID 202")
			assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
			assert.Len(t, c.deployed(t).ControlPlanes, 3)
		})
	}
}
