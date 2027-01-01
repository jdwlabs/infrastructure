package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	etcdres "github.com/siderolabs/talos/pkg/machinery/resources/etcd"
	"go.uber.org/zap"
)

func (app *App) RunUp(ctx context.Context, skipInfra bool) error {
	if err := app.requireTFVarsCluster(); err != nil {
		return fmt.Errorf("up: %w", err)
	}
	if !skipInfra {
		tfDir, err := app.ResolveTerraformDir()
		if err != nil {
			return err
		}
		app.touched, app.keptVMs = nil, nil
		proceed, err := app.deployInfra(ctx, tfDir, false, app.planDepartingNodes)
		if err != nil {
			app.printRemovalRecovery("talops up")
			return fmt.Errorf("up: infrastructure deploy failed: %w", err)
		}
		if !proceed {
			// Going on would reset nodes whose VMs the operator just chose to keep.
			app.Logger.Info("up: infrastructure plan declined, stopping")
			return nil
		}
	}

	// Full reconcile handles additions, bootstrap, config updates.
	// Removals are no-ops for nodes removeDepartingNodes already cleaned from state.
	if err := app.RunReconcile(ctx); err != nil {
		app.Logger.Error("up: bootstrap failed; infrastructure is up",
			zap.String("hint", "run 'talops reconcile' to retry"))
		return fmt.Errorf("up: cluster bootstrap failed: %w", err)
	}
	return nil
}

// planDepartingNodes checks that the nodes which left the desired state can be
// taken out of the cluster, and returns the work that does it while they are
// still reachable, just before terraform destroys their VMs. The check only
// reads; the work must follow a confirmed plan, because a node reset for a plan
// that is then refused keeps running with no configuration.
func (app *App) planDepartingNodes(ctx context.Context, infraPlan *terraform.PlanOutput) (func(context.Context) error, error) {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)

	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		return nil, fmt.Errorf("resolve tfvars: %w", err)
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		return nil, fmt.Errorf("load terraform extras: %w", err)
	}

	desired, err := stateMgr.LoadDesiredState(ctx)
	if err != nil {
		return nil, fmt.Errorf("load desired state: %w", err)
	}

	deployed, err := stateMgr.LoadDeployedState(ctx)
	if err != nil {
		return nil, fmt.Errorf("load deployed state: %w", err)
	}

	deleted, err := deletedTalosVMs(infraPlan)
	if err != nil {
		return nil, err
	}
	if err := app.checkDeletionsRecorded(deleted, deployed); err != nil {
		return nil, err
	}

	if !deployed.BootstrapCompleted {
		return nil, nil
	}

	// Build plan with nil live map - we only need the removal diff
	plan, err := stateMgr.BuildReconcilePlan(ctx, desired, deployed, nil)
	if err != nil {
		return nil, fmt.Errorf("build removal plan: %w", err)
	}

	// A node is only reset when this apply takes its VM away. One that keeps its
	// VM is left for reconcile, which asks about it separately.
	keepsVM := func(vmid types.VMID) bool {
		if _, ok := deleted[vmid]; ok {
			return false
		}
		app.printKeptNode(ctx, deployed, vmid)
		if app.keptVMs == nil {
			app.keptVMs = make(map[types.VMID]bool)
		}
		app.keptVMs[vmid] = true
		return true
	}
	plan.RemoveWorkers = slices.DeleteFunc(plan.RemoveWorkers, keepsVM)
	plan.RemoveControlPlanes = slices.DeleteFunc(plan.RemoveControlPlanes, keepsVM)

	replaced := append(replacedControlPlanes(deleted, deployed, plan.RemoveControlPlanes),
		unrecordedControlPlanes(deleted, deployed)...)

	// A worker that stays in the tfvars while its VM goes is replaced. It leaves
	// the cluster like any other, and the reconcile after the apply adds it back.
	var replacedWorkers []types.VMID
	for vmid, role := range deleted {
		if spec, wanted := desired[vmid]; wanted && spec.Role == types.RoleWorker && role == types.RoleWorker &&
			!slices.Contains(plan.RemoveWorkers, vmid) {
			replacedWorkers = append(replacedWorkers, vmid)
		}
	}
	workers, err := checkReplacedWorkers(replacedWorkers, deployed, "talops up")
	if err != nil {
		return nil, err
	}
	plan.RemoveWorkers = append(plan.RemoveWorkers, workers...)

	if len(plan.RemoveWorkers) == 0 && len(plan.RemoveControlPlanes) == 0 && len(replaced) == 0 {
		return nil, nil
	}
	return app.vetRemovals(ctx, stateMgr, deployed, plan, replaced, "talops up")
}

// checkReplacedWorkers allows a run to replace one worker, as each takes its
// disks, and the Longhorn copies on them, with it. It returns the ones still in
// the record, which are to be drained; one already removed by a run that then
// failed counts towards the limit, its VM being still to go.
func checkReplacedWorkers(replaced []types.VMID, deployed *types.ClusterState, again string) ([]types.VMID, error) {
	slices.Sort(replaced)
	if len(replaced) > 1 {
		return nil, fmt.Errorf("the plan replaces workers with VMIDs %v, but only one may be replaced in a run; "+
			"nothing was changed. Make the plan replace only one (`talops infra plan` shows why each is replaced) "+
			"and run `%s` again, or follow \"Replaced workers\" in terraform/README.md", replaced, again)
	}
	return slices.DeleteFunc(replaced, func(vmid types.VMID) bool {
		return !slices.ContainsFunc(deployed.Workers, func(w types.NodeState) bool { return w.VMID == vmid })
	}), nil
}

