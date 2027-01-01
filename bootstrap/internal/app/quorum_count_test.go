package app

import (
	"context"
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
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
