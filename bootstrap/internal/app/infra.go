package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/discovery"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"go.uber.org/zap"
)

// ResolveTerraformDir resolves the terraform directory using heuristic search.
// Priority: --terraform-dir flag > TERRAFORM_DIR env > auto-detect.
// The resolved path is persisted to cfg.TerraformDir so downstream consumers
// (e.g. ResolveTFVarsPath) can locate files inside it.
func (app *App) ResolveTerraformDir() (string, error) {
	if app.Cfg.TerraformDir != "" {
		if !filepath.IsAbs(app.Cfg.TerraformDir) {
			if abs, err := filepath.Abs(app.Cfg.TerraformDir); err == nil {
				app.Cfg.TerraformDir = abs
			}
		}
		return app.Cfg.TerraformDir, nil
	}
	if v := os.Getenv("TERRAFORM_DIR"); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			v = abs
		}
		app.Cfg.TerraformDir = v
		return v, nil
	}
	candidates := []string{".", "../terraform", "terraform", ".."}
	for _, dir := range candidates {
		if hasTerraformFiles(dir) {
			if abs, err := filepath.Abs(dir); err == nil {
				dir = abs
			}
			app.Cfg.TerraformDir = dir
			return dir, nil
		}
	}
	return "", fmt.Errorf("terraform directory not found; use --terraform-dir or TERRAFORM_DIR")
}

func hasTerraformFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".tf" {
			return true
		}
	}
	return false
}

// forceDestroyTimeout bounds the reading and planning of a forced destroy. It
// never covers the destroy itself: an expired context stops Terraform part way
// through.
var forceDestroyTimeout = 120 * time.Second

// applyRetryDelay is the first pause between attempts at an apply.
var applyRetryDelay = 5 * time.Second

const controlPlaneResource = "proxmox_virtual_environment_vm.controlplane"

// talosNodeTargets are the resources that make up the Talos cluster. The state
// also holds machines that outlive a cluster, so tearing one down names these.
var talosNodeTargets = []string{
	controlPlaneResource,
	"proxmox_virtual_environment_vm.worker",
}

// inTargets reports whether a resource address is one of the targets or an
// instance of one. No targets means every address.
func inTargets(address string, targets []string) bool {
	if len(targets) == 0 {
		return true
	}
	for _, target := range targets {
		if address == target || strings.HasPrefix(address, target+"[") {
			return true
		}
	}
	return false
}

func filterTargets(addresses, targets []string) []string {
	var matched []string
	for _, address := range addresses {
		if inTargets(address, targets) {
			matched = append(matched, address)
		}
	}
	return matched
}

func (app *App) RunInfraDeploy(ctx context.Context, tfDir string, skipPlan bool) error {
	app.touched = nil
	_, err := app.deployInfra(ctx, tfDir, skipPlan, app.checkDestroyedNodes)
	if err != nil {
		app.printRemovalRecovery("talops infra deploy")
	} else if len(app.touched) > 0 {
		_, _ = fmt.Fprintln(app.Session.Console, "\nThe replaced worker was removed from the cluster. "+
			"Configure its new VM with:\n  talops reconcile")
	}
	return err
}

// beforeApplyFunc vets a plan Terraform has accepted, before the operator is
// asked about it. It must change nothing in the cluster. The work it returns, if
// any, runs only once the plan is confirmed. An error from either stops the
// deploy before anything is applied.
type beforeApplyFunc func(context.Context, *terraform.PlanOutput) (func(context.Context) error, error)

