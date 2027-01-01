package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"go.uber.org/zap"
)

func (app *App) DisplayPlan(plan *types.ReconcilePlan) {
	var w io.Writer = os.Stdout
	if app.Session != nil {
		w = app.Session.Console
	}
	app.DisplayPlanTo(plan, w)
}

func (app *App) DisplayPlanTo(plan *types.ReconcilePlan, w io.Writer) {
	box := logging.NewBox(w, app.Cfg.NoColor)
	box.Header("RECONCILIATION PLAN")
	if plan.NeedsBootstrap {
		box.Badge("BOOTSTRAP", "Cluster needs initial bootstrap")
	}
	if len(plan.AddControlPlanes) > 0 {
		box.Item("+", fmt.Sprintf("Add %d control plane(s): %v", len(plan.AddControlPlanes), plan.AddControlPlanes))
	}
	if len(plan.AddWorkers) > 0 {
		box.Item("+", fmt.Sprintf("Add %d worker(s): %v", len(plan.AddWorkers), plan.AddWorkers))
	}
	if len(plan.RemoveControlPlanes) > 0 {
		box.Item("-", fmt.Sprintf("Remove %d control plane(s): %v", len(plan.RemoveControlPlanes), plan.RemoveControlPlanes))
	}
	if len(plan.RemoveWorkers) > 0 {
		box.Item("-", fmt.Sprintf("Remove %d worker(s): %v", len(plan.RemoveWorkers), plan.RemoveWorkers))
	}
	if len(plan.UpdateConfigs) > 0 {
		box.Item("~", fmt.Sprintf("Update %d node config(s), one at a time, workers first: %v",
			len(plan.UpdateConfigs), plan.UpdateConfigs))
		if plan.Reboots != nil {
			var reboots []types.VMID
			for _, vmid := range plan.UpdateConfigs {
				if plan.Reboots[vmid] {
					reboots = append(reboots, vmid)
				}
			}
			if len(reboots) == 0 {
				box.Item("~", "No node reboots for its new config")
			} else {
				box.Item("!", fmt.Sprintf("Drained and REBOOTED: %v", reboots))
			}
		}
	}
	if len(plan.NoOp) > 0 {
		box.Item("=", fmt.Sprintf("%d node(s) unchanged", len(plan.NoOp)))
	}
	if plan.IsEmpty() {
		box.Badge("OK", "Cluster matches desired state — no changes needed")
	}
	box.Footer()
	for _, vmid := range plan.UpdateConfigs {
		if diff, asked := plan.Diffs[vmid]; asked {
			_, _ = fmt.Fprintf(w, "\nVMID %d: what its new config changes, values hidden unless harmless:\n%s\n",
				vmid, cmp.Or(diff, "Talos gave no difference"))
		}
	}
}

// hostsFilePath returns the platform-appropriate hosts file path.
func hostsFilePath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "etc", "hosts")
	}
	return "/etc/hosts"
}

// EnsureEndpointResolvable checks DNS for the control plane endpoint and
// adds a hosts file entry if resolution fails or points to the wrong IP.
func (app *App) EnsureEndpointResolvable() {
	cfg := app.Cfg
	// Skip if endpoint is already an IP
	if net.ParseIP(cfg.ControlPlaneEndpoint) != nil {
		return
	}

	// Check if endpoint resolves correctly
	addrs, err := net.LookupHost(cfg.ControlPlaneEndpoint)
	if err == nil && len(addrs) > 0 {
		for _, addr := range addrs {
			if addr == cfg.HAProxyIP.String() {
				return // Resolves correctly
			}
		}
	}

	entry := fmt.Sprintf("%s %s", cfg.HAProxyIP, cfg.ControlPlaneEndpoint)
	hostsFile := hostsFilePath()

	data, err := os.ReadFile(hostsFile)
	if err != nil {
		app.Logger.Warn("cannot read hosts file", zap.String("path", hostsFile), zap.Error(err))
		app.Logger.Warn("add the following entry manually", zap.String("entry", entry))
		return
	}

	content := string(data)

	// Already correct
	if strings.Contains(content, entry) {
		return
	}

	// Entry exists with wrong IP - update it
	if strings.Contains(content, cfg.ControlPlaneEndpoint) {
		lines := strings.Split(content, "\n")
		for i, line := range lines {
			if strings.Contains(line, cfg.ControlPlaneEndpoint) && !strings.HasPrefix(strings.TrimSpace(line), "#") {
				lines[i] = entry
			}
		}
		if err := writeHostsFile(hostsFile, []byte(strings.Join(lines, "\n"))); err != nil {
			app.Logger.Warn("failed to update hosts file (add manually)", zap.String("path", hostsFile), zap.String("entry", entry), zap.Error(err))
		} else {
			app.Logger.Info("updated hosts entry", zap.String("entry", entry))
		}
		return
	}

	// Append new entry
	appendData := []byte("\n" + entry + "\n")
	if err := appendHostsFile(hostsFile, appendData); err != nil {
		app.Logger.Warn("failed to append to hosts file (add manually)", zap.String("path", hostsFile), zap.String("entry", entry), zap.Error(err))
	} else {
		app.Logger.Info("added hosts entry", zap.String("entry", entry))
	}
}