// vetRemovals checks that the nodes in plan can leave the cluster and that the
// replaced control planes can be destroyed, and returns the work to do once the
// infrastructure plan is confirmed. again is the command that runs this once
// more.
func (app *App) vetRemovals(
	ctx context.Context,
	stateMgr *state.Manager,
	deployed *types.ClusterState,
	plan *types.ReconcilePlan,
	replaced []types.VMID,
	again string,
) (func(context.Context) error, error) {
	cfg := app.Cfg
	removing := len(plan.RemoveWorkers) > 0 || len(plan.RemoveControlPlanes) > 0

	if err := requireAddresses(deployed, plan); err != nil {
		return nil, err
	}

	talosClient, err := app.runningClusterTalos(ctx)
	if err != nil {
		return nil, err
	}
	nodes := app.removalAPI(talosClient)

	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(cfg.ClusterName)
	k8sClient.DrainTimeout = cfg.DrainTimeout
	if app.Session != nil && app.Session.AuditLog != nil {
		k8sClient.SetAuditLogger(app.Session.AuditLog)
	}

	// Checked before any node is touched, so a refusal leaves workers in place too.
	removal, err := checkControlPlaneRemoval(ctx, nodes, deployed.ControlPlanes, plan.RemoveControlPlanes, replaced)
	if err != nil {
		return nil, err
	}

	// Validate kubeconfig before kubectl calls
	if removing && len(deployed.ControlPlanes) > 0 {
		kubeconfigMgr := talos.NewKubeconfigManager(talosClient, app.Logger)
		if err := kubeconfigMgr.Verify(ctx, cfg.ClusterName); err != nil {
			app.Logger.Warn("kubeconfig invalid, refreshing before removal",
				zap.Error(err))
			fetch := func(ctx context.Context, ip net.IP) error {
				return kubeconfigMgr.FetchAndMerge(ctx, ip, cfg.ClusterName, cfg.ControlPlaneEndpoint)
			}
			if fetchErr := app.renewLogin(ctx, nodes, deployed.ControlPlanes, fetch); fetchErr != nil {
				return nil, fmt.Errorf("kubeconfig refresh for pre-infra removal: %w", fetchErr)
			}
		}
	}

	if removing {
		if err := app.identifyDeparting(ctx, k8sClient, nodes, deployed, plan); err != nil {
			return nil, err
		}
		app.printDepartingNodes(deployed, plan)
	}
	app.printReplacedControlPlanes(deployed, replaced, removal.replacedMembers)

	return func(ctx context.Context) error {
		return app.removeDepartingNodes(ctx, stateMgr, deployed, plan, replaced, k8sClient, nodes, again)
	}, nil
}

// runningClusterTalos is a Talos client for the cluster the record describes.
func (app *App) runningClusterTalos(ctx context.Context) (*talos.Client, error) {
	// Initializing without a talosconfig generates new cluster secrets, which
	// could never reach the running nodes.
	talosconfig := filepath.Join(app.Cfg.SecretsDir, "talosconfig")
	if _, err := os.Stat(talosconfig); err != nil {
		return nil, fmt.Errorf("talosconfig of the running cluster: %w", err)
	}
	talosClient := talos.NewClient(app.Cfg)
	talosClient.SetLogger(app.Logger)
	if app.Session != nil && app.Session.AuditLog != nil {
		talosClient.SetAuditLogger(app.Session.AuditLog)
	}
	if err := talosClient.Initialize(ctx); err != nil {
		return nil, fmt.Errorf("initialize talos client: %w", err)
	}
	return talosClient, nil
}

// checkDestroyedNodes vets a plan for `infra deploy`. A worker it replaces is
// drained and removed as `up` would. A control plane VM it deletes leaves its
// etcd member behind, as no control plane is taken out of the cluster here.
func (app *App) checkDestroyedNodes(ctx context.Context, infraPlan *terraform.PlanOutput) (func(context.Context) error, error) {
	deleted, err := deletedTalosVMs(infraPlan)
	if err != nil {
		return nil, err
	}
	replacements := replacedWorkerVMs(infraPlan)
	maps.DeleteFunc(deleted, func(vmid types.VMID, role types.Role) bool {
		return role != types.RoleControlPlane && !slices.Contains(replacements, vmid)
	})
	if len(deleted) == 0 {
		return nil, nil
	}

	if err := app.requireTFVarsCluster(); err != nil {
		return nil, err
	}
	deployed, err := app.loadDeployedState(ctx)
	if err != nil {
		return nil, err
	}
	if err := app.checkDeletionsRecorded(deleted, deployed); err != nil {
		return nil, err
	}
	if !deployed.BootstrapCompleted {
		return nil, nil
	}
	destroyed := append(replacedControlPlanes(deleted, deployed, nil), unrecordedControlPlanes(deleted, deployed)...)
	workers, err := checkReplacedWorkers(replacements, deployed, "talops infra deploy")
	if err != nil {
		return nil, err
	}
	if len(workers) > 0 {
		return app.vetRemovals(ctx, state.NewManager(app.Cfg, app.Logger), deployed,
			&types.ReconcilePlan{RemoveWorkers: workers}, destroyed, "talops infra deploy")
	}
	if len(destroyed) == 0 {
		return nil, nil
	}

	talosClient, err := app.runningClusterTalos(ctx)
	if err != nil {
		return nil, err
	}
	checked := func(ctx context.Context) (controlPlaneRemoval, error) {
		return checkControlPlaneRemoval(ctx, app.removalAPI(talosClient), deployed.ControlPlanes, nil, destroyed)
	}
	removal, err := checked(ctx)
	if err != nil {
		return nil, err
	}
	check := func(ctx context.Context) error {
		_, err := checked(ctx)
		return err
	}
	app.printReplacedControlPlanes(deployed, destroyed, removal.replacedMembers)
	return check, nil
}

