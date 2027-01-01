package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"go.uber.org/zap"
)

// Variables rather than constants so tests can run the waits without sleeping.
var (
	// nodeBackTimeout is how long a reconfigured node has to be fully back.
	nodeBackTimeout = 10 * time.Minute
	nodeBackPoll    = 10 * time.Second
	// configSettle is how long a change applied without a reboot is given to
	// restart what it restarts, before the node is judged.
	// Kubernetes takes some 40 to 50 seconds to notice a dead kubelet, so this
	// has to be longer for a node to be judged by it.
	configSettle = 75 * time.Second
)

// updateOrder is the order nodes get new configs in: workers first, so that a
// change which breaks a node shows on one that holds no etcd member and can be
// lost without touching the API, then control planes. Nodes without a recorded
// address get nothing and are left out.
func updateOrder(plan *types.ReconcilePlan, desired map[types.VMID]*types.NodeSpec, deployed *types.ClusterState) []types.VMID {
	var order []types.VMID
	for _, vmid := range plan.UpdateConfigs {
		if _, wanted := desired[vmid]; wanted && recordedIP(deployed, vmid) != nil {
			order = append(order, vmid)
		}
	}
	sortForUpdate(order, desired)
	return order
}

// sortForUpdate puts desired nodes in the order of updateOrder, so that a plan
// lists them as they will be taken.
func sortForUpdate(vmids []types.VMID, desired map[types.VMID]*types.NodeSpec) {
	rank := func(vmid types.VMID) int {
		if desired[vmid].Role == types.RoleControlPlane {
			return 1
		}
		return 0
	}
	slices.SortFunc(vmids, func(a, b types.VMID) int { return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b)) })
}

// selectNodes limits the new configs of a plan to the addresses in list.
func selectNodes(plan *types.ReconcilePlan, deployed *types.ClusterState, list string) error {
	if list == "" {
		return nil
	}
	addresses, err := parseNodeIPs(list)
	if err != nil {
		return fmt.Errorf("parse --nodes flag: %w", err)
	}
	recorded := recordedAddresses(deployed)
	for _, ip := range addresses {
		if !slices.ContainsFunc(recorded, ip.Equal) {
			return fmt.Errorf("--nodes IP %s is not a deployed node", ip)
		}
	}
	plan.UpdateConfigs = slices.DeleteFunc(plan.UpdateConfigs, func(vmid types.VMID) bool {
		return !slices.ContainsFunc(addresses, recordedIP(deployed, vmid).Equal)
	})
	return nil
}

// assessUpdates asks each node to be reconfigured whether it would reboot for
// its new config, once it has proven to be its VM. It changes nothing on them.
func (app *App) assessUpdates(
	ctx context.Context,
	plan *types.ReconcilePlan,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
	stateMgr *state.Manager,
	talosClient *talos.Client,
) (map[types.VMID]bool, map[types.VMID]string, error) {
	nodes := app.removalAPI(talosClient)
	reboots := make(map[types.VMID]bool)
	diffs := make(map[types.VMID]string)
	var failures []error
	for _, vmid := range updateOrder(plan, desired, deployed) {
		ip := recordedIP(deployed, vmid)
		if err := app.proveMachine(ctx, vmid, ip, nodes.SystemUUID); err != nil {
			failures = append(failures, fmt.Errorf("%w. %s", unproven(err, vmid, ip), identityCheck(vmid, ip)))
			continue
		}
		reboot, diff, err := app.askReboot(ctx, desired[vmid], ip, stateMgr, talosClient)
		if err != nil {
			failures = append(failures, fmt.Errorf("VMID %d, at %s: %w", vmid, ip, err))
			continue
		}
		reboots[vmid], diffs[vmid] = reboot, diff
	}
	return reboots, diffs, errors.Join(failures...)
}

// askReboot renders a node's config and asks the node what applying it takes.
func (app *App) askReboot(
	ctx context.Context,
	spec *types.NodeSpec,
	ip net.IP,
	stateMgr *state.Manager,
	talosClient *talos.Client,
) (bool, string, error) {
	if _, err := talosClient.GenerateNodeConfig(ctx, spec, app.Cfg.SecretsDir); err != nil {
		return false, "", fmt.Errorf("generate its config: %w", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, machineProbeTimeout)
	defer cancel()
	reboot, diff, err := app.removalAPI(talosClient).DryRunConfig(probeCtx, ip, stateMgr.NodeConfigPath(spec.VMID, spec.Role))
	if err != nil {
		return false, "", fmt.Errorf("ask what its new config takes: %w", err)
	}
	return reboot, diff, nil
}

// checkIdentities reports which recorded nodes are their VMs, for --plan.
func (app *App) checkIdentities(ctx context.Context, deployed *types.ClusterState, nodes removalTalos) error {
	var failures []error
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		if node.IP == nil {
			_, _ = fmt.Fprintf(app.Session.Console, "VMID %d: no address in the record, so not checked\n", node.VMID)
			continue
		}
		if err := app.proveMachine(ctx, node.VMID, node.IP, nodes.SystemUUID); err != nil {
			failures = append(failures, fmt.Errorf("%w. %s", unproven(err, node.VMID, node.IP), identityCheck(node.VMID, node.IP)))
			continue
		}
		_, _ = fmt.Fprintf(app.Session.Console, "VMID %d at %s: is its VM\n", node.VMID, node.IP)
	}
	return errors.Join(failures...)
}