// writeHostsFile writes the full hosts file content, escalating privileges if needed.
func writeHostsFile(hostsFile string, data []byte) error {
	// Try direct write first
	if err := os.WriteFile(hostsFile, data, 0644); err == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		return fmt.Errorf("permission denied: run as Administrator to modify %s", hostsFile)
	}
	cmd := exec.Command("sudo", "tee", hostsFile)
	cmd.Stdin = strings.NewReader(string(data))
	cmd.Stdout = nil
	return cmd.Run()
}

// appendHostsFile appends to the hosts file, escalating privileges if needed.
func appendHostsFile(hostsFile string, data []byte) error {
	f, err := os.OpenFile(hostsFile, os.O_APPEND|os.O_WRONLY, 0644)
	if err == nil {
		_, writeErr := f.Write(data)
		_ = f.Close()
		return writeErr
	}
	if runtime.GOOS == "windows" {
		return fmt.Errorf("permission denied: run as Administrator to modify %s", hostsFile)
	}
	cmd := exec.Command("sudo", "tee", "-a", hostsFile)
	cmd.Stdin = strings.NewReader(string(data))
	cmd.Stdout = nil
	return cmd.Run()
}

// ConfigureTalosctl sets talosctl endpoints and nodes in the cluster-local
// talosconfig, then merges it into ~/.talos/config so that bare `talosctl`
// commands work without --talosconfig or --endpoints/--nodes flags.
func (app *App) ConfigureTalosctl(deployed *types.ClusterState) {
	cfg := app.Cfg
	talosConfigPath := filepath.Join(cfg.SecretsDir, "talosconfig")
	talosEnv := "TALOSCONFIG=" + talosConfigPath

	// Set endpoint to HAProxy IP (stable VIP, always reachable)
	endpointArgs := []string{"config", "endpoint", cfg.HAProxyIP.String()}
	output, err := app.execTalosctlAudited(endpointArgs, talosEnv)
	if err != nil {
		app.Logger.Warn("failed to set talosctl endpoint", zap.Error(err), zap.String("output", string(output)))
	}

	// Set nodes to all node IPs (CPs first, then workers)
	var nodeIPs []string
	for _, cp := range deployed.ControlPlanes {
		if cp.IP != nil {
			nodeIPs = append(nodeIPs, cp.IP.String())
		}
	}
	for _, w := range deployed.Workers {
		if w.IP != nil {
			nodeIPs = append(nodeIPs, w.IP.String())
		}
	}
	if len(nodeIPs) > 0 {
		nodeArgs := append([]string{"config", "node"}, nodeIPs...)
		output, err := app.execTalosctlAudited(nodeArgs, talosEnv)
		if err != nil {
			app.Logger.Warn("failed to set talosctl nodes", zap.Error(err), zap.String("output", string(output)))
		}
	}

	// Merge cluster talosconfig into the user's default ~/.talos/config
	mergeArgs := []string{"config", "merge", talosConfigPath}
	output, err = app.execTalosctlAudited(mergeArgs, "")
	if err != nil {
		// Non-fatal: cluster-local config still works with --talosconfig flag
		app.Logger.Warn("failed to merge talosconfig into default config",
			zap.String("source", talosConfigPath),
			zap.Error(err),
			zap.String("output", string(output)))
	} else {
		app.Logger.Info("talosconfig merged into default config",
			zap.String("context", cfg.ClusterName),
			zap.Int("nodes", len(nodeIPs)))
	}
}