// checkDeletionsRecorded refuses a plan that deletes a Talos VM the bootstrap
// record does not list under that role. Nothing else about such a VM can be
// checked, and an empty or foreign record would otherwise pass every check.
// Workers count too: their disks hold Longhorn replicas, and an unrecorded one
// is destroyed undrained.
func (app *App) checkDeletionsRecorded(deleted map[types.VMID]types.Role, deployed *types.ClusterState) error {
	recorded := func(vmid types.VMID, nodes []types.NodeState) bool {
		return slices.ContainsFunc(nodes, func(n types.NodeState) bool { return n.VMID == vmid })
	}
	var unrecorded, pending []types.VMID
	for vmid, role := range deleted {
		nodes := deployed.Workers
		if role == types.RoleControlPlane {
			nodes = deployed.ControlPlanes
		}
		switch {
		case recorded(vmid, nodes):
		case removedAwaitingDelete(deployed, vmid, role):
			pending = append(pending, vmid)
		default:
			unrecorded = append(unrecorded, vmid)
		}
	}
	app.printPendingDeletions(pending)
	if len(unrecorded) == 0 {
		return nil
	}
	slices.Sort(unrecorded)
	mismatch := fmt.Sprintf("plan deletes Talos VM(s) %v that the bootstrap record of cluster %q does not list",
		unrecorded, app.Cfg.ClusterName)
	if !app.Cfg.DestroyUnrecordedVMs {
		return fmt.Errorf("%s: check that this is the right cluster and record. "+
			"To destroy them anyway, pass --destroy-unrecorded-vms", mismatch)
	}
	app.Logger.Warn("destroying VMs the bootstrap record does not list, without drain or etcd removal",
		zap.String("mismatch", mismatch))
	return nil
}

// removedAwaitingDelete reports whether a VM belongs to a node that talops took
// out of the cluster, as after a run that stopped before its VM was deleted. VMIDs
// are reused, so only the latest removal counts, under its own role, and only
// while no node in use has the VMID. Applying a config to the VMID again drops
// the entry, so it cannot vouch for a later machine that may have joined.
func removedAwaitingDelete(deployed *types.ClusterState, vmid types.VMID, role types.Role) bool {
	// Without a completed bootstrap the entries are left from a torn down cluster.
	if !deployed.BootstrapCompleted {
		return false
	}
	inUse := func(n types.NodeState) bool { return n.VMID == vmid }
	if slices.ContainsFunc(deployed.ControlPlanes, inUse) || slices.ContainsFunc(deployed.Workers, inUse) {
		return false
	}
	for _, node := range slices.Backward(deployed.RemovedNodes) {
		if node.VMID == vmid {
			return node.LeftCluster && node.Role == role
		}
	}
	return false
}

func (app *App) printPendingDeletions(vmids []types.VMID) {
	slices.Sort(vmids)
	for _, vmid := range vmids {
		_, _ = fmt.Fprintf(app.Session.Console, "VMID %d: already removed, VM still to delete\n", vmid)
	}
}

// printDepartingNodes names the nodes a confirmed plan drains and resets.
func (app *App) printDepartingNodes(deployed *types.ClusterState, plan *types.ReconcilePlan) {
	list := func(role types.Role, vmids []types.VMID, nodes []types.NodeState) {
		for _, vmid := range vmids {
			for _, node := range nodes {
				if node.VMID == vmid {
					_, _ = fmt.Fprintf(app.Session.Console, "  - %s VMID %d (%s)\n", role, vmid, node.IP)
				}
			}
		}
	}
	_, _ = fmt.Fprintln(app.Session.Console, "\nThese nodes are drained and reset before their VMs are deleted:")
	list(types.RoleControlPlane, plan.RemoveControlPlanes, deployed.ControlPlanes)
	list(types.RoleWorker, plan.RemoveWorkers, deployed.Workers)
}

// replacedWorkerVMs lists the worker VMs a plan deletes and creates anew.
func replacedWorkerVMs(plan *terraform.PlanOutput) []types.VMID {
	var replaced []types.VMID
	for _, rc := range plan.ResourceChanges {
		vmid, ok := rc.Change.Before["vm_id"].(float64)
		if ok && inTargets(rc.Address, talosNodeTargets) && !inTargets(rc.Address, []string{controlPlaneResource}) &&
			slices.Contains(rc.Change.Actions, "delete") && slices.Contains(rc.Change.Actions, "create") {
			replaced = append(replaced, types.VMID(vmid))
		}
	}
	return replaced
}

// unrecordedControlPlanes lists the control plane VMs a plan deletes that the
// record cannot account for, which --destroy-unrecorded-vms lets through. In a
// running cluster each may still be an etcd member.
func unrecordedControlPlanes(deleted map[types.VMID]types.Role, deployed *types.ClusterState) []types.VMID {
	var unrecorded []types.VMID
	for vmid, role := range deleted {
		listed := slices.ContainsFunc(deployed.ControlPlanes, func(n types.NodeState) bool { return n.VMID == vmid })
		if role == types.RoleControlPlane && !listed && !removedAwaitingDelete(deployed, vmid, role) {
			unrecorded = append(unrecorded, vmid)
		}
	}
	slices.Sort(unrecorded)
	return unrecorded
}