// deployInfra plans and applies the infrastructure. It returns false with no
// error only when the operator declined the plan.
func (app *App) deployInfra(ctx context.Context, tfDir string, skipPlan bool, beforeApply beforeApplyFunc) (bool, error) {
	box := logging.NewBox(app.Session.Console, app.Cfg.NoColor)
	box.Header("INFRASTRUCTURE DEPLOY")
	box.Row("Directory", tfDir)
	box.Row("Mode", app.deployModeLabel())
	box.Footer()

	// Preflight: terraform in PATH
	if _, err := terraform.LookPath(); err != nil {
		return false, fmt.Errorf("terraform not found in PATH: %w", err)
	}

	// Preflight: terraform.tfvars exists (already resolved to absolute by ResolveAllPaths)
	tfvarsPath := app.Cfg.TerraformTFVars
	if _, err := os.Stat(tfvarsPath); err != nil {
		return false, fmt.Errorf("tfvars file not found: %s", tfvarsPath)
	}

	runner := terraform.NewRunner(tfDir, app.Logger)
	if app.Session != nil {
		runner.SetOutput(app.Session.Console)
	}

	// Init
	app.Logger.Info("initializing terraform")
	terraformDir := filepath.Join(tfDir, ".terraform")
	if _, err := os.Stat(terraformDir); os.IsNotExist(err) {
		if err := runner.Init(ctx); err != nil {
			return false, err
		}
	} else {
		app.Logger.Debug("terraform already initialized")
	}

	// Backup (state after init so `state pull` can reach a remote backend)
	if !app.Cfg.SkipBackup {
		app.backupState(ctx, tfDir, runner, "tfstate")
		app.backupFile(tfDir, "terraform.tfvars", "tfvars")
	}

	// Fmt + Validate
	app.Logger.Info("formatting and validating")
	if err := runner.Fmt(ctx); err != nil {
		app.Logger.Warn("terraform fmt failed", zap.Error(err))
	}
	if err := runner.Validate(ctx); err != nil {
		return false, fmt.Errorf("validation failed: %w", err)
	}

	// ISO check (non-fatal)
	app.checkProxmoxISO(ctx, tfDir)

	// Plan
	app.Logger.Info("creating plan")
	planFile := filepath.Join(tfDir, fmt.Sprintf("tfplan-%d", time.Now().Unix()))
	defer func() { _ = os.Remove(planFile) }()

	varFileArg := fmt.Sprintf("-var-file=%s", tfvarsPath)
	hasChanges, err := runner.Plan(ctx, planFile, varFileArg)
	if err != nil {
		return false, err
	}

	if !hasChanges {
		app.Logger.Info("no changes needed - infrastructure is up to date")
		// A plan without changes deletes no VM, which the hook needs to hear.
		if beforeApply != nil {
			if _, err := beforeApply(ctx, &terraform.PlanOutput{}); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	// Show plan summary. What may be applied is decided from the plan, so one
	// that cannot be read is not applied.
	planOutput, err := runner.ShowJSON(ctx, planFile)
	if err != nil {
		return false, fmt.Errorf("read plan: %w", err)
	}
	if !skipPlan {
		app.displayInfraPlanSummary(app.Session.Console, planOutput)
	}
	if err := refuseOtherMachines(planOutput, "nothing was applied. See why with `talops infra plan`; "+
		`to do it on purpose, follow "Machines Terraform may not destroy" in terraform/README.md`); err != nil {
		return false, err
	}
	if err := severalVMsGuard(planOutput); err != nil {
		return false, err
	}

	var onConfirm func(context.Context) error
	if beforeApply != nil {
		if onConfirm, err = beforeApply(ctx, planOutput); err != nil {
			return false, err
		}
	}
	checkUpdated, err := app.checkUpdatedVM(ctx, tfDir, planOutput)
	if err != nil {
		return false, err
	}

	// Dry run exit
	if app.Cfg.DryRun {
		app.Logger.Info("dry run complete", zap.String("plan_file", planFile))
		return true, nil
	}

	// Confirm
	if !app.Cfg.AutoApprove {
		if !app.PromptConfirm("Proceed with deployment? [y/N]: ") {
			return false, nil
		}
	} else {
		app.Logger.Info("auto-approving deployment")
	}

	if onConfirm != nil {
		if err := onConfirm(ctx); err != nil {
			return false, err
		}
	}
	if checkUpdated != nil {
		if err := checkUpdated(ctx); err != nil {
			return false, err
		}
	}

	// Apply with retry
	app.Logger.Info("applying changes")
	if err := runner.ApplyWithRetry(ctx, planFile, 3, applyRetryDelay); err != nil {
		return false, err
	}

	// Save deploy state
	app.saveInfraState(ctx, tfDir, runner)

	// Show deployment summary
	stateOutput, err := runner.ShowStateJSON(ctx)
	if err != nil {
		app.Logger.Warn("could not read state for summary", zap.Error(err))
	} else {
		app.displayDeploySummary(app.Session.Console, stateOutput)
	}

	app.Logger.Info("deployment complete")
	return true, nil
}

// RunInfraDestroy destroys everything Terraform manages. Its Talos VMs must
// match the bootstrap record as for `down`, and no flag overrides that.
func (app *App) RunInfraDestroy(ctx context.Context, tfDir string, force, graceful bool) error {
	if err := app.requireTFVarsCluster(); err != nil {
		return fmt.Errorf("infra destroy: %w", err)
	}
	deployed, err := app.loadDeployedState(ctx)
	if err != nil {
		return fmt.Errorf("infra destroy: %w", err)
	}
	opts := recordedDestroy(deployed)
	opts.force, opts.graceful = force, graceful
	opts.again = "talops infra destroy"
	destroyed, err := app.destroyInfra(ctx, tfDir, opts)
	if destroyed && opts.clusterRecorded {
		_, _ = fmt.Fprintln(app.Session.Console, "\nThe bootstrap record still describes the destroyed cluster. "+
			"Clear it before the next `talops up`:\n  talops down --clear-record")
	}
	return err
}

// recordedDestroy holds a destroy to what the bootstrap record lists.
func recordedDestroy(deployed *types.ClusterState) destroyOptions {
	var recorded []types.VMID
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		recorded = append(recorded, node.VMID)
	}
	return destroyOptions{
		recorded: recorded,
		record:   deployed,
		clusterRecorded: deployed.BootstrapCompleted ||
			len(deployed.ControlPlanes) > 0 || len(deployed.Workers) > 0,
	}
}

type destroyOptions struct {
	force    bool
	graceful bool
	// targets limits the destroy to these resource addresses, every instance
	// included. Empty destroys everything in the state.
	targets []string
	// clusterRecorded says the bootstrap record still describes a cluster. A state
	// with nothing to destroy then contradicts it and is an error.
	clusterRecorded bool
	// recorded lists the VMIDs in the bootstrap record. A state or plan with a
	// Talos VM not among them is refused, unless allowUnrecorded.
	recorded        []types.VMID
	record          *types.ClusterState
	allowUnrecorded bool
	// loss tells the operator what goes with the resources, beyond their names.
	loss string
	// beforeDestroy runs once the plan is accepted and confirmed, before any VM
	// is stopped. An error stops the destroy.
	beforeDestroy func(context.Context) error
	// drainedNodes is filled by beforeDestroy with the Kubernetes nodes it
	// drained, for the recovery steps.
	drainedNodes map[types.VMID]string
	// again is the command that runs this destroy once more; drains says that
	// it takes --skip-drain.
	again  string
	drains bool
}

// planEffects lists the resources a plan deletes, and any it changes that lie
// outside targets.
func planEffects(plan *terraform.PlanOutput, targets []string) (deletions, outside []string) {
	for _, rc := range plan.ResourceChanges {
		changes := false
		for _, action := range rc.Change.Actions {
			switch action {
			case "no-op", "read":
			case "delete":
				deletions = append(deletions, rc.Address)
				changes = true
			default:
				changes = true
			}
		}
		if changes && !inTargets(rc.Address, targets) {
			outside = append(outside, rc.Address)
		}
	}
	return deletions, outside
}

// deletedTalosVMs returns the VMs a plan deletes, a replacement included, by
// the role their resource address gives them. A VM whose VMID cannot be read
// could not be checked against anything, so it is an error.
func deletedTalosVMs(plan *terraform.PlanOutput) (map[types.VMID]types.Role, error) {
	deleted := make(map[types.VMID]types.Role)
	for _, rc := range plan.ResourceChanges {
		if !inTargets(rc.Address, talosNodeTargets) || !slices.Contains(rc.Change.Actions, "delete") {
			continue
		}
		vmID, ok := rc.Change.Before["vm_id"].(float64)
		if !ok || vmID == 0 {
			return nil, fmt.Errorf("plan deletes %s but gives no VMID for it", rc.Address)
		}
		role := types.RoleWorker
		if inTargets(rc.Address, []string{controlPlaneResource}) {
			role = types.RoleControlPlane
		}
		deleted[types.VMID(vmID)] = role
	}
	return deleted, nil
}

// checkRecordedVMs refuses to destroy VMs the bootstrap record does not
// account for: the record is how a wrong or foreign state is told apart from
// the cluster being torn down. Recorded VMs the state no longer lists only warn,
// since that is what a destroy that stopped part way leaves.
func (app *App) checkRecordedVMs(ctx context.Context, runner *terraform.Runner, talosVMs int, opts destroyOptions) ([]stateVM, error) {
	stateOutput, err := runner.ShowStateJSON(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the VMs in state: %w", err)
	}
	var vms []stateVM
	var inState, pending, unrecorded []types.VMID
	for _, target := range talosNodeTargets {
		role := types.RoleWorker
		if target == controlPlaneResource {
			role = types.RoleControlPlane
		}
		for _, vm := range vmsToStop(stateOutput, []string{target}) {
			vms = append(vms, vm)
			vmid := types.VMID(vm.id)
			switch {
			case removedAwaitingDelete(opts.record, vmid, role):
				pending = append(pending, vmid)
				continue
			case !slices.Contains(opts.recorded, vmid):
				unrecorded = append(unrecorded, vmid)
			}
			inState = append(inState, vmid)
		}
	}
	app.printPendingDeletions(pending)
	recorded := slices.Sorted(slices.Values(opts.recorded))
	all := slices.Sorted(slices.Values(slices.Concat(inState, pending)))

	// A VM without a readable VMID could not be matched with the record.
	if len(unrecorded) == 0 && len(all) == talosVMs {
		var gone []types.VMID
		for _, vmid := range recorded {
			if !slices.Contains(all, vmid) {
				gone = append(gone, vmid)
			}
		}
		if len(gone) > 0 {
			_, _ = fmt.Fprintf(app.Session.Console, "\nWARNING: the bootstrap record lists VMID(s) %v, which Terraform state no longer holds. "+
				"They are not destroyed by this run: if any still exists in Proxmox, remove it by hand.\n", gone)
		}
		return vms, nil
	}

	mismatch := fmt.Sprintf("terraform state holds %d Talos VM(s) with VMIDs %v, but the bootstrap record of cluster %q lists %v",
		talosVMs, all, app.Cfg.ClusterName, recorded)
	if !opts.allowUnrecorded {
		return nil, fmt.Errorf("%s: check that this is the right cluster and state. "+
			"To destroy them anyway, such as the leftovers of a failed bootstrap, run `talops down --destroy-unrecorded-vms`", mismatch)
	}
	app.Logger.Warn("destroying VMs the bootstrap record does not account for; unrecorded nodes are not drained",
		zap.String("mismatch", mismatch))
	return vms, nil
}

// checkPlannedVMs holds the destroy plan to the record too: the state may have
// changed since it was read, and the plan is what gets applied.
func (app *App) checkPlannedVMs(plan *terraform.PlanOutput, opts destroyOptions) error {
	deleted, err := deletedTalosVMs(plan)
	if err != nil {
		return err
	}
	var unrecorded []types.VMID
	for vmid, role := range deleted {
		if !slices.Contains(opts.recorded, vmid) && !removedAwaitingDelete(opts.record, vmid, role) {
			unrecorded = append(unrecorded, vmid)
		}
	}
	if len(unrecorded) == 0 || opts.allowUnrecorded {
		return refuseOtherMachines(plan, "nothing was destroyed. `talops down` destroys the cluster and keeps them")
	}
	slices.Sort(unrecorded)
	return fmt.Errorf("destroy plan deletes Talos VM(s) %v that the bootstrap record of cluster %q does not list; "+
		"nothing was destroyed", unrecorded, app.Cfg.ClusterName)
}

// refuseOtherMachines refuses a plan that deletes or replaces a machine which is
// no Talos node. Those hold data that exists nowhere else, and Terraform's own
// guard goes with the line or block that declares it. No flag overrides this.
func refuseOtherMachines(plan *terraform.PlanOutput, outcome string) error {
	var others []string
	for _, rc := range plan.ResourceChanges {
		machine := strings.Contains(rc.Address, "proxmox_virtual_environment_vm.") ||
			strings.Contains(rc.Address, "proxmox_virtual_environment_container.")
		if machine && !inTargets(rc.Address, talosNodeTargets) && slices.Contains(rc.Change.Actions, "delete") {
			others = append(others, rc.Address)
		}
	}
	if len(others) == 0 {
		return nil
	}
	return fmt.Errorf("the plan deletes machine(s) that are no Talos nodes: %s; %s", strings.Join(others, ", "), outcome)
}

// unreadableState adds what to do when Terraform cannot say what exists.
func unreadableState(err error, tfDir string, opts destroyOptions) error {
	advice := fmt.Sprintf("nothing was changed; get `terraform -chdir=%s state list` working, then run the command again", tfDir)
	if opts.clusterRecorded {
		advice += fmt.Sprintf(". If VMIDs %v are confirmed gone, run `talops down --clear-record` once it works",
			slices.Sorted(slices.Values(opts.recorded)))
	}
	return fmt.Errorf("%w\n%s", err, advice)
}

// printPreDestroyChecklist reminds the operator what a configured cluster needs
// before its machines go. Callers that drain the nodes themselves set drains.
func (app *App) printPreDestroyChecklist(drains bool) {
	steps := []string{"talosctl -n <control-plane-ip> etcd snapshot etcd.db"}
	if !drains {
		steps = append(steps,
			"kubectl drain <node> --ignore-daemonsets --delete-emptydir-data",
			"kubectl delete node <node>")
	}

	app.Logger.Warn("a cluster is configured here", zap.String("cluster", app.Cfg.ClusterName))
	_, _ = fmt.Fprintln(app.Session.Console, "\nPre-destruction checklist:")
	for i, step := range steps {
		_, _ = fmt.Fprintf(app.Session.Console, "  %d. %s\n", i+1, step)
	}
}

// destroyInfra plans and carries out a destroy. It returns true when nothing it
// was asked to destroy is left, and false when it stopped without destroying.
func (app *App) destroyInfra(ctx context.Context, tfDir string, opts destroyOptions) (destroyed bool, err error) {
	force := opts.force
	box := logging.NewBox(app.Session.Console, app.Cfg.NoColor)
	if force {
		box.Header("INFRASTRUCTURE DESTROY [FORCE]")
		box.Badge("WARNING", "Force mode: no confirmation, no graceful stop, no refresh")
	} else {
		box.Header("INFRASTRUCTURE DESTROY")
	}
	box.Row("Directory", tfDir)
	box.Footer()

	callerCtx := ctx
	if force {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(callerCtx, forceDestroyTimeout)
		defer cancel()
		app.Logger.Warn("force mode: planning times out", zap.Duration("after", forceDestroyTimeout))
	}

	runner := terraform.NewRunner(tfDir, app.Logger)
	if app.Session != nil {
		runner.SetOutput(app.Session.Console)
	}

	// Init
	app.Logger.Info("initializing terraform")
	if err := runner.Init(ctx); err != nil {
		return false, unreadableState(err, tfDir, opts)
	}

	// Check state via the backend (a local terraform.tfstate only exists with
	// the legacy local backend; state list works for local and remote alike)
	resources, err := runner.StateList(ctx)
	if err != nil {
		return false, unreadableState(fmt.Errorf("state list: %w", err), tfDir, opts)
	}

	resources = filterTargets(resources, opts.targets)
	talosVMs := len(filterTargets(resources, talosNodeTargets))
	if talosVMs == 0 && opts.clusterRecorded {
		return false, fmt.Errorf("terraform state lists no Talos nodes, but the bootstrap record still describes a cluster: "+
			"check that this is the right state; the record is unchanged. "+
			"If the machines really are gone (`pvesh get /cluster/resources --type vm` on a Proxmox host lists none of VMIDs %v), "+
			"run `talops down --clear-record`", slices.Sorted(slices.Values(opts.recorded)))
	}
	if len(resources) == 0 {
		app.Logger.Info("no resources to destroy in state")
		return !app.Cfg.DryRun, nil
	}
	app.Logger.Info("resources in state", zap.Int("count", len(resources)))

	vms, err := app.checkRecordedVMs(ctx, runner, talosVMs, opts)
	if err != nil {
		return false, err
	}

	// Backup
	if !app.Cfg.SkipBackup {
		app.backupState(ctx, tfDir, runner, "pre-destroy")
	}

	// Create destroy plan
	app.Logger.Info("creating destruction plan")
	planFile := filepath.Join(tfDir, "tfdestroy-plan")
	defer func() { _ = os.Remove(planFile) }()

	var tfOpts []string
	for _, target := range opts.targets {
		tfOpts = append(tfOpts, "-target="+target)
	}
	if force {
		tfOpts = append(tfOpts, "-refresh=false")
	}

	if err := runner.DestroyPlan(ctx, planFile, tfOpts...); err != nil {
		return false, err
	}

	// Show what goes. The plan decides that, not the state list: a targeted
	// destroy also takes whatever depends on a target.
	planOutput, err := runner.ShowJSON(ctx, planFile)
	if err != nil {
		return false, fmt.Errorf("read destroy plan: %w", err)
	}
	toDestroy, outside := planEffects(planOutput, opts.targets)
	if len(outside) > 0 {
		return false, fmt.Errorf("destroy plan reaches beyond its targets: %s", strings.Join(outside, ", "))
	}
	if len(toDestroy) == 0 {
		return false, fmt.Errorf("destroy plan deletes nothing, though the state lists %d resource(s)", len(resources))
	}
	if err := app.checkPlannedVMs(planOutput, opts); err != nil {
		return false, err
	}

	app.Logger.Warn("will destroy resources", zap.Int("count", len(toDestroy)))
	for _, address := range toDestroy {
		_, _ = fmt.Fprintf(app.Session.Console, "  - %s\n", address)
	}
	if opts.loss != "" {
		_, _ = fmt.Fprintf(app.Session.Console, "\n%s\n", opts.loss)
	}
	if !force && fileExists(filepath.Join(app.Cfg.SecretsDir, "talosconfig")) {
		app.printPreDestroyChecklist(opts.beforeDestroy != nil)
	}

	if app.Cfg.DryRun {
		app.Logger.Info("dry run complete, nothing destroyed")
		return false, nil
	}

	// Confirmation
	if !app.Cfg.AutoApprove && !force {
		_, _ = fmt.Fprintln(app.Session.Console, "\nFINAL WARNING - THIS CANNOT BE UNDONE")
		_, _ = fmt.Fprint(app.Session.Console, "Type \"DESTROY\" (all caps) to confirm: ")
		var confirmation string
		_, _ = fmt.Scanln(&confirmation)
		_, _ = fmt.Fprintln(app.Session.ConsoleFile, confirmation)
		if confirmation != "DESTROY" {
			app.Logger.Info("cancelled by user")
			return false, nil
		}
	} else if force {
		app.Logger.Warn("force mode: skipping confirmation")
	} else {
		app.Logger.Info("auto-approving destruction")
	}

	// From here on only the caller cancels.
	ctx = callerCtx

	// Nodes are drained and VMs stopped from here, so a failure needs more than
	// its error.
	progress := destroyProgress{vms: vms, drained: opts.drainedNodes}
	defer func() {
		// An identity refusal comes before the first drain, so there is nothing to undo.
		if err != nil && !errors.Is(err, errIdentity) {
			app.printDestroyRecovery(progress, opts)
		}
	}()

	if opts.beforeDestroy != nil {
		if err := opts.beforeDestroy(ctx); err != nil {
			return false, err
		}
	}

	// Graceful VM shutdown
	if opts.graceful && !force {
		// Only the VMs that were held to the record, whatever the state says now.
		progress.poweredOff = app.shutdownVMs(ctx, vms)
	}

	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("cancelled before the destroy: terraform destroyed nothing, "+
			"but nodes already drained or VMs already powered off stay that way: %w", err)
	}

	// Apply destroy
	app.Logger.Info("destroying resources")
	applyArgs := []string{"-auto-approve"}
	if force {
		applyArgs = append(applyArgs, "-refresh=false")
	}
	// Only the listed plan is applied. `terraform destroy` would plan afresh and
	// approve itself, past every check made on it.
	if !fileExists(planFile) {
		return false, fmt.Errorf("the confirmed destroy plan is gone, nothing destroyed")
	}
	progress.applying = true
	if err := runner.Apply(ctx, planFile, applyArgs...); err != nil {
		return false, err
	}

	remaining, err := runner.StateList(ctx)
	if err != nil {
		return false, fmt.Errorf("destroy ran, but what is left in state could not be read, so the bootstrap record is unchanged; "+
			"run `talops down` again, or `talops down --clear-record` once no Talos VM is left: %w", err)
	}

	// Remove state if empty
	if len(remaining) == 0 {
		_ = os.Remove(filepath.Join(tfDir, "terraform.tfstate"))
		stateDir := filepath.Join(tfDir, ".tf-deploy-state")
		_ = os.Remove(filepath.Join(stateDir, "deploy-state.json"))
		app.Logger.Info("all resources destroyed")
	}
	if left := filterTargets(remaining, opts.targets); len(left) > 0 {
		return false, fmt.Errorf("%d resource(s) still in state after the destroy", len(left))
	}

	app.Logger.Info("destruction complete")
	return true, nil
}