// TalosctlRunner returns a runner that invokes talosctl through the audited
// path, so a cluster mutation is recorded in the session audit log the same way
// every other talosctl call is.
func (app *App) TalosctlRunner() func([]string) ([]byte, error) {
	return func(args []string) ([]byte, error) {
		return app.execTalosctlAudited(args, "")
	}
}

// execTalosctlAudited runs a talosctl command with audit logging if available
func (app *App) execTalosctlAudited(args []string, envExtra string) ([]byte, error) {
	if app.Session != nil && app.Session.AuditLog != nil {
		ac := app.Session.AuditLog.Command("talosctl", args...)
		ac.Env = append(os.Environ(), envExtra)
		return ac.CombinedOutput()
	}
	cmd := exec.Command("talosctl", args...)
	cmd.Env = append(os.Environ(), envExtra)
	return cmd.CombinedOutput()
}

// SweepStaleNodes deletes the Kubernetes node objects that are left over from
// machines that no longer exist. An address says nothing about that, as DHCP
// moves them, so a node goes only if it is NotReady, not cordoned, listed at no
// recorded address and proved to be none of the cluster's VMs. In doubt it stays.
func (app *App) SweepStaleNodes(
	ctx context.Context,
	k8sClient *kubectl.Client,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
) (int, error) {
	nodes, err := k8sClient.GetParsedNodes(ctx)
	if err != nil {
		return 0, fmt.Errorf("get parsed nodes: %w", err)
	}

	recorded := make(map[string]bool)
	for _, address := range recordedAddresses(deployed) {
		recorded[address.String()] = true
	}
	keep := func(node kubectl.KubeNode, why string) {
		_, _ = fmt.Fprintf(app.Session.Console, "Kept node %s (%s, %s): %s. If its machine is gone for good: "+
			"kubectl --context %s delete node %s\n", node.Name, node.IP, node.Status, why, app.Cfg.ClusterName, node.Name)
	}

	var candidates []kubectl.KubeNode
	for _, node := range nodes {
		switch {
		case strings.HasPrefix(node.Status, "Ready") || recorded[node.IP]:
		case node.Status != "NotReady":
			keep(node, "it is cordoned or in another state than NotReady")
		default:
			candidates = append(candidates, node)
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	machines, uuids, doubt := app.clusterMachines(ctx, k8sClient, desired, deployed)
	var deleted int
	var errs []string
	for _, node := range candidates {
		uuid := strings.ToLower(uuids[node.Name])
		switch {
		case doubt != nil:
			keep(node, doubt.Error())
			continue
		case uuid == "":
			keep(node, "it reports no system UUID")
			continue
		}
		if vmid, ok := machines[uuid]; ok {
			keep(node, fmt.Sprintf("it is VMID %d", vmid))
			continue
		}

		if app.Cfg.DryRun {
			_, _ = fmt.Fprintf(app.Session.Console, "Would delete stale node %s (%s)\n", node.Name, node.IP)
			deleted++
			continue
		}

		app.Logger.Info("deleting stale node",
			zap.String("node", node.Name),
			zap.String("ip", node.IP),
			zap.String("status", node.Status))
		if err := k8sClient.DeleteNode(ctx, node.Name); err != nil {
			app.Logger.Warn("failed to delete stale node",
				zap.String("node", node.Name),
				zap.Error(err))
			errs = append(errs, fmt.Sprintf("%s: %v", node.Name, err))
		} else {
			deleted++
		}
	}

	if len(errs) > 0 {
		return deleted, fmt.Errorf("failed to delete %d stale node(s): %s", len(errs), strings.Join(errs, "; "))
	}
	return deleted, nil
}

// clusterMachines maps the system UUID of every VM the record or the tfvars name
// to its VMID, and every node to the UUID it reports. An error means that no
// node can be proved to be none of them.
func (app *App) clusterMachines(
	ctx context.Context,
	k8sClient *kubectl.Client,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
) (map[string]types.VMID, map[string]string, error) {
	vmids := slices.Collect(maps.Keys(desired))
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		vmids = append(vmids, node.VMID)
	}
	slices.Sort(vmids)

	machines := make(map[string]types.VMID)
	for _, vmid := range slices.Compact(vmids) {
		uuid, exists, _, err := app.proxmoxAPI().VMUUID(ctx, int(vmid))
		if err != nil {
			return nil, nil, fmt.Errorf("VMID %d could not be read from Proxmox (%w)", vmid, err)
		}
		if exists {
			machines[strings.ToLower(uuid)] = vmid
		}
	}
	// Not one of them existing points at the wrong Proxmox rather than at a
	// cluster without machines.
	if len(machines) == 0 {
		return nil, nil, errors.New("the Proxmox cluster has none of these VMs")
	}
	uuids, err := k8sClient.NodeSystemUUIDs(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("the system UUIDs of the nodes could not be read (%w)", err)
	}
	return machines, uuids, nil
}

// VerifyCluster performs post-reconciliation health checks
func (app *App) VerifyCluster(ctx context.Context, talosClient *talos.Client, k8sClient *kubectl.Client, deployed *types.ClusterState) {
	app.Logger.Info("verifying cluster health")

	var k8sHealthy bool

	// Check Kubernetes API
	info, err := k8sClient.ClusterInfo(ctx)
	if err != nil {
		app.Logger.Warn("cluster-info check failed", zap.Error(err))
	} else {
		app.Logger.Info("kubernetes API accessible", zap.String("info", strings.TrimSpace(info)))
		k8sHealthy = true
	}

	// List nodes
	nodes, err := k8sClient.GetNodes(ctx)
	if err != nil {
		app.Logger.Warn("failed to get nodes", zap.Error(err))
	} else {
		app.Logger.Info("cluster nodes:\n" + nodes)
	}

	// Check etcd health
	var etcdHealthy bool
	if len(deployed.ControlPlanes) > 0 {
		members, err := talosClient.GetEtcdMembers(ctx, deployed.ControlPlanes[0].IP)
		if err != nil {
			app.Logger.Warn("failed to get etcd members", zap.Error(err))
		} else {
			app.Logger.Info("etcd members healthy", zap.Int("count", len(members)))
			etcdHealthy = true
		}
	}

	// Print summary using box - banner reflects actual health
	var w io.Writer = os.Stdout
	if app.Session != nil {
		w = app.Session.Console
	}
	box := logging.NewBox(w, app.Cfg.NoColor)

	if k8sHealthy && etcdHealthy {
		box.Header("BOOTSTRAP SUCCESSFUL")
	} else if etcdHealthy {
		box.Header("BOOTSTRAP PARTIAL - K8s API not yet reachable")
	} else {
		box.Header("BOOTSTRAP INCOMPLETE - cluster not healthy")
	}

	box.Row("Cluster", deployed.ClusterName)
	box.Row("Endpoint", app.Cfg.ControlPlaneEndpoint)
	box.Row("Control Planes", fmt.Sprintf("%d", len(deployed.ControlPlanes)))
	for _, cp := range deployed.ControlPlanes {
		box.Item("•", fmt.Sprintf("VMID %d: %s", cp.VMID, cp.IP))
	}
	box.Row("Workers", fmt.Sprintf("%d", len(deployed.Workers)))
	for _, w := range deployed.Workers {
		box.Item("•", fmt.Sprintf("VMID %d: %s", w.VMID, w.IP))
	}

	if !k8sHealthy {
		box.Section("Next Steps")
		box.Item("!", "K8s API may need more time - retry with 'talops reconcile'")
	} else {
		box.Section("Quick Start")
		box.Item("$", "kubectl get nodes")
		box.Item("$", "talosctl dashboard")
		box.Item("$", "talosctl etcd members")
	}
	box.Footer()
}