// replacedControlPlanes lists the recorded control planes whose VMs a plan
// deletes though they are not leaving the cluster, which a replacement does.
func replacedControlPlanes(deleted map[types.VMID]types.Role, deployed *types.ClusterState, departing []types.VMID) []types.VMID {
	var replaced []types.VMID
	for _, cp := range deployed.ControlPlanes {
		if _, ok := deleted[cp.VMID]; ok && !slices.Contains(departing, cp.VMID) {
			replaced = append(replaced, cp.VMID)
		}
	}
	return replaced
}

// printKeptNode says how to remove a node that left the tfvars and that `up`
// leaves in the cluster, whether its VM still exists or is already destroyed.
func (app *App) printKeptNode(ctx context.Context, deployed *types.ClusterState, vmid types.VMID) {
	var address net.IP
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		if node.VMID == vmid {
			address = node.IP
		}
	}
	// A destroyed server cannot be Ready, so a Ready node there is another one.
	name := "<node>"
	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(app.Cfg.ClusterName)
	if nodes, err := k8sClient.GetParsedNodes(ctx); err == nil && address != nil {
		for _, node := range nodes {
			if node.IP == address.String() && !strings.HasPrefix(node.Status, "Ready") {
				name = node.Name
			}
		}
	}
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(app.Session.Console, format+"\n", args...) }
	line("\nVMID %d left the tfvars, but this plan does not delete its VM, so `up` leaves its node "+
		"(recorded at %s) in the cluster.\nIf the VM still exists, remove the node with:\n  talops reconcile", vmid, address)
	line("If the VM is already destroyed, as after `infra deploy`, delete the node object first; only one that is " +
		"NotReady can be it:")
	if name == "<node>" {
		line("  kubectl --context %s get nodes -o wide", app.Cfg.ClusterName)
	}
	line("  kubectl --context %s delete node %s\n  talops reconcile", app.Cfg.ClusterName, name)
}

// printReplacedControlPlanes says what is left to do by hand for the control
// planes a plan destroys though they stay in the cluster.
func (app *App) printReplacedControlPlanes(deployed *types.ClusterState, replaced []types.VMID, members map[types.VMID]uint64) {
	if len(replaced) == 0 {
		return
	}
	configs := state.NewManager(app.Cfg, app.Logger)
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(app.Session.Console, format+"\n", args...) }
	line("\nThese control planes are destroyed without leaving etcd. Their etcd members are not removed by talops:")
	for _, node := range deployed.ControlPlanes {
		if !slices.Contains(replaced, node.VMID) {
			continue
		}
		member := "no etcd member"
		if id, ok := members[node.VMID]; ok {
			member = "old etcd member " + etcdres.FormatMemberID(id)
		}
		line("  - control-plane VMID %d (%s), %s", node.VMID, node.IP, member)
	}
	line("\ntalops does not configure a replaced server. Once its VM runs, apply its config at its new address:")
	for _, node := range deployed.ControlPlanes {
		if slices.Contains(replaced, node.VMID) {
			line("  talosctl -n <address> apply-config --insecure --file %s",
				configs.NodeConfigPath(node.VMID, types.RoleControlPlane))
		}
	}
	line("\nTalos removes an old member with the same hostname as the new server joins. Afterwards run " +
		"`talosctl -n <a running control plane> etcd members`.\nRemove only an old ID listed above, if it is " +
		"still there, and no other:\n  talosctl -n <a running control plane> etcd remove-member <id>\n" +
		"Never remove an ID that `etcd status` of a running server reports. Until the plan is applied, the IDs " +
		"above\nare those of the servers still running.")
}