// updateRun carries what reconfiguring the nodes of one run needs.
type updateRun struct {
	app         *App
	desired     map[types.VMID]*types.NodeSpec
	deployed    *types.ClusterState
	stateMgr    *state.Manager
	talosClient *talos.Client
	nodes       removalTalos
	k8s         *kubectl.Client
	// starting is a cluster being bootstrapped, which has no health to protect
	// or to wait for yet.
	starting bool
}

// updateConfigs gives the nodes of a plan their new configs one at a time, and
// goes on only once the last one is fully back.
func (app *App) updateConfigs(
	ctx context.Context,
	plan *types.ReconcilePlan,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
	stateMgr *state.Manager,
	talosClient *talos.Client,
	k8sClient *kubectl.Client,
) error {
	run := &updateRun{
		app: app, desired: desired, deployed: deployed, stateMgr: stateMgr, talosClient: talosClient,
		nodes: app.removalAPI(talosClient), k8s: k8sClient, starting: plan.NeedsBootstrap,
	}
	order := updateOrder(plan, desired, deployed)
	var done []types.VMID
	stopped := func(i int, err error) error {
		return fmt.Errorf("%w\nReconfigured and back: VMIDs %v. Not given a new config: VMIDs %v. "+
			"Then run `talops reconcile` again", err, done, order[i:])
	}

	// A cluster too weak for any of the changes is refused before the first.
	if !run.starting {
		for _, vmid := range order {
			if err := run.spare(ctx, vmid, plan.Reboots[vmid]); err != nil {
				return stopped(0, err)
			}
		}
	}

	for i, vmid := range order {
		if err := ctx.Err(); err != nil {
			return stopped(i, fmt.Errorf("interrupted: %w", err))
		}
		sent, err := run.update(ctx, vmid, plan.Reboots)
		if err != nil {
			rest := i
			if sent {
				rest = i + 1
			}
			return fmt.Errorf("%w\nReconfigured and back: VMIDs %v. Not given a new config: VMIDs %v. "+
				"Then run `talops reconcile` again", err, done, order[rest:])
		}
		done = append(done, vmid)
	}
	return nil
}

