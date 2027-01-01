package app

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

// qmCommand is how to run `qm <verb>` for a VM on the Proxmox host that has it.
func (app *App) qmCommand(verb string, vm stateVM) string {
	if ip, ok := app.Cfg.ProxmoxNodeIPs[vm.node]; ok {
		return fmt.Sprintf("ssh %s@%s qm %s %d", app.Cfg.ProxmoxSSHUser, ip, verb, vm.id)
	}
	return fmt.Sprintf("qm %s %d    (on Proxmox host %s)", verb, vm.id, vm.node)
}

// printDestroyRecovery is what to do after a destroy of the Talos VMs stops once
// nodes may be drained or VMs powered off. nodeNames holds the Kubernetes nodes
// the run drained, by VMID; drained is false when it drained none.
func (app *App) printDestroyRecovery(vms []stateVM, drained bool, nodeNames map[types.VMID]string) {
	if len(vms) == 0 {
		return
	}
	w := app.Session.Console
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }

	line("\nHOW TO RECOVER")
	state := "VMs may be powered off"
	if drained {
		state = "Nodes may be cordoned, VMs may be powered off"
	}
	line("%s, and Terraform may have destroyed some of them. The bootstrap record is unchanged.", state)
	line("\nVMs:")
	for _, vm := range vms {
		name := vm.name
		if node := nodeNames[types.VMID(vm.id)]; node != "" {
			name += ", Kubernetes node " + node
		}
		line("  VMID %d on %s (%s)", vm.id, vm.node, strings.TrimPrefix(name, ", "))
	}

	line("\nTo keep the cluster, see which VMs still exist and start those:")
	for _, vm := range vms {
		line("  %s", app.qmCommand("status", vm))
		line("  %s", app.qmCommand("start", vm))
	}
	if drained {
		app.printUncordon(w, sortedNodeNames(nodeNames))
	}
	line("\nTo finish the teardown instead (a destroyed VM cannot be started again):")
	line("  talops down --skip-drain")
	line("\nIf every VM above is confirmed gone but a cluster is still recorded:")
	line("  talops down --clear-record")
}

// printUncordon says how to let drained nodes take work again. Without a name
// the operator has to look one up.
func (app *App) printUncordon(w io.Writer, nodes []string) {
	_, _ = fmt.Fprintln(w, "\nOnce the nodes are Ready, let them take work again:")
	if len(nodes) == 0 {
		_, _ = fmt.Fprintf(w, "  kubectl --context %s get nodes    (SchedulingDisabled marks a cordoned one)\n", app.Cfg.ClusterName)
		nodes = []string{"<node>"}
	}
	for _, node := range nodes {
		_, _ = fmt.Fprintf(w, "  kubectl --context %s uncordon %s\n", app.Cfg.ClusterName, node)
	}
}

func sortedNodeNames(nodeNames map[types.VMID]string) []string {
	var names []string
	for _, name := range nodeNames {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