func (app *App) RunInfraPlan(ctx context.Context, tfDir string) error {
	box := logging.NewBox(app.Session.Console, app.Cfg.NoColor)
	box.Header("INFRASTRUCTURE PLAN")
	box.Row("Directory", tfDir)
	box.Footer()

	if _, err := terraform.LookPath(); err != nil {
		return fmt.Errorf("terraform not found in PATH: %w", err)
	}

	runner := terraform.NewRunner(tfDir, app.Logger)
	if app.Session != nil {
		runner.SetOutput(app.Session.Console)
	}

	// Init
	terraformDir := filepath.Join(tfDir, ".terraform")
	if _, err := os.Stat(terraformDir); os.IsNotExist(err) {
		app.Logger.Info("initializing terraform")
		if err := runner.Init(ctx); err != nil {
			return err
		}
	}

	// Validate
	if err := runner.Fmt(ctx); err != nil {
		app.Logger.Warn("terraform fmt failed", zap.Error(err))
	}
	if err := runner.Validate(ctx); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}

	// Plan - use configured tfvars path (already resolved to absolute by ResolveAllPaths)
	tfvarsPath := app.Cfg.TerraformTFVars
	planFile := filepath.Join(tfDir, "tfplan-view")
	varFileArg := fmt.Sprintf("-var-file=%s", tfvarsPath)
	hasChanges, err := runner.Plan(ctx, planFile, varFileArg)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(planFile) }()

	if !hasChanges {
		app.Logger.Info("no changes needed - infrastructure is up to date")
		return nil
	}

	planOutput, err := runner.ShowJSON(ctx, planFile)
	if err != nil {
		return fmt.Errorf("parse plan: %w", err)
	}

	app.displayInfraPlanSummary(app.Session.Console, planOutput)
	return nil
}

