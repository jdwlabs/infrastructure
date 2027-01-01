package app

import (
	"context"
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// threeControlPlanes records VMIDs 200 to 202 at these addresses.
func threeControlPlanes(ips ...string) []types.NodeState {
	var nodes []types.NodeState
	for i, ip := range ips {
		nodes = append(nodes, types.NodeState{VMID: types.VMID(200 + i), IP: net.ParseIP(ip)})
	}
	return nodes
}

// 201 is dead and was taken out of etcd, and its record has the address of 200.
func TestRemoval_TwoRecordsOnOneAddressAreRefused(t *testing.T) {
	for name, tt := range map[string]struct{ departing, replaced []types.VMID }{
		"removing":  {departing: []types.VMID{202}},
		"replacing": {replaced: []types.VMID{202}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.talos.members = etcdMembers("127.0.0.10", "127.0.0.12")

			_, err := checkControlPlaneRemoval(context.Background(), c.talos,
				threeControlPlanes("127.0.0.10", "127.0.0.10", "127.0.0.12"), tt.departing, tt.replaced)

			require.ErrorContains(t, err, "VMID 200 and VMID 201 are recorded with the same address 127.0.0.10")
		})
	}
}

func TestRemoval_OneMemberAnsweringTwiceIsRefused(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.answersAs = map[string]uint64{"127.0.0.11": 10}

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), []types.VMID{202}, nil)

	require.ErrorContains(t, err, "answer as the same etcd member 000000000000000a")
}

// etcd was recovered to one member on 200; the record still has all three.
func TestRemoval_ReplacingANonMemberIsAllowed(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.members = etcdMembers("127.0.0.10")
	c.talos.silent = []string{"127.0.0.11", "127.0.0.12"}

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), nil, []types.VMID{201})

	require.NoError(t, err)
}

func TestRemoval_ReplacingAMemberBesideANonMemberIsRefused(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11")
	c.talos.silent = []string{"127.0.0.12"}

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), nil, []types.VMID{201, 202})

	require.ErrorContains(t, err, "would violate etcd quorum")
}

// The removals of the recovery route in the README, after etcd is recovered on
// one survivor: one control plane per run, while the other is still off and
// listed.
func TestReconcile_RemovesDeadControlPlanesOneRunAtATimeAfterEtcdRecovery(t *testing.T) {
	c := newLiveCluster(t)
	c.reconcilable(t)
	c.app.Cfg.PlanMode = false
	c.app.Cfg.AllowFailedDrain = true
	c.controlPlanes(t, 3)
	c.recordsCurrentConfigs(t)
	c.failDrains(t)
	c.talos.members = etcdMembers("127.0.0.10")
	c.talos.silent = []string{"127.0.0.11", "127.0.0.12"}
	c.talos.machines = map[string]string{"127.0.0.11": "", "127.0.0.12": ""}

	for run, left := range [][]types.VMID{{200, 201}, {200}} {
		c.controlPlanesWanted(t, len(left))

		// The load balancer push, which has no stand-in, ends the run.
		require.ErrorContains(t, c.app.RunReconcile(context.Background()), "HAProxy update failed")

		var recorded []types.VMID
		for _, cp := range c.deployed(t).ControlPlanes {
			recorded = append(recorded, cp.VMID)
		}
		require.ElementsMatch(t, left, recorded, "run %d", run+1)
	}
	assert.Equal(t, -1, firstCall(c.calls(t), "talos apply"))
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform"))
}

func TestRemoval_LostQuorumNamesTheRecoveryRoute(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.silent = []string{"127.0.0.10", "127.0.0.11", "127.0.0.12"}

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), []types.VMID{202}, nil)

	require.ErrorContains(t, err, `"Lost etcd quorum" in terraform/README.md`)
}

// talosctl reads a member ID as hexadecimal.
func TestRemoval_UnknownMemberIsNamedAsTalosctlReadsIt(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.members = append(etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12"),
		talos.EtcdMember{ID: 0x327e88294e54db55, Hostname: "talos-old"})

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), []types.VMID{202}, nil)

	require.ErrorContains(t, err, "327e88294e54db55 (talos-old)")
	require.ErrorContains(t, err, "never one that")
}

// 201 answers as the member listed at the address 202 is recorded with, and 202
// is off: removing 201 would take one of two members.
func TestRemoval_LeavingServerThatIsAMemberElsewhereIsRefused(t *testing.T) {
	for name, members := range map[string][]string{
		"nothing listed at its address": {"127.0.0.10", "127.0.0.12"},
		"another listed at its address": {"127.0.0.10", "127.0.0.11", "127.0.0.12"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.talos.members = etcdMembers(members...)
			c.talos.answersAs = map[string]uint64{"127.0.0.11": 12}
			c.talos.silent = []string{"127.0.0.12"}

			_, err := checkControlPlaneRemoval(context.Background(), c.talos,
				threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), []types.VMID{201}, nil)

			require.ErrorContains(t, err, "VMID 201, recorded at 127.0.0.11, answers as etcd member 000000000000000c")
		})
	}
}