// update reconfigures one node and waits for it. sent reports whether the node
// may have its config.
func (r *updateRun) update(ctx context.Context, vmid types.VMID, planned map[types.VMID]bool) (sent bool, err error) {
	app, spec := r.app, r.desired[vmid]
	ip := recordedIP(r.deployed, vmid)
	prove := func() error {
		if err := app.proveMachine(ctx, vmid, ip, r.nodes.SystemUUID); err != nil {
			return fmt.Errorf("%w. %s", unproven(err, vmid, ip), identityCheck(vmid, ip))
		}
		return nil
	}

	var cordoned string
	defer func() {
		if err != nil && cordoned != "" {
			err = fmt.Errorf("%w\nNode %s is still cordoned. Once it is proven and healthy: "+
				"`kubectl --context %s uncordon %s`", err, cordoned, app.Cfg.ClusterName, cordoned)
		}
	}()

	if err := prove(); err != nil {
		return false, err
	}
	reboot, _, err := app.askReboot(ctx, spec, ip, r.stateMgr, r.talosClient)
	if err != nil {
		return false, fmt.Errorf("VMID %d, at %s: %w", vmid, ip, err)
	}
	if reboot && planned != nil && !planned[vmid] {
		return false, fmt.Errorf("VMID %d would now reboot, which the plan did not show", vmid)
	}

	var name, bootID string
	if !r.starting {
		if err := r.spare(ctx, vmid, reboot); err != nil {
			return false, err
		}
		if reboot {
			if name, err = r.nodeName(ctx, vmid, ip); err != nil {
				return false, err
			}
			bootIDs, err := r.k8s.NodeBootIDs(ctx)
			if err != nil || bootIDs[name] == "" {
				return false, fmt.Errorf("VMID %d: the boot ID of node %s could not be read, so its reboot "+
					"could not be told: %w", vmid, name, cmp.Or(err, errors.New("none reported")))
			}
			bootID = bootIDs[name]
			cordoned = name
			if err := r.k8s.DrainNode(ctx, name); err != nil {
				if ctx.Err() != nil || !app.Cfg.AllowFailedDrain {
					return false, fmt.Errorf("drain VMID %d: %w; it got no new config. Run the command again first, "+
						"as pods may only need longer, or raise --drain-timeout. To go on undrained, pass "+
						"--allow-failed-drain", vmid, err)
				}
				app.Logger.Warn("rebooting an undrained node", zap.Int("vmid", int(vmid)), zap.Error(err))
			}
		}
	}

	// Again, as the drain and the checks take time.
	if err := prove(); err != nil {
		return false, err
	}
	path := r.stateMgr.NodeConfigPath(vmid, spec.Role)
	app.Logger.Info("applying updated config", zap.Int("vmid", int(vmid)), zap.Bool("reboot", reboot))
	if err := r.nodes.ApplyRunningConfig(ctx, ip, path, reboot); err != nil {
		// A request that failed may still have reached the node.
		return true, fmt.Errorf("VMID %d, at %s: applying its config failed, so check what it runs with "+
			"`talosctl -n %s get machineconfig`: %w", vmid, ip, ip, err)
	}

	if !r.starting {
		if err := r.waitBack(ctx, vmid, ip, bootID); err != nil {
			return true, fmt.Errorf("VMID %d was sent its config and is not back: %w\nLook at it with "+
				"`talosctl -n %s dmesg` and `kubectl --context %s get nodes -o wide`", vmid, err, ip, app.Cfg.ClusterName)
		}
		if cordoned != "" {
			if err := r.k8s.UncordonNode(ctx, cordoned); err != nil {
				return true, fmt.Errorf("uncordon VMID %d: %w", vmid, err)
			}
			cordoned = ""
		}
		if err := r.k8s.WaitForLonghornVolumesHealthy(ctx, nodeBackTimeout); err != nil {
			return true, fmt.Errorf("VMID %d is back, but %w", vmid, err)
		}
	}

	// Recorded only now, so that a run stopped above comes back to this node.
	configHash, hashErr := talos.HashFile(path)
	if hashErr != nil {
		app.Logger.Warn("failed to hash config file", zap.Int("vmid", int(vmid)), zap.Error(hashErr))
	}
	templateHash, hashErr := r.talosClient.NodeTemplateHash(spec)
	if hashErr != nil {
		app.Logger.Warn("failed to compute template hash", zap.Int("vmid", int(vmid)), zap.Error(hashErr))
	}
	r.stateMgr.UpdateNodeState(r.deployed, vmid, ip.String(), configHash, templateHash, spec.Role)
	if err := r.stateMgr.Save(ctx, r.deployed); err != nil {
		return true, fmt.Errorf("save state after reconfiguring VMID %d: %w", vmid, err)
	}
	return true, nil
}

// spare refuses a config change to a node the cluster could not do without for
// a while: any change can leave it broken, not only one that reboots.
func (r *updateRun) spare(ctx context.Context, vmid types.VMID, reboot bool) error {
	if err := r.canSpare(ctx, vmid, r.desired[vmid].Role, reboot); err != nil {
		ip := recordedIP(r.deployed, vmid)
		show, send := r.app.byHand(ip, r.stateMgr.NodeConfigPath(vmid, r.desired[vmid].Role))
		return fmt.Errorf("the cluster cannot spare VMID %d now: %w. Bring that back first. If this change is itself "+
			"the repair, send it by hand, to this node only: `%s` shows what it changes, and `%s` sends it, "+
			"which reboots the node if the change needs that", vmid, err, show, send)
	}
	return nil
}

// byHand names the commands that show and send one node's config without talops.
func (app *App) byHand(ip net.IP, path string) (show, send string) {
	send = fmt.Sprintf("talosctl -n %s apply-config --file %s", ip, path)
	return send + " --dry-run", send
}