// removeDepartingNodes drains, deregisters and resets the nodes in plan,
// recording each as it goes so a failure leaves the record accurate.
func (app *App) removeDepartingNodes(
	ctx context.Context,
	stateMgr *state.Manager,
	deployed *types.ClusterState,
	plan *types.ReconcilePlan,
	replaced []types.VMID,
	k8sClient *kubectl.Client,
	nodes removalTalos,
	again string,
) error {
	app.Logger.Info("pre-infra removal: nodes need graceful removal before terraform destroy",
		zap.Int("workers", len(plan.RemoveWorkers)),
		zap.Int("control_planes", len(plan.RemoveControlPlanes)))

	audit := func(tag, msg string) {
		if app.Session != nil && app.Session.AuditLog != nil {
			app.Session.AuditLog.WriteEntry(tag, msg)
		}
	}
	audit("PRE-INFRA-REMOVAL-START", fmt.Sprintf("remove_workers=%d remove_cps=%d", len(plan.RemoveWorkers), len(plan.RemoveControlPlanes)))

	// The answer may have come long after the check, and a member lost since
	// then must stop the run while the workers are still in place.
	if _, err := checkControlPlaneRemoval(ctx, nodes, deployed.ControlPlanes, plan.RemoveControlPlanes, replaced); err != nil {
		return err
	}

	// Again, and for all of them, since the answer to the question may have come late.
	if err := app.identifyDeparting(ctx, k8sClient, nodes, deployed, plan); err != nil {
		return err
	}

	// Taken before the record shrinks: a node whose deletion failed is still listed.
	recorded := recordedAddresses(deployed)
	var removed []types.VMID
	next := fmt.Sprintf("Terraform has applied nothing. Fix the cause and run `%s` again.", again)

	// Remove workers
	for _, vmid := range plan.RemoveWorkers {
		var progress removalProgress
		stop := func(err error) error { return app.removalStopped(err, removed, vmid, progress, next) }
		if err := ctx.Err(); err != nil {
			return stop(fmt.Errorf("node removal interrupted: %w", err))
		}

		var nodeIP net.IP
		for _, w := range deployed.Workers {
			if w.VMID == vmid {
				nodeIP = w.IP
				break
			}
		}

		if nodeIP != nil {
			if err := app.removeNodeFromCluster(ctx, k8sClient, nodes, vmid, nodeIP, recorded, nil, &progress); err != nil {
				return stop(err)
			}
		}

		// Calls cut short only warn, so the node may not have been removed.
		if err := ctx.Err(); err != nil {
			return stop(fmt.Errorf("node removal interrupted at VMID %d, record unchanged for it: %w", vmid, err))
		}
		stateMgr.RemoveNodeState(deployed, vmid, types.RoleWorker)
		if err := stateMgr.Save(ctx, deployed); err != nil {
			return stop(fmt.Errorf("save state after removing VMID %d: %w", vmid, err))
		}
		removed = append(removed, vmid)
		app.touch(vmid, nodeIP).saved = true
	}

	for i, vmid := range plan.RemoveControlPlanes {
		var progress removalProgress
		stop := func(err error) error { return app.removalStopped(err, removed, vmid, progress, next) }
		if err := ctx.Err(); err != nil {
			return stop(fmt.Errorf("node removal interrupted: %w", err))
		}

		var nodeIP net.IP
		for _, cp := range deployed.ControlPlanes {
			if cp.VMID == vmid {
				nodeIP = cp.IP
				break
			}
		}

		if nodeIP != nil {
			quorum := func(ctx context.Context) (controlPlaneRemoval, error) {
				return checkControlPlaneRemoval(ctx, nodes, deployed.ControlPlanes, plan.RemoveControlPlanes[i:], replaced)
			}
			if err := app.removeNodeFromCluster(ctx, k8sClient, nodes, vmid, nodeIP, recorded, quorum, &progress); err != nil {
				return stop(err)
			}
		}

		// Calls cut short only warn, so the node may not have been removed.
		if err := ctx.Err(); err != nil {
			return stop(fmt.Errorf("node removal interrupted at VMID %d, record unchanged for it: %w", vmid, err))
		}
		stateMgr.RemoveNodeState(deployed, vmid, types.RoleControlPlane)
		if err := stateMgr.Save(ctx, deployed); err != nil {
			return stop(fmt.Errorf("save state after removing VMID %d: %w", vmid, err))
		}
		removed = append(removed, vmid)
		app.touch(vmid, nodeIP).saved = true
	}

	// The removals took time, so ask again before the replaced VMs go.
	if len(plan.RemoveWorkers) > 0 || len(plan.RemoveControlPlanes) > 0 {
		if _, err := checkControlPlaneRemoval(ctx, nodes, deployed.ControlPlanes, nil, replaced); err != nil {
			return fmt.Errorf("%w\nAlready removed from the cluster and the record: VMIDs %v.\n%s", err, removed, next)
		}
	}

	audit("PRE-INFRA-REMOVAL-END", "status=success")
	app.Logger.Info("pre-infra removal complete")
	return nil
}

