package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

const loadBalancerResource = "proxmox_virtual_environment_vm.haproxy"

// disruption is what a plan does to an existing VM that can take it down:
// "update", "replace", "delete", or "" for one it creates or leaves alone.
func disruption(actions []string) string {
	deletes := slices.Contains(actions, "delete")
	switch {
	case deletes && slices.Contains(actions, "create"):
		return "replace"
	case deletes:
		return "delete"
	case slices.Contains(actions, "update"):
		return "update"
	}
	return ""
}

// disrupted lists the changes of a plan that can take down a VM under one of
// the resources.
func disrupted(plan *terraform.PlanOutput, resources []string) []terraform.ResourceChange {
	var changes []terraform.ResourceChange
	for _, rc := range plan.ResourceChanges {
		if inTargets(rc.Address, resources) && disruption(rc.Change.Actions) != "" {
			changes = append(changes, rc)
		}
	}
	return changes
}

func describeChanges(changes []terraform.ResourceChange) string {
	var described []string
	for _, rc := range changes {
		vmid := ""
		if id, ok := rc.Change.Before["vm_id"].(float64); ok {
			vmid = fmt.Sprintf(", VMID %.0f", id)
		}
		described = append(described, fmt.Sprintf("%s (%s%s)", rc.Address, disruption(rc.Change.Actions), vmid))
	}
	return strings.Join(described, "; ")
}

// refuseSeveralVMs refuses a plan that can take down more than one Talos VM or
// load balancer VM, or one of each. Terraform works on several at
// once and the provider may reboot each. The load balancer is the way to the API,
// so with it down a node that reboots can neither rejoin nor be watched. VMs
// that are only created hold nothing up yet, so any number may be.
func refuseSeveralVMs(plan *terraform.PlanOutput) error {
	nodes := disrupted(plan, talosNodeTargets)
	const oneAtATime = `Do them one at a time, and check the cluster before the next: let the tfvars differ ` +
		`for one VM only and run the command again. For a change that comes from the Terraform files or the ` +
		`provider and reaches every VM, follow "One VM at a time" in terraform/README.md`
	if len(nodes) > 1 {
		return fmt.Errorf("the plan changes %d Talos VMs, but only one may be changed, replaced or deleted in a run; "+
			"nothing was applied: %s\n%s", len(nodes), describeChanges(nodes), oneAtATime)
	}
	balancers := disrupted(plan, []string{loadBalancerResource})
	if len(balancers) > 1 {
		return fmt.Errorf("the plan changes %d load balancer VMs, and with all of them down the API and every website "+
			"are cut off; nothing was applied: %s\nDo them one at a time: follow \"One VM at a time\" in "+
			"terraform/README.md", len(balancers), describeChanges(balancers))
	}
	if len(nodes) == 1 && len(balancers) > 0 {
		return fmt.Errorf("the plan changes a Talos VM and the load balancer it is reached through in one run; "+
			"nothing was applied: %s\n%s", describeChanges(slices.Concat(nodes, balancers)), oneAtATime)
	}
	return nil
}

// severalVMsGuard is a variable so that tests of the checks behind it, which
// hold for any number of nodes, can hand a run a plan it would refuse.
var severalVMsGuard = refuseSeveralVMs

// checkUpdatedVM holds an update of a Talos VM in place to what a config change
// that reboots is held to, as the provider may reboot the VM for it. The work it
// returns asks again, once the plan is confirmed.
func (app *App) checkUpdatedVM(ctx context.Context, tfDir string, plan *terraform.PlanOutput) (func(context.Context) error, error) {
	changes := disrupted(plan, talosNodeTargets)
	if len(changes) != 1 || disruption(changes[0].Change.Actions) != "update" {
		return nil, nil
	}
	rc := changes[0]
	id, ok := rc.Change.Before["vm_id"].(float64)
	if !ok || id == 0 {
		return nil, fmt.Errorf("plan updates %s but gives no VMID for it", rc.Address)
	}
	vmid, role := types.VMID(id), types.RoleWorker
	if inTargets(rc.Address, []string{controlPlaneResource}) {
		role = types.RoleControlPlane
	}

	if err := app.requireTFVarsCluster(); err != nil {
		return nil, err
	}
	deployed, err := app.loadDeployedState(ctx)
	if err != nil {
		return nil, err
	}
	if !deployed.BootstrapCompleted {
		return nil, nil
	}
	talosClient, err := app.runningClusterTalos(ctx)
	if err != nil {
		return nil, err
	}
	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(app.Cfg.ClusterName)
	run := &updateRun{app: app, deployed: deployed, nodes: app.removalAPI(talosClient), k8s: k8sClient}

	check := func(ctx context.Context) error {
		if err := run.canSpare(ctx, vmid, role, true); err != nil {
			return fmt.Errorf("the cluster cannot spare VMID %d now: %w. Terraform may reboot it for this update, "+
				"so nothing was applied. Bring that back first. If this update is the repair, apply it by hand: "+
				"`terraform -chdir=%s apply -var-file=%s -target='%s'`",
				vmid, err, tfDir, app.Cfg.TerraformTFVars, rc.Address)
		}
		return nil
	}
	return check, check(ctx)
}
