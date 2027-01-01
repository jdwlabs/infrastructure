package app

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoval_AnswerFromAnUnlistedMemberDoesNotCount(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.answersAs = map[string]uint64{"127.0.0.11": 99}

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		threeControlPlanes("127.0.0.10", "127.0.0.11", "127.0.0.12"), []types.VMID{202}, nil)

	require.ErrorContains(t, err, "VMID 201 (not an etcd member)")
}

// silencedAfterReset loses a control plane once a node has been reset.
type silencedAfterReset struct{ *fakeTalos }

func (f silencedAfterReset) GetEtcdStatus(ctx context.Context, ip net.IP) (talos.EtcdStatus, error) {
	calls, err := os.ReadFile(f.calls)
	if err != nil {
		return talos.EtcdStatus{}, err
	}
	if ip.String() == "127.0.0.11" && strings.Contains(string(calls), "talos reset") {
		return talos.EtcdStatus{}, context.DeadlineExceeded
	}
	return f.fakeTalos.GetEtcdStatus(ctx, ip)
}

// A worker leaves and a control plane is replaced: the replacement is asked about
// again once the worker is gone.
func TestRunUp_RechecksReplacementsAfterTheRemovals(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	c.planReplace(t, cp2Address, worker1Address)
	c.app.removalTalos = silencedAfterReset{c.talos}

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "would violate etcd quorum")
	assert.ErrorContains(t, err, "Already removed from the cluster and the record: VMIDs [301]")
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestRunUp_ReplacingTheOnlyControlPlaneIsRefused(t *testing.T) {
	c := newLiveCluster(t)
	c.planReplace(t, cp0Address)
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "no recorded control plane would remain")
	c.requireNothingRemoved(t)
	assert.Equal(t, before, c.state(t))
}
