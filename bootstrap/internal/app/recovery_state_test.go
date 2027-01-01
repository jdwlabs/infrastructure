package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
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

// A failed drain powers nothing off, and the steps must not say otherwise.
func TestRunDown_FailedDrainSaysOnlyWhatHappened(t *testing.T) {
	c := newLiveCluster(t)
	c.failDrains(t)

	require.Error(t, c.app.RunDown(context.Background(), false, false))

	out := c.console.String()
	assert.Contains(t, out, "No VM was powered off or destroyed.")
	assert.Contains(t, out, "uncordon worker-0")
	assert.Contains(t, out, "run it again:\n  talops down\n")
	assert.NotContains(t, out, "qm start")
	assert.NotContains(t, out, "Terraform may have destroyed")
	assert.NotContains(t, out, "--clear-record")
}

func TestRunDown_RefusalAfterTheQuestionWithNothingDoneSaysNothing(t *testing.T) {
	c := newLiveCluster(t)
	c.app.proxmox = &fakeProxmox{err: errors.New("ssh refused")}

	require.Error(t, c.app.RunDown(context.Background(), false, false))

	assert.NotContains(t, c.console.String(), "HOW TO RECOVER")
}

func TestRunInfraDestroy_RecoveryNamesItsOwnCommand(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "apply-fails", "")

	require.Error(t, c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, false, false))

	out := c.console.String()
	assert.Contains(t, out, "To finish the destroy instead (a destroyed VM cannot be started again):\n  talops infra destroy\n")
	assert.NotContains(t, out, "--skip-drain")
}

func TestDestroyRecovery_AfterThePowerOff(t *testing.T) {
	c := newLiveCluster(t)

	c.app.printDestroyRecovery(destroyProgress{vms: []stateVM{{id: 300, node: "pve1"}}, poweredOff: true},
		destroyOptions{again: "talops down", drains: true, allowUnrecorded: true})

	out := c.console.String()
	assert.Contains(t, out, "Nothing was destroyed")
	assert.Contains(t, out, "qm start 300")
	assert.Contains(t, out, "talops down --destroy-unrecorded-vms --skip-drain")
	assert.NotContains(t, out, "--clear-record")
}

// Terraform's guard is gone with the block that declared it; talops keeps its own.
func TestRunInfraDestroy_PlanDeletingAnotherMachineIsRefused(t *testing.T) {
	for name, address := range map[string]string{"devbox": devVMAddress, "haproxy": haproxyAddress} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s force=%v", name, force), func(t *testing.T) {
				c := newLiveCluster(t)
				c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, worker0Address, worker1Address, address))
				before := c.state(t)

				err := c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, force, true)

				require.ErrorContains(t, err, "machine(s) that are no Talos nodes: "+address)
				c.requireUntouched(t, before)
			})
		}
	}
}

// The VMs powered off are the ones that were checked, not a fresh reading.
func TestRunDown_PowersOffOnlyTheCheckedVMs(t *testing.T) {
	c := newLiveCluster(t)
	// No address for the VMs' node, so nothing is actually dialled.
	c.app.Cfg.ProxmoxSSHHost = "unused"
	c.app.Cfg.ProxmoxNodeIPs = map[string]net.IP{"elsewhere": net.ParseIP("192.0.2.1")}

	require.NoError(t, c.app.RunDown(context.Background(), true, false))

	reads := 0
	for _, call := range c.calls(t) {
		if call == "terraform show -json" {
			reads++
		}
	}
	assert.Equal(t, 1, reads, "the state was read again for the power-off")
}

// As after `infra deploy` destroyed the VM: the node is still listed, NotReady.
func TestRunUp_KeptNodeSaysHowToRemoveIt(t *testing.T) {
	c := newLiveCluster(t)
	c.kubernetesHolds(t, "worker-1", "NotReady", "uuid-worker-1")
	script, err := os.ReadFile(filepath.Join(c.bin, "kubectl"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"),
		[]byte(strings.ReplaceAll(string(script), "127.0.0.99", "127.0.0.21")), 0755))
	c.planUp(t)

	_ = c.app.RunUp(context.Background(), false)

	assert.Contains(t, c.console.String(), "kubectl --context test delete node worker-1\n  talops reconcile")
}

func TestReconcile_FailureAfterASavedRemovalHasNothingToFinishFirst(t *testing.T) {
	c := newLiveCluster(t)

	require.Error(t, c.removeByReconcile(t, &types.ReconcilePlan{RemoveWorkers: []types.VMID{301}}))

	out := c.console.String()
	assert.Contains(t, out, "These removals are finished.")
	assert.NotContains(t, out, "Finish the removal first")
}

func TestReconcile_UnsavedRemovalMustBeFinishedFirst(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	c := newLiveCluster(t)
	dir := filepath.Dir(c.stateFile)
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })

	err := c.removeByReconcile(t, &types.ReconcilePlan{RemoveWorkers: []types.VMID{301}})

	require.ErrorContains(t, err, "save state after removing VMID 301")
	require.ErrorContains(t, err, "VMID 301: reset, still in the record")
	out := c.console.String()
	assert.Contains(t, out, "deleted from Kubernetes, still in the record")
	assert.Contains(t, out, "Finish the removal first:\n  talops reconcile")
}

// requireOnlyCordoned fails unless the steps speak of a node that is drained and
// nothing more.
func (c *liveCluster) requireOnlyCordoned(t *testing.T, node string) {
	t.Helper()
	out := c.console.String()
	assert.Contains(t, out, "Not removed, but possibly left cordoned:")
	assert.Contains(t, out, "uncordon "+node)
	assert.NotContains(t, out, "Taken out of the cluster")
	assert.NotContains(t, out, "qm ")
}

func TestRunUp_StopsWithTheNodeOnlyDrained(t *testing.T) {
	allowSeveralVMs(t)
	for name, arrange := range map[string]func(*testing.T, *liveCluster) context.Context{
		"cancelled during the drain": func(t *testing.T, c *liveCluster) context.Context {
			c.withoutWorkers(t)
			c.planUp(t, worker0Address, worker1Address)
			return c.cancelDuring(t, "drain worker-0")
		},
		"quorum lost during the drain": func(t *testing.T, c *liveCluster) context.Context {
			c.controlPlanes(t, 2)
			c.planUp(t, cp2Address)
			c.app.removalTalos = lostDuringDrain{c.talos}
			return context.Background()
		},
		"etcd removal fails": func(t *testing.T, c *liveCluster) context.Context {
			c.controlPlanes(t, 2)
			c.planUp(t, cp2Address)
			c.talos.removeMemberErr = errors.New("etcd is unreachable")
			return context.Background()
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			ctx := arrange(t, c)

			require.Error(t, c.app.RunUp(ctx, false))

			node := "cp-2"
			if name == "cancelled during the drain" {
				node = "worker-0"
			}
			c.requireOnlyCordoned(t, node)
		})
	}
}

func TestRunDown_CancelledDuringTheDrainSpeaksOnlyOfTheDrain(t *testing.T) {
	c := newLiveCluster(t)

	err := c.app.RunDown(c.cancelDuring(t, "drain worker-0"), false, false)

	require.ErrorIs(t, err, context.Canceled)
	out := c.console.String()
	assert.Contains(t, out, "No VM was powered off or destroyed.")
	assert.NotContains(t, out, "qm start")
}