// removeNodeFromCluster handles the graceful removal of a single node: drain, etcd member
// removal (for CPs), K8s node deletion, and Talos reset. A failed drain stops it, unless
// the operator allows that, as does a failed etcd member removal: resetting or destroying
// a current member can cost the cluster its quorum. Other errors are logged as warnings
// since the machine is leaving regardless.
func (app *App) removeNodeFromCluster(
	ctx context.Context,
	k8sClient *kubectl.Client,
	talosClient removalTalos,
	vmid types.VMID,
	nodeIP net.IP,
	// recorded holds the address of every node in the record, this one included.
	recorded []net.IP,
	// quorum is nil for workers. It refuses a removal that would cost etcd its
	// quorum, and names the control plane to carry it out through.
	quorum func(context.Context) (controlPlaneRemoval, error),
	progress *removalProgress,
) error {
	// A refusal before the drain leaves the node in service.
	if quorum != nil {
		if _, err := quorum(ctx); err != nil {
			return err
		}
	}

	identity, err := app.identifyNode(ctx, k8sClient, talosClient, vmid, nodeIP, recorded)
	if err != nil {
		return err
	}
	nodeName, drainErr := identity.name, identity.lookupErr
	switch {
	case errors.Is(drainErr, kubectl.ErrNodeGone):
		// As after a run that stopped before it could record the removal.
		app.Logger.Warn("node is not in Kubernetes, nothing to drain", zap.Int("vmid", int(vmid)))
		drainErr = nil
	case drainErr == nil:
		progress.name, progress.state = nodeName, "may be cordoned, the drain did not finish"
		app.touch(vmid, nodeIP).name = nodeName
		drainErr = k8sClient.DrainNode(ctx, nodeName)
		if drainErr == nil {
			progress.state = "drained and still cordoned"
		}
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("removal of VMID %d interrupted: %w", vmid, err)
	}
	if drainErr != nil {
		if !app.Cfg.AllowFailedDrain {
			return fmt.Errorf("drain VMID %d%s: %w; the node is not removed. Run the command again first, as pods "+
				"may only need longer, or raise --drain-timeout. To remove it undrained, pass --allow-failed-drain",
				vmid, hostDownNote(identity.downHost), drainErr)
		}
		app.Logger.Warn("removing an undrained node", zap.Int("vmid", int(vmid)), zap.Error(drainErr))
	}

	// The drain takes time, so ask again right before the member goes.
	var removal controlPlaneRemoval
	if quorum != nil {
		var err error
		if removal, err = quorum(ctx); err != nil {
			return fmt.Errorf("check quorum again before removing VMID %d: %w", vmid, err)
		}
	}
	// The address may have passed to another machine while the node drained.
	identity, err = app.identifyNode(ctx, k8sClient, talosClient, vmid, nodeIP, recorded)
	if err != nil {
		return err
	}
	healthyEndpoint := removal.endpoint
	etcdMember := quorum != nil && !removal.gone[vmid]

	// Remove from etcd before deleting from K8s (control planes only)
	if etcdMember && healthyEndpoint == nil {
		return fmt.Errorf("no control plane left to remove the etcd member of VMID %d through", vmid)
	}
	if etcdMember {
		memberID, err := talosClient.GetEtcdMemberIDByIP(ctx, healthyEndpoint, nodeIP)
		if err == nil {
			err = talosClient.RemoveEtcdMember(ctx, healthyEndpoint, memberID)
		}
		if err != nil {
			return fmt.Errorf("remove etcd member of VMID %d: %w", vmid, err)
		}
		app.touch(vmid, nodeIP).outOfEtcd = true
		progress.state = "out of etcd, still in the record"
	}

	if nodeName != "" {
		if err := k8sClient.DeleteNode(ctx, nodeName); err != nil {
			app.Logger.Warn("failed to delete node from k8s", zap.String("node", nodeName), zap.Error(err))
		} else {
			app.touch(vmid, nodeIP).deleted = true
			progress.state = "deleted from Kubernetes, not reset, still in the record"
		}
	}

	if !identity.confirmed {
		// Resetting by address would hit whatever holds it next.
		app.Logger.Warn("the machine did not answer, so nothing at its address was reset",
			zap.Int("vmid", int(vmid)), zap.String("ip", nodeIP.String()))
		_, _ = fmt.Fprintf(app.Session.Console, "VMID %d did not answer at %s and was NOT reset. "+
			"If its VM still exists, keep it off.\n", vmid, nodeIP)
		return nil
	}
	resetErr := talosClient.ResetNode(ctx, nodeIP, true)
	if resetErr != nil {
		app.Logger.Warn("graceful reset failed, trying forced", zap.Int("vmid", int(vmid)), zap.Error(resetErr))
		if resetErr = talosClient.ResetNode(ctx, nodeIP, false); resetErr != nil {
			app.Logger.Warn("forced reset also failed", zap.Int("vmid", int(vmid)), zap.Error(resetErr))
		}
	}
	if resetErr == nil {
		app.touch(vmid, nodeIP).reset = true
		progress.state = "reset, still in the record"
	} else if progress.state != "" {
		progress.state += "; the reset FAILED"
	}
	return nil
}

func recordedAddresses(deployed *types.ClusterState) []net.IP {
	var addresses []net.IP
	for _, nodes := range [][]types.NodeState{deployed.Workers, deployed.ControlPlanes} {
		for _, node := range nodes {
			if node.IP != nil {
				addresses = append(addresses, node.IP)
			}
		}
	}
	return addresses
}

// RunPruneNodes deletes NotReady K8s node objects that are not in the desired
// state. This is a standalone command for cleaning up ghost nodes left behind
// by previous scaling test runs or interrupted operations.
func (app *App) RunPruneNodes(ctx context.Context) error {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)

	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		return fmt.Errorf("resolve tfvars: %w", err)
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		return fmt.Errorf("load terraform extras: %w", err)
	}

	desired, err := stateMgr.LoadDesiredState(ctx)
	if err != nil {
		return fmt.Errorf("load deployed state: %w", err)
	}

	deployed, err := stateMgr.LoadDeployedState(ctx)
	if err != nil {
		return fmt.Errorf("load deployed state: %w", err)
	}

	if !deployed.BootstrapCompleted {
		app.Logger.Info("Cluster not bootstrapped, nothing to prune")
		return nil
	}

	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(cfg.ClusterName)
	if app.Session != nil && app.Session.AuditLog != nil {
		k8sClient.SetAuditLogger(app.Session.AuditLog)
	}

	// Validate kubeconfig before kubectl calls
	if len(deployed.ControlPlanes) > 0 {
		talosClient := talos.NewClient(cfg)
		talosClient.SetLogger(app.Logger)
		if err := talosClient.Initialize(ctx); err != nil {
			return fmt.Errorf("initialize talos client: %w", err)
		}

		kubeconfigMgr := talos.NewKubeconfigManager(talosClient, app.Logger)
		if err := kubeconfigMgr.Verify(ctx, cfg.ClusterName); err != nil {
			app.Logger.Warn("kubeconfig invalid, refreshing before prune", zap.Error(err))
			cpIP := deployed.ControlPlanes[0].IP
			if fetchErr := kubeconfigMgr.FetchAndMerge(ctx, cpIP, cfg.ClusterName, cfg.ControlPlaneEndpoint); fetchErr != nil {
				return fmt.Errorf("kubeconfig refresh for prune: %w", fetchErr)
			}
		}
	}

	deleted, err := app.SweepStaleNodes(ctx, k8sClient, desired, deployed)
	if err != nil {
		app.Logger.Warn("prune completed with errors", zap.Error(err))
	}

	action := "deleted"
	if cfg.DryRun {
		action = "would delete"
	}
	app.Logger.Info("prune-nodes complete",
		zap.String("action", action),
		zap.Int("stale_nodes", deleted))

	return err
}

