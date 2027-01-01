package app

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allowSeveralVMs lets a test hand a run a plan with more than one VM, to reach
// the checks behind the one-VM rule.
func allowSeveralVMs(t *testing.T) {
	t.Helper()
	saved := severalVMsGuard
	severalVMsGuard = func(*terraform.PlanOutput) error { return nil }
	t.Cleanup(func() { severalVMsGuard = saved })
}

// planActions makes the next deploy plan take actions on addresses.
func (c *liveCluster) planActions(t *testing.T, actions string, addresses ...string) {
	t.Helper()
	c.planUp(t, addresses...)
	c.set(t, "plan.json", strings.ReplaceAll(upPlanJSON(t, addresses...), `["delete"]`, actions))
}

func TestDeploy_ChangesOnlyOneTalosVMInARun(t *testing.T) {
	for name, deploy := range deploys {
		for kind, actions := range map[string]string{
			"update": `["update"]`, "replace": `["delete","create"]`, "delete": `["delete"]`,
		} {
			t.Run(name+" "+kind, func(t *testing.T) {
				c := newLiveCluster(t)
				c.controlPlanes(t, 3)
				c.planActions(t, actions, cp0Address, cp1Address)
				before := c.state(t)

				err := deploy(c)

				require.ErrorContains(t, err, "the plan changes 2 Talos VMs")
				assert.ErrorContains(t, err, cp0Address+" ("+kind+", VMID 200)")
				assert.ErrorContains(t, err, cp1Address+" ("+kind+", VMID 201)")
				assert.ErrorContains(t, err, "one at a time")
				c.requireUntouched(t, before)
			})
		}
		t.Run(name+" a node and the load balancer", func(t *testing.T) {
			c := newLiveCluster(t)
			c.planActions(t, `["update"]`, worker0Address, haproxyAddress)
			before := c.state(t)

			err := deploy(c)

			require.ErrorContains(t, err, "a Talos VM and the load balancer")
			assert.ErrorContains(t, err, haproxyAddress)
			c.requireUntouched(t, before)
		})
		t.Run(name+" two load balancers", func(t *testing.T) {
			c := newLiveCluster(t)
			second := strings.Replace(haproxyAddress, "haproxy-1", "haproxy-2", 1)
			c.planActions(t, `["update"]`, haproxyAddress, second)
			before := c.state(t)

			err := deploy(c)

			require.ErrorContains(t, err, "the plan changes 2 load balancer VMs")
			assert.ErrorContains(t, err, second)
			c.requireUntouched(t, before)
		})
		t.Run(name+" several new VMs", func(t *testing.T) {
			c := newLiveCluster(t)
			c.planActions(t, `["create"]`, cp1Address, cp2Address, worker1Address)

			_ = deploy(c)

			assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
		})
	}
}

// updatedCluster has three control planes and one worker, all well.
func updatedCluster(t *testing.T) *liveCluster {
	t.Helper()
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	recorded := c.deployed(t)
	recorded.Workers = recorded.Workers[:1]
	c.record(t, recorded)
	return c
}

func TestDeploy_UpdatesAVMOnlyWhileTheClusterCanSpareIt(t *testing.T) {
	for name, deploy := range deploys {
		t.Run(name+" another control plane is down", func(t *testing.T) {
			c := updatedCluster(t)
			c.planActions(t, `["update"]`, cp0Address)
			c.talos.silent = []string{"127.0.0.11"}

			err := deploy(c)

			require.ErrorContains(t, err, "cannot spare VMID 200")
			assert.ErrorContains(t, err, "etcd quorum needs 2 healthy members")
			assert.ErrorContains(t, err, "apply -var-file=")
			assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
		})
		t.Run(name+" refused before the question", func(t *testing.T) {
			c := updatedCluster(t)
			c.planActions(t, `["update"]`, cp0Address)
			c.talos.silent = []string{"127.0.0.11"}
			c.app.Cfg.AutoApprove = false
			answerPrompts(t, "n")

			require.ErrorContains(t, deploy(c), "cannot spare VMID 200")

			assert.NotContains(t, c.console.String(), "Proceed with deployment")
		})
		t.Run(name+" lost while the question waited", func(t *testing.T) {
			c := updatedCluster(t)
			c.planActions(t, `["update"]`, cp0Address)
			c.app.Cfg.AutoApprove = false
			answerPrompts(t, "y")
			c.app.Session.Console = &onWrite{Writer: c.console, trigger: "Proceed with deployment", act: func() {
				c.talos.silent = []string{"127.0.0.11"}
			}}

			err := deploy(c)

			require.ErrorContains(t, err, "cannot spare VMID 200")
			assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
		})
		t.Run(name+" all well", func(t *testing.T) {
			c := updatedCluster(t)
			c.planActions(t, `["update"]`, cp0Address)

			_ = deploy(c)

			assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
		})
		t.Run(name+" it is the one that is down", func(t *testing.T) {
			c := updatedCluster(t)
			c.planActions(t, `["update"]`, cp0Address)
			c.talos.silent = []string{"127.0.0.10"}

			_ = deploy(c)

			assert.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
		})
	}
}

// The rule knows the Talos VMs by their resource names, so a rename or a move in
// the Terraform files has to change them too.
func TestTalosNodeTargets_NameTheResourcesOfTheTerraformFiles(t *testing.T) {
	files, err := filepath.Glob("../../../terraform/*.tf")
	require.NoError(t, err)
	var declared []string
	for _, file := range files {
		content, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, match := range vmResource.FindAllStringSubmatch(string(content), -1) {
			declared = append(declared, "proxmox_virtual_environment_vm."+match[1])
		}
	}

	others := []string{loadBalancerResource, "proxmox_virtual_environment_vm.dev_vm",
		"proxmox_virtual_environment_vm.devbox2", "proxmox_virtual_environment_vm.gpu_inference"}
	assert.ElementsMatch(t, slices.Concat(talosNodeTargets, others), declared)
}

var vmResource = regexp.MustCompile(`resource "proxmox_virtual_environment_vm" "([^"]+)"`)