func (app *App) RunInfraStatus(tfDir string) error {
	box := logging.NewBox(app.Session.Console, app.Cfg.NoColor)
	box.Header("INFRASTRUCTURE STATUS")

	// Read deploy state (no terraform binary needed)
	stateDir := filepath.Join(tfDir, ".tf-deploy-state")
	deployStatePath := filepath.Join(stateDir, "deploy-state.json")
	if data, err := os.ReadFile(deployStatePath); err == nil {
		var deployState types.InfraDeployState
		if err := json.Unmarshal(data, &deployState); err == nil {
			box.Section("Last Deployment")
			box.Row("Timestamp", deployState.Timestamp)
			box.Row("Terraform Version", deployState.TerraformVersion)
			box.Row("Auto Approved", fmt.Sprintf("%v", deployState.AutoApproved))
			box.Row("Last Deployment", deployState.LastDeployment)
		}
	} else {
		box.Badge("NONE", "No deployment state found")
	}

	// Read terraform.tfstate directly with encoding/json
	tfstatePath := filepath.Join(tfDir, "terraform.tfstate")
	if data, err := os.ReadFile(tfstatePath); err == nil {
		var tfstate struct {
			Resources []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"resources"`
		}
		if err := json.Unmarshal(data, &tfstate); err == nil {
			count := len(tfstate.Resources)
			box.Section("Terraform State")
			box.Row("Managed Resources", fmt.Sprintf("%d", count))

			if count > 0 {
				shown := 0
				for _, r := range tfstate.Resources {
					if shown >= 10 {
						box.Item("...", fmt.Sprintf("and %d more", count-10))
						break
					}
					box.Item("-", fmt.Sprintf("%s.%s", r.Type, r.Name))
					shown++
				}
			}
		}
	} else {
		box.Section("Terraform State")
		box.Badge("NONE", "No terraform.tfstate found")
	}

	box.Footer()
	return nil
}

func (app *App) RunInfraCleanup(tfDir string, all bool) error {
	app.Logger.Info("cleaning up generated files", zap.String("dir", tfDir))

	patterns := []string{
		filepath.Join(tfDir, "tfplan*"),
		filepath.Join(tfDir, ".terraform.lock.hcl"),
		filepath.Join(tfDir, "crash.log"),
	}

	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			if err := os.Remove(match); err == nil {
				app.Logger.Info("removed", zap.String("file", match))
			}
		}
	}

	if all {
		dirs := []string{
			filepath.Join(tfDir, ".terraform"),
			filepath.Join(tfDir, "backups"),
			filepath.Join(tfDir, ".tf-deploy-state"),
		}
		for _, dir := range dirs {
			if err := os.RemoveAll(dir); err == nil {
				app.Logger.Info("removed", zap.String("dir", dir))
			}
		}
	}

	app.Logger.Info("cleanup complete")
	return nil
}

// stateVM is a Proxmox VM as recorded in the Terraform state.
type stateVM struct {
	id   int
	node string
	name string
}

// vmsToStop lists the VMs in state that a destroy of targets is about to remove.
// The shared state holds VMs a targeted destroy keeps, and stopping one of those
// is an outage the plan never mentioned.
func vmsToStop(stateOutput *terraform.StateOutput, targets []string) []stateVM {
	if stateOutput.Values == nil || stateOutput.Values.RootModule == nil {
		return nil
	}

	var vms []stateVM
	for _, r := range stateOutput.Values.RootModule.Resources {
		if r.Type != "proxmox_virtual_environment_vm" || !inTargets(r.Address, targets) {
			continue
		}

		vmID, ok := r.Values["vm_id"].(float64)
		if !ok || vmID == 0 {
			continue
		}

		nodeName, _ := r.Values["node_name"].(string)
		if nodeName == "" {
			nodeName = "pve1"
		}
		name, _ := r.Values["name"].(string)
		vms = append(vms, stateVM{id: int(vmID), node: nodeName, name: name})
	}
	return vms
}

// shutdownVMs reports whether it told any VM to stop.
func (app *App) shutdownVMs(ctx context.Context, vms []stateVM) (stopped bool) {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)
	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		app.Logger.Warn("graceful shutdown: could not resolve tfvars path", zap.Error(err))
		return stopped
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		app.Logger.Warn("graceful shutdown: could not load terraform extras", zap.Error(err))
		return stopped
	}

	if cfg.ProxmoxSSHHost == "" || len(cfg.ProxmoxNodeIPs) == 0 {
		app.Logger.Warn("cannot perform graceful shutdown: Proxmox host not configured")
		return stopped
	}

	if len(vms) == 0 {
		app.Logger.Debug("no VM resources found in state, skipping graceful shutdown")
		return stopped
	}

	app.Logger.Info("stopping VMs gracefully", zap.Int("count", len(vms)))

	// Always use insecure SSH for `qm stop` - matching bash behavior
	scanner := discovery.NewScanner(cfg.ProxmoxSSHUser, cfg.ProxmoxNodeIPs, true)
	defer scanner.Close()

	if cfg.ProxmoxSSHKeyPath != "" {
		if err := scanner.SetPrivateKey(cfg.ProxmoxSSHKeyPath); err != nil {
			app.Logger.Warn("failed to set SSH key for VM shutdown", zap.Error(err))
			return stopped
		}
	}

	for i, vm := range vms {
		if ctx.Err() != nil {
			app.Logger.Warn("cancelled, leaving the remaining VMs running", zap.Int("not_stopped", len(vms)-i))
			return stopped
		}
		nodeIP, ok := cfg.ProxmoxNodeIPs[vm.node]
		if !ok {
			nodeIP = net.ParseIP(cfg.ProxmoxSSHHost)
		}
		if nodeIP == nil {
			continue
		}

		app.Logger.Info("stopping VM", zap.Int("vmid", vm.id), zap.String("node", vm.node))
		stopped = true
		if err := scanner.StopVM(ctx, vm.id, nodeIP); err != nil {
			app.Logger.Warn("failed to stop VM", zap.Int("vmid", vm.id), zap.Error(err))
		}
	}

	app.Logger.Info("waiting for VMs to stop")
	select {
	case <-ctx.Done():
		return stopped
	case <-time.After(10 * time.Second):
	}
	return stopped
}

func (app *App) deployModeLabel() string {
	if app.Cfg.DryRun {
		return "DRY RUN"
	}
	return "DEPLOY"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// backupState backs up terraform state before mutating operations. With the
// legacy local backend it copies terraform.tfstate; with a remote backend no
// local state file exists, so it pulls the state through terraform instead.
func (app *App) backupState(ctx context.Context, tfDir string, runner *terraform.Runner, prefix string) {
	if fileExists(filepath.Join(tfDir, "terraform.tfstate")) {
		app.Logger.Info("backing up local state file")
		app.backupFile(tfDir, "terraform.tfstate", prefix)
		return
	}

	app.Logger.Info("no local state file, backing up via terraform state pull")
	data, err := runner.StatePull(ctx)
	if err != nil {
		app.Logger.Warn("state backup failed: could not pull state from backend", zap.Error(err))
		return
	}
	if len(bytes.TrimSpace(data)) == 0 {
		app.Logger.Info("backend holds no state, nothing to back up")
		return
	}

	backupDir := filepath.Join(tfDir, "backups")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		app.Logger.Warn("could not create backup dir", zap.Error(err))
		return
	}

	backupPath := filepath.Join(backupDir, fmt.Sprintf("%s-%s.terraform.tfstate",
		prefix, time.Now().Format("20060102_150405")))
	if err := os.WriteFile(backupPath, data, 0644); err != nil {
		app.Logger.Warn("could not write state backup", zap.String("file", backupPath), zap.Error(err))
		return
	}

	app.Logger.Info("backed up pulled state", zap.String("file", backupPath))
}

func (app *App) backupFile(tfDir, filename, prefix string) {
	src := filepath.Join(tfDir, filename)
	if _, err := os.Stat(src); err != nil {
		return
	}

	backupDir := filepath.Join(tfDir, "backups")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		app.Logger.Warn("could not create backup dir", zap.Error(err))
		return
	}

	backupPath := filepath.Join(backupDir, fmt.Sprintf("%s-%s.%s",
		prefix, time.Now().Format("20060102_150405"), filename))

	data, err := os.ReadFile(src)
	if err != nil {
		app.Logger.Warn("could not read file for backup", zap.String("file", src), zap.Error(err))
		return
	}

	if err := os.WriteFile(backupPath, data, 0644); err != nil {
		app.Logger.Warn("could not write backup", zap.String("file", backupPath), zap.Error(err))
		return
	}

	app.Logger.Debug("backed up", zap.String("file", backupPath))
}

func (app *App) saveInfraState(ctx context.Context, tfDir string, runner *terraform.Runner) {
	stateDir := filepath.Join(tfDir, ".tf-deploy-state")
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		app.Logger.Warn("could not create state dir", zap.Error(err))
		return
	}

	tfVersion, _ := runner.Version(ctx)

	deployState := types.InfraDeployState{
		Timestamp:        time.Now().Format(time.RFC3339),
		TerraformVersion: tfVersion,
		AutoApproved:     app.Cfg.AutoApprove,
		LastDeployment:   time.Now().Format("2006-01-02 15:04:05"),
	}

	data, err := json.MarshalIndent(deployState, "", "  ")
	if err != nil {
		app.Logger.Warn("could not marshal deploy state", zap.Error(err))
		return
	}

	statePath := filepath.Join(stateDir, "deploy-state.json")
	if err := os.WriteFile(statePath, data, 0644); err != nil {
		app.Logger.Warn("could not save deploy state", zap.Error(err))
	}
}

func (app *App) displayInfraPlanSummary(w io.Writer, plan *terraform.PlanOutput) {
	summary := terraform.SummarizePlan(plan)

	box := logging.NewBox(w, app.Cfg.NoColor)
	box.Header("PLAN SUMMARY")

	if summary.Create > 0 {
		box.Item("+", fmt.Sprintf("Create: %d", summary.Create))
	}
	if summary.Update > 0 {
		box.Item("~", fmt.Sprintf("Update: %d", summary.Update))
	}
	if summary.Delete > 0 {
		box.Item("-", fmt.Sprintf("Delete: %d", summary.Delete))
	}
	if summary.Replace > 0 {
		box.Item("!", fmt.Sprintf("Replace: %d", summary.Replace))
	}

	if len(summary.Changes) > 0 {
		box.Section("Details")
		for _, rc := range summary.Changes {
			action := strings.ToUpper(strings.Join(rc.Change.Actions, "/"))
			box.Item(action, rc.Address)
		}
	}

	box.Footer()
}

func (app *App) displayDeploySummary(w io.Writer, stateOutput *terraform.StateOutput) {
	box := logging.NewBox(w, app.Cfg.NoColor)
	box.Header("DEPLOYMENT SUMMARY")

	if stateOutput.Values == nil || stateOutput.Values.RootModule == nil {
		box.Badge("OK", "Deployment complete")
		box.Footer()
		return
	}

	for _, r := range stateOutput.Values.RootModule.Resources {
		if r.Type == "proxmox_virtual_environment_vm" {
			name, _ := r.Values["name"].(string)
			vmID, _ := r.Values["vm_id"].(float64)
			detail := fmt.Sprintf("%s (VMID: %.0f)", name, vmID)
			box.Item("•", detail)
		}
	}

	box.Section("Next Steps")
	box.Item("1", "Verify VMs: terraform show")
	box.Item("2", "Bootstrap cluster: talops bootstrap")
	box.Item("3", "Check status: talops infra status")
	box.Footer()
}

func (app *App) checkProxmoxISO(ctx context.Context, tfDir string) {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)
	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		app.Logger.Debug("ISO check: could not resolve tfvars path", zap.Error(err))
		return
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		return
	}

	if cfg.ProxmoxTokenID == "" || cfg.ProxmoxTokenSecret == "" || cfg.ProxmoxSSHHost == "" {
		return
	}

	// Read ISO name from tfvars (already resolved to absolute by ResolveAllPaths)
	tfvarsData, err := os.ReadFile(cfg.TerraformTFVars)
	if err != nil {
		return
	}
	content := string(tfvarsData)

	isoName := ExtractTFVarString(content, "talos_iso")
	if isoName == "" {
		return
	}

	app.Logger.Debug("checking Proxmox ISO", zap.String("iso", isoName))

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	nodeName := "pve1"
	for name := range cfg.ProxmoxNodeIPs {
		nodeName = name
		break
	}
	apiURL := fmt.Sprintf("https://%s:8006/api2/json/nodes/%s/storage/local/content", cfg.ProxmoxSSHHost, nodeName)
	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", fmt.Sprintf("PVEAPIToken=%s=%s", cfg.ProxmoxTokenID, cfg.ProxmoxTokenSecret))

	resp, err := client.Do(req)
	if err != nil {
		app.Logger.Debug("ISO check failed (Proxmox unreachable)", zap.Error(err))
		return
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}

	if strings.Contains(string(body), isoName) {
		app.Logger.Info("ISO found on Proxmox", zap.String("iso", isoName))
	} else {
		app.Logger.Warn("ISO not found on Proxmox (will continue anyway)", zap.String("iso", isoName))
	}
}

// ExtractTFVarString extracts a simple string value from tfvars content.
// Uses exact key matching (before "=") to avoid prefix collisions.
func ExtractTFVarString(content, key string) string {
	for _, line := range strings.Split(content, "\n") {
		stripped := strings.TrimSpace(line)
		eqIdx := strings.Index(stripped, "=")
		if eqIdx > 0 && strings.TrimSpace(stripped[:eqIdx]) == key {
			val := strings.TrimSpace(stripped[eqIdx+1:])
			val = strings.Trim(val, "\"")
			return val
		}
	}
	return ""
}