// canSpare says what the cluster lacks to do without the node for a while, or
// nil. The volumes are asked about only if it is to reboot.
func (r *updateRun) canSpare(ctx context.Context, vmid types.VMID, role types.Role, reboot bool) error {
	total := len(r.deployed.ControlPlanes)
	if role == types.RoleControlPlane && total > 1 {
		healthy := 0
		var unwell []string
		for _, cp := range r.deployed.ControlPlanes {
			// With fewer than three there is no spare, so all must be well.
			if cp.VMID == vmid && total > 2 {
				continue
			}
			if err := r.etcdMember(ctx, cp.IP); err != nil {
				unwell = append(unwell, fmt.Sprintf("VMID %d (%v)", cp.VMID, err))
				continue
			}
			healthy++
		}
		needed := total/2 + 1
		if total < 3 {
			needed = total
		}
		if healthy < needed {
			return fmt.Errorf("etcd quorum needs %d healthy members besides it and has %d: %s",
				needed, healthy, strings.Join(unwell, ", "))
		}
	}

	listed, err := r.k8s.GetParsedNodes(ctx)
	if err != nil {
		return fmt.Errorf("the nodes could not be listed: %w", err)
	}
	for _, node := range slices.Concat(r.deployed.ControlPlanes, r.deployed.Workers) {
		if node.VMID == vmid {
			continue
		}
		if !slices.ContainsFunc(listed, func(k kubectl.KubeNode) bool { return k.IP == node.IP.String() && ready(k) }) {
			return fmt.Errorf("VMID %d, at %s, is not a Ready Kubernetes node", node.VMID, node.IP)
		}
	}
	if reboot {
		// No time to wait: this asks once.
		if err := r.k8s.WaitForLonghornVolumesHealthy(ctx, 0); err != nil {
			return err
		}
	}
	return nil
}

// ready reports a Ready node, cordoned or not.
func ready(node kubectl.KubeNode) bool {
	return node.Status == "Ready" || strings.HasPrefix(node.Status, "Ready,")
}

// etcdMember fails unless the control plane at ip answers as a healthy etcd
// member with no alarm.
func (r *updateRun) etcdMember(ctx context.Context, ip net.IP) error {
	if ip == nil {
		return errors.New("the record has no address for it")
	}
	status, err := probeEtcdStatus(ctx, r.nodes, ip)
	if err != nil {
		return err
	}
	if len(status.Errors) > 0 {
		return fmt.Errorf("etcd reports: %s", strings.Join(status.Errors, "; "))
	}
	return status.Healthy()
}

// nodeName is the Kubernetes node listed at ip, proven to be the VM.
func (r *updateRun) nodeName(ctx context.Context, vmid types.VMID, ip net.IP) (string, error) {
	name, err := r.k8s.GetNodeNameByIP(ctx, ip)
	if err != nil {
		return "", fmt.Errorf("VMID %d: %w", vmid, err)
	}
	uuid, _, _, err := r.app.proxmoxAPI().VMUUID(ctx, int(vmid))
	if err != nil {
		return "", unproven(err, vmid, ip)
	}
	uuids, err := r.k8s.NodeSystemUUIDs(ctx)
	if err != nil {
		return "", unproven(err, vmid, ip)
	}
	if !strings.EqualFold(uuids[name], uuid) {
		return "", unproven(fmt.Errorf("node %s listed there has system UUID %q, the VM has %q", name, uuids[name], uuid), vmid, ip)
	}
	return name, nil
}

// waitBack returns once the node is its VM again, running in Talos, Ready in
// Kubernetes and, for a control plane, a healthy etcd member. bootID is what it
// had before a change that reboots it, and empty for one that does not.
func (r *updateRun) waitBack(ctx context.Context, vmid types.VMID, ip net.IP, bootID string) error {
	ctx, cancel := context.WithTimeout(ctx, nodeBackTimeout)
	defer cancel()

	back := func() error {
		if err := r.app.proveMachine(ctx, vmid, ip, r.nodes.SystemUUID); err != nil {
			return err
		}
		name, err := r.nodeName(ctx, vmid, ip)
		if err != nil {
			return err
		}
		// Until it reports another boot, everything below is from before.
		if bootID != "" {
			bootIDs, err := r.k8s.NodeBootIDs(ctx)
			if err != nil {
				return err
			}
			if bootIDs[name] == "" || bootIDs[name] == bootID {
				return errors.New("it has not reported a new boot")
			}
		}
		probeCtx, cancel := context.WithTimeout(ctx, machineProbeTimeout)
		defer cancel()
		if err := r.nodes.MachineReady(probeCtx, ip); err != nil {
			return err
		}
		listed, err := r.k8s.GetParsedNodes(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(listed, func(k kubectl.KubeNode) bool { return k.Name == name && ready(k) }) {
			return fmt.Errorf("node %s is not Ready", name)
		}
		if r.desired[vmid].Role == types.RoleControlPlane {
			return r.etcdMember(ctx, ip)
		}
		return nil
	}

	wait := nodeBackPoll
	if bootID == "" {
		wait = configSettle
	}
	var last error
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("not back within %s: %w", nodeBackTimeout, cmp.Or(last, ctx.Err()))
		case <-time.After(wait):
		}
		wait = nodeBackPoll
		err := back()
		if err == nil {
			return nil
		}
		// The limit cutting a question short says nothing new about the node.
		if ctx.Err() == nil {
			last = err
		}
	}
}
