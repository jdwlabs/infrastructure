package app

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"go.uber.org/zap"
)

// cordonedNodes names the recorded nodes that take no pods, as a run that
// stopped part way leaves them. Those in leaving are on their way out.
func cordonedNodes(listed []kubectl.KubeNode, deployed *types.ClusterState, leaving []types.VMID) []string {
	var names []string
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		if slices.Contains(leaving, node.VMID) {
			continue
		}
		for _, k := range listed {
			if node.IP != nil && net.ParseIP(k.IP).Equal(node.IP) && strings.Contains(k.Status, "SchedulingDisabled") {
				names = append(names, k.Name)
			}
		}
	}
	return names
}

// cordonedWarning says which nodes are cordoned and how to let them back.
func (app *App) cordonedWarning(names []string) string {
	commands := make([]string, len(names))
	for i, name := range names {
		commands[i] = fmt.Sprintf("`kubectl --context %s uncordon %s`", app.Cfg.ClusterName, name)
	}
	return fmt.Sprintf("cordoned node(s) %s, as a run that stopped part way leaves them. Find out why, and once "+
		"each is healthy: %s", strings.Join(names, ", "), strings.Join(commands, ", "))
}

// warn puts a line on the console, whatever the log level.
func (app *App) warn(message string) {
	if app.Session == nil {
		app.Logger.Warn(message)
		return
	}
	_, _ = fmt.Fprintf(app.Session.Console, "\nWARNING: %s\n", message)
}

func (app *App) warnCordoned(ctx context.Context, k8sClient *kubectl.Client, deployed *types.ClusterState) {
	listed, err := k8sClient.GetParsedNodes(ctx)
	if err != nil {
		app.Logger.Warn("could not look for cordoned nodes", zap.Error(err))
		return
	}
	if names := cordonedNodes(listed, deployed, nil); len(names) > 0 {
		app.warn(app.cordonedWarning(names))
	}
}