// RunDown destroys the Talos nodes and leaves every other machine in the shared
// Terraform state alone. Nodes are drained only once terraform has accepted the
// destroy plan and the operator has confirmed it; force does not override a
// refused plan.
func (app *App) RunDown(ctx context.Context, skipDrain, force bool) error {
	deployed, err := app.loadDeployedState(ctx)
	if err != nil {
		return fmt.Errorf("down: %w", err)
	}
	if err := app.requireTFVarsCluster(); err != nil {
		return fmt.Errorf("down: %w", err)
	}
	if app.Cfg.ClearRecord {
		if err := app.clearRecord(ctx, deployed); err != nil {
			return fmt.Errorf("down: %w", err)
		}
		return nil
	}
	loss := fmt.Sprintf("This deletes cluster %q: its Talos VMs, etcd and every Longhorn volume on their disks.", app.Cfg.ClusterName)

	if !app.Cfg.AutoApprove && !app.Cfg.DryRun {
		ask := `Type "yes" to plan it: `
		if force {
			ask = `Type "yes" to go ahead with no further question: `
		}
		_, _ = fmt.Fprintf(app.Session.Console, "%s\n%s", loss, ask)
		var resp string
		_, _ = fmt.Scanln(&resp)
		_, _ = fmt.Fprintln(app.Session.ConsoleFile, resp)
		if resp != "yes" {
			app.Logger.Info("cancelled by user")
			return nil
		}
	}

	tfDir, err := app.ResolveTerraformDir()
	if err != nil {
		return err
	}

	opts := recordedDestroy(deployed)
	opts.force = force
	opts.graceful = true
	opts.again, opts.drains = "talops down", true
	opts.targets = talosNodeTargets
	opts.loss = loss
	opts.allowUnrecorded = app.Cfg.DestroyUnrecordedVMs
	if !skipDrain {
		opts.drainedNodes = make(map[types.VMID]string)
		opts.beforeDestroy = func(ctx context.Context) error {
			err := app.drainAllNodes(ctx, opts.drainedNodes)
			if err == nil || ctx.Err() != nil {
				return nil
			}
			if !app.Cfg.AllowFailedDrain {
				if errors.Is(err, errIdentity) {
					return fmt.Errorf("%w\nNothing was destroyed. `talops down --skip-drain` destroys the VMs without "+
						"draining; --allow-failed-drain drains only the nodes that could be identified", err)
				}
				return fmt.Errorf("%w; nothing was destroyed, but nodes may be left cordoned. Run the command again "+
					"first, or raise --drain-timeout. To destroy anyway, pass --allow-failed-drain", err)
			}
			app.Logger.Warn("drain failed; continuing with destroy", zap.Error(err))
			return nil
		}
	}

	destroyed, err := app.destroyInfra(ctx, tfDir, opts)
	if err != nil {
		return fmt.Errorf("down: destroy failed: %w", err)
	}
	if !destroyed {
		return nil
	}

	// Reset bootstrap state so the next `talops up` starts fresh.
	// Without this, stale state causes the reconciler to skip bootstrap
	// and fail trying to reach a K8s API that doesn't exist yet.
	if err := app.resetBootstrapState(ctx); err != nil {
		return fmt.Errorf("down: the cluster is destroyed but its bootstrap record still describes it, "+
			"VMIDs %v included; run `talops down --clear-record`: %w", opts.recorded, err)
	}

	return nil
}

// clearRecord forgets a cluster whose VMs are already gone, for when a destroy
// finished but the record could not be updated. It destroys nothing. Left in
// place, the record would make `up` treat new machines as already bootstrapped.
func (app *App) clearRecord(ctx context.Context, deployed *types.ClusterState) error {
	tfDir, err := app.ResolveTerraformDir()
	if err != nil {
		return err
	}
	runner := terraform.NewRunner(tfDir, app.Logger)
	if app.Session != nil {
		runner.SetOutput(app.Session.Console)
	}
	if err := runner.Init(ctx); err != nil {
		return err
	}
	resources, err := runner.StateList(ctx)
	if err != nil {
		return fmt.Errorf("state list: %w", err)
	}
	if left := filterTargets(resources, talosNodeTargets); len(left) > 0 {
		return fmt.Errorf("terraform state still lists %d Talos VM(s); --clear-record is only for a state with none", len(left))
	}

	if !deployed.BootstrapCompleted && len(deployed.ControlPlanes) == 0 && len(deployed.Workers) == 0 {
		app.Logger.Info("the bootstrap record describes no cluster, nothing to clear")
		return nil
	}
	_, _ = fmt.Fprintf(app.Session.Console,
		"Terraform state lists no Talos nodes. The bootstrap record of cluster %q lists %d control plane(s) and %d worker(s).\n"+
			"Clear it only if those machines are gone, not merely missing from this state.\n",
		app.Cfg.ClusterName, len(deployed.ControlPlanes), len(deployed.Workers))
	if app.Cfg.DryRun {
		app.Logger.Info("dry run complete, record unchanged")
		return nil
	}
	if !app.Cfg.AutoApprove && !app.PromptConfirm("Clear the record? [y/N]: ") {
		return nil
	}
	return app.resetBootstrapState(ctx)
}

