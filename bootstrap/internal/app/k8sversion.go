package app

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

// configuresNodes reports a plan that sends a config to some node.
func configuresNodes(plan *types.ReconcilePlan) bool {
	return len(plan.UpdateConfigs)+len(plan.AddControlPlanes)+len(plan.AddWorkers) > 0
}

// checkKubernetesVersion refuses to send configs while the Kubernetes version
// they would be rendered with is not what the cluster runs, which would upgrade
// or downgrade it node by node. The API servers count as much as the kubelets:
// an upgrade stopped part way has moved them first. A cluster that cannot be
// asked is refused too.
func (app *App) checkKubernetesVersion(
	ctx context.Context,
	k8sClient *kubectl.Client,
	deployed *types.ClusterState,
	plan *types.ReconcilePlan,
) error {
	wanted := "v" + strings.TrimPrefix(app.Cfg.KubernetesVersion, "v")
	unread := func(err error) error {
		return fmt.Errorf("the Kubernetes version the cluster runs could not be read, so it cannot be compared with "+
			"kubernetes_version %s and no config was sent. To repair one node meanwhile, check what its file in "+
			"clusters/%s/nodes changes with `talosctl -n <address> apply-config --file <file> --dry-run`, then send "+
			"it without --dry-run: %w", wanted, app.Cfg.ClusterName, err)
	}

	listed, err := k8sClient.GetParsedNodes(ctx)
	if err != nil {
		return unread(err)
	}
	var staying, going []net.IP
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		if slices.Contains(plan.RemoveControlPlanes, node.VMID) || slices.Contains(plan.RemoveWorkers, node.VMID) {
			going = append(going, node.IP)
		} else {
			staying = append(staying, node.IP)
		}
	}
	// API server pods are named after their node.
	leaving := make(map[string]bool)
	for _, node := range listed {
		if slices.ContainsFunc(going, func(ip net.IP) bool { return ip.String() == node.IP }) {
			leaving["kube-apiserver-"+node.Name] = true
		}
	}
	var others []string
	for _, node := range listed {
		if node.Version != wanted && slices.ContainsFunc(staying, func(ip net.IP) bool { return ip.String() == node.IP }) {
			others = append(others, fmt.Sprintf("kubelet of %s runs %s", node.Name, node.Version))
		}
	}
	if len(deployed.ControlPlanes) > 0 {
		servers, err := k8sClient.APIServerVersions(ctx)
		if err == nil && len(servers) == 0 {
			err = fmt.Errorf("no kube-apiserver pod is listed")
		}
		if err != nil {
			return unread(err)
		}
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			if servers[name] != wanted && !leaving[name] {
				others = append(others, fmt.Sprintf("%s runs %s", name, servers[name]))
			}
		}
	}
	if len(others) == 0 {
		return nil
	}
	return fmt.Errorf("kubernetes_version is %s, but %s. A config sent now would change Kubernetes outside "+
		"`talops upgrade-k8s`, so none was sent. Set kubernetes_version in the tfvars to what the cluster runs. "+
		"To move to another version, or to finish an upgrade that stopped part way, run "+
		"`talops upgrade-k8s --to <version> --node <control plane address> --apply` first and then set it", wanted, strings.Join(others, ", "))
}
