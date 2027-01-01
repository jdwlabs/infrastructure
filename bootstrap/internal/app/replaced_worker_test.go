package app

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// planReplaces makes the next deploy plan replace the VMs at addresses.
func (c *liveCluster) planReplaces(t *testing.T, addresses ...string) {
	t.Helper()
	plan := terraform.PlanOutput{}
	for _, address := range addresses {
		plan.ResourceChanges = append(plan.ResourceChanges, terraform.ResourceChange{
			Address: address,
			Type:    "proxmox_virtual_environment_vm",
			Change: terraform.Change{
				Actions: []string{"delete", "create"},
				Before:  map[string]interface{}{"vm_id": vmIDs[address]},
			},
		})
	}
	data, err := json.Marshal(plan)
	require.NoError(t, err)
	c.set(t, "plan-exit", "2")
	c.set(t, "plan.json", string(data))
}

var deploys = map[string]func(*liveCluster) error{
	"up": func(c *liveCluster) error { return c.app.RunUp(context.Background(), false) },
	"infra deploy": func(c *liveCluster) error {
		return c.app.RunInfraDeploy(context.Background(), c.app.Cfg.TerraformDir, false)
	},
}

// keepsWorkers records only the nodes the tfvars list, so nothing is departing.
func (c *liveCluster) keepsWorkers(t *testing.T) {
	t.Helper()
	recorded := c.deployed(t)
	recorded.Workers = recorded.Workers[:1]
	c.record(t, recorded)
}

func TestDeploy_DrainsAReplacedWorkerBeforeApplying(t *testing.T) {
	for name, deploy := range deploys {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.keepsWorkers(t)
			c.planReplaces(t, worker0Address)

			_ = deploy(c)

			calls := c.calls(t)
			drained, applied := firstCall(calls, "kubectl --context test drain worker-0"), firstCall(calls, "terraform apply")
			require.NotEqual(t, -1, drained, calls)
			assert.Greater(t, applied, drained)
			assert.NotEqual(t, -1, firstCall(calls, "talos reset 127.0.0.20"))
		})
	}
}

func TestDeploy_ReplacesNoWorkerThatIsNotProven(t *testing.T) {
	for name, deploy := range deploys {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.keepsWorkers(t)
			c.planReplaces(t, worker0Address)
			c.talos.machines = map[string]string{"127.0.0.20": "uuid-devbox"}

			err := deploy(c)

			require.ErrorContains(t, err, "cannot prove which machine this is")
			assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
			c.requireNothingRemoved(t)
		})
	}
}

func TestDeploy_ReplacesOnlyOneWorkerAtATime(t *testing.T) {
	allowSeveralVMs(t)
	for name, deploy := range deploys {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.planReplaces(t, worker0Address, worker1Address)
			c.app.Cfg.DestroyUnrecordedVMs = true
			// Both stay wanted.
			c.wantsBothWorkers(t)

			err := deploy(c)

			require.ErrorContains(t, err, "only one may be replaced in a run")
			assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
			c.requireNothingRemoved(t)
		})
	}
}

func (c *liveCluster) wantsBothWorkers(t *testing.T) {
	t.Helper()
	tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
	require.NoError(t, err)
	both := strings.Replace(string(tfvars), "talos_worker_configuration = [\n", "talos_worker_configuration = [\n"+
		"  {\n    node_name = \"pve1\"\n    vm_name   = \"worker-1\"\n    vmid      = 301\n"+
		"    cpu_cores = 4\n    memory    = 8192\n    disk_size = 50\n  },\n", 1)
	require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars, []byte(both), 0644))
}