// requireTFVarsCluster refuses a cluster name the tfvars do not agree with.
// The destroy targets come from the tfvars and the backend whatever the name
// says, so a different --cluster would only mislabel what gets destroyed.
func (app *App) requireTFVarsCluster() error {
	name, err := state.NewManager(app.Cfg, app.Logger).TFVarsClusterName()
	if err != nil {
		return err
	}
	if name != "" && name != app.Cfg.ClusterName {
		return fmt.Errorf("cluster %q was asked for, but the tfvars describe cluster %q; nothing was changed",
			app.Cfg.ClusterName, name)
	}
	return nil
}

// resetBootstrapState clears the bootstrap after a full cluster teardown.
// Preserves RemovedNodes for audit trail but marks the cluster as not bootstrapped
// and clears all active node lists.
func (app *App) resetBootstrapState(ctx context.Context) error {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)
	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		app.Logger.Warn("could not resolve tfvars for state reset", zap.Error(err))
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		app.Logger.Warn("could not load terraform extras for state reset", zap.Error(err))
	}

	deployed, err := stateMgr.LoadDeployedState(ctx)
	if err != nil {
		return fmt.Errorf("load bootstrap record: %w", err)
	}

	// Move all active nodes to removed audit trail
	now := time.Now()
	for _, cp := range deployed.ControlPlanes {
		cp.Role = types.RoleControlPlane
		cp.RemovedAt = &now
		deployed.RemovedNodes = append(deployed.RemovedNodes, cp)
	}
	for _, w := range deployed.Workers {
		w.Role = types.RoleWorker
		w.RemovedAt = &now
		deployed.RemovedNodes = append(deployed.RemovedNodes, w)
	}

	deployed.ControlPlanes = nil
	deployed.Workers = nil
	deployed.BootstrapCompleted = false
	deployed.FirstControlPlane = 0
	deployed.Timestamp = now

	if err := stateMgr.Save(ctx, deployed); err != nil {
		return fmt.Errorf("save reset bootstrap record: %w", err)
	}
	app.Logger.Info("bootstrap state reset after cluster teardown")
	return nil
}

// loadDeployedState reads the bootstrap record of the cluster named in tfvars.
func (app *App) loadDeployedState(ctx context.Context) (*types.ClusterState, error) {
	stateMgr := state.NewManager(app.Cfg, app.Logger)
	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		return nil, fmt.Errorf("resolve tfvars: %w", err)
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		return nil, fmt.Errorf("load terraform extras: %w", err)
	}

	deployed, err := stateMgr.LoadDeployedState(ctx)
	if err != nil {
		return nil, fmt.Errorf("load deployed state: %w", err)
	}
	return deployed, nil
}

// drainAllNodes drains every recorded node, noting in names each Kubernetes node
// it set out to drain.
func (app *App) drainAllNodes(ctx context.Context, names map[types.VMID]string) error {
	deployed, err := app.loadDeployedState(ctx)
	if err != nil {
		return err
	}

	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(app.Cfg.ClusterName)
	k8sClient.DrainTimeout = app.Cfg.DrainTimeout
	if app.Session != nil && app.Session.AuditLog != nil {
		k8sClient.SetAuditLogger(app.Session.AuditLog)
	}

	var failCount int
	var unproven []error
	type drainTarget struct {
		vmid types.VMID
		name string
	}
	var targets []drainTarget

	// Every node is identified before the first is drained, so a refusal changes
	// nothing. Workers come first, then control planes.
	for _, node := range slices.Concat(deployed.Workers, deployed.ControlPlanes) {
		if node.IP == nil {
			app.Logger.Warn("no recorded address, not drained", zap.Int("vmid", int(node.VMID)))
			failCount++
			continue
		}
		identity, err := app.identifyNode(ctx, k8sClient, nil, node.VMID, node.IP, recordedAddresses(deployed))
		switch {
		case err != nil:
			app.Logger.Warn("not drained", zap.Int("vmid", int(node.VMID)), zap.Error(err))
			unproven = append(unproven, err)
		case errors.Is(identity.lookupErr, kubectl.ErrNodeGone):
			app.Logger.Warn("node is not in Kubernetes, nothing to drain", zap.Int("vmid", int(node.VMID)))
		case identity.lookupErr != nil:
			app.Logger.Warn("could not resolve node name", zap.Int("vmid", int(node.VMID)), zap.Error(identity.lookupErr))
			failCount++
		default:
			targets = append(targets, drainTarget{node.VMID, identity.name})
		}
	}
	if len(unproven) > 0 && !app.Cfg.AllowFailedDrain {
		return fmt.Errorf("no node was drained: %w", errors.Join(unproven...))
	}
	failCount += len(unproven)

	for _, target := range targets {
		names[target.vmid] = target.name
		app.Logger.Info("draining node", zap.String("node", target.name), zap.Int("vmid", int(target.vmid)))
		if err := k8sClient.DrainNode(ctx, target.name); err != nil {
			app.Logger.Warn("drain failed", zap.String("node", target.name), zap.Error(err))
			failCount++
		}
	}

	if failCount > 0 {
		return fmt.Errorf("%d node(s) failed to drain", failCount)
	}
	return nil
}
