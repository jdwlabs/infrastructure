package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeploy_RefusesToDeleteAnotherMachine(t *testing.T) {
	for _, actions := range [][]string{{"delete"}, {"delete", "create"}, {"create", "delete"}} {
		for _, address := range []string{devVMAddress, haproxyAddress} {
			for command, deploy := range map[string]func(*liveCluster) error{
				"up": func(c *liveCluster) error { return c.app.RunUp(context.Background(), false) },
				"infra deploy": func(c *liveCluster) error {
					return c.app.RunInfraDeploy(context.Background(), c.app.Cfg.TerraformDir, false)
				},
				"infra deploy without the summary": func(c *liveCluster) error {
					return c.app.RunInfraDeploy(context.Background(), c.app.Cfg.TerraformDir, true)
				},
			} {
				c := newLiveCluster(t)
				c.app.Cfg.DestroyUnrecordedVMs = true
				plan, err := json.Marshal(terraform.PlanOutput{ResourceChanges: []terraform.ResourceChange{{
					Address: address, Type: "proxmox_virtual_environment_vm",
					Change: terraform.Change{Actions: actions, Before: map[string]interface{}{"vm_id": 900}},
				}}})
				require.NoError(t, err)
				c.set(t, "plan-exit", "2")
				c.set(t, "plan.json", string(plan))

				err = deploy(c)

				require.ErrorContains(t, err, "no Talos nodes: "+address, "%s %v", command, actions)
				assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"), "%s %v", command, actions)
			}
		}
	}
}
