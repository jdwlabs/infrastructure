package app

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelledDuringReset is Ctrl-C arriving while a node resets.
type cancelledDuringReset struct {
	*fakeTalos
	cancel context.CancelFunc
}

func (f cancelledDuringReset) ResetNode(ctx context.Context, ip net.IP, graceful bool) error {
	_ = f.fakeTalos.ResetNode(ctx, ip, graceful)
	f.cancel()
	return context.Canceled
}

func TestRunUp_CancelledDuringTheResetSaysTheTruth(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.app.removalTalos = cancelledDuringReset{c.talos, cancel}

	err := c.app.RunUp(ctx, false)

	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "VMID 301: deleted from Kubernetes, not reset, still in the record; the reset FAILED")
	assert.NotContains(t, err.Error(), "uncordon")
	out := c.console.String()
	assert.Contains(t, out, "VMID 301 (127.0.0.21, Kubernetes node worker-1), deleted from Kubernetes, still in the record")
	assert.Contains(t, out, "Finish the removal first:\n  talops up")
	assert.NotContains(t, out, "talops reconcile", "a node the record lists is not added again")
	assert.NotContains(t, out, "qm start")
	assert.NotContains(t, out, "uncordon")
}

func TestReconcile_SilentControlPlaneIsNotToBeStartedAgain(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	c.talos.machines = map[string]string{"127.0.0.12": ""}

	require.Error(t, c.removeByReconcile(t, &types.ReconcilePlan{RemoveControlPlanes: []types.VMID{202}}))

	out := c.console.String()
	assert.Contains(t, out, "VMID 202 did not answer at 127.0.0.12 and was NOT reset")
	assert.Contains(t, out, "out of etcd, deleted from Kubernetes, dropped from the record")
	assert.Contains(t, out, "Keep its VM off:\n  qm stop 202")
	assert.NotContains(t, out, "qm start 202")
}

func TestReconcile_ResetNodeCanBeAddedBack(t *testing.T) {
	c := newLiveCluster(t)

	require.Error(t, c.removeByReconcile(t, &types.ReconcilePlan{RemoveWorkers: []types.VMID{301}}))

	out := c.console.String()
	assert.Contains(t, out, "put it in the tfvars, start its VM if it is off, and reconcile")
	assert.Contains(t, out, "qm start 301")
}

func TestRunUp_FailedResetIsNotReportedAsReset(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.set(t, "apply-fails", "")
	c.talos.resetErr = errors.New("reset refused")
	saved := applyRetryDelay
	applyRetryDelay = 0
	t.Cleanup(func() { applyRetryDelay = saved })

	require.Error(t, c.app.RunUp(context.Background(), false))

	out := c.console.String()
	assert.Contains(t, out, "Taken out of the cluster but NOT reset:")
	assert.NotContains(t, out, "Already reset")
	assert.Contains(t, out, "qm stop 301")
}
