package app

import (
	"fmt"
	"io"
	"net"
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

// touchedNode is a node a removal has drained or taken out of the cluster.
type touchedNode struct {
	vmid types.VMID
	ip   net.IP
	name string
	// left: taken out of the cluster, whether or not its machine was reset.
	left, reset bool
}

// noteTouched records that a removal changed a node, for the recovery steps.
func (app *App) noteTouched(node touchedNode) {
	for i := range app.touched {
		if app.touched[i].vmid == node.vmid {
			app.touched[i] = node
			return
		}
	}
	app.touched = append(app.touched, node)
}

// printRemovalRecovery is what to do after a run stops once it has drained or
// reset nodes it was removing. again is the command that finishes the removal.
func (app *App) printRemovalRecovery(again string) {
	if len(app.touched) == 0 {
		return
	}
	w := app.Session.Console
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	describe := func(node touchedNode) {
		if node.name == "" {
			line("  VMID %d (%s)", node.vmid, node.ip)
			return
		}
		line("  VMID %d (%s, Kubernetes node %s)", node.vmid, node.ip, node.name)
	}

	var cordoned, gone []touchedNode
	for _, node := range app.touched {
		if node.left {
			gone = append(gone, node)
		} else {
			cordoned = append(cordoned, node)
		}
	}

	line("\nHOW TO RECOVER")
	if len(cordoned) > 0 {
		line("\nNot removed, but possibly left cordoned:")
		var names []string
		for _, node := range cordoned {
			describe(node)
			names = append(names, node.name)
		}
		app.printUncordon(w, names)
	}
	if len(gone) > 0 {
		// A machine that did not answer, or refused, still holds its configuration.
		for _, group := range []struct {
			title string
			reset bool
		}{{"Already reset and taken out of the cluster:", true}, {"Taken out of the cluster but NOT reset:", false}} {
			nodes := slices.DeleteFunc(slices.Clone(gone), func(n touchedNode) bool { return n.reset != group.reset })
			if len(nodes) == 0 {
				continue
			}
			line("\n%s", group.title)
			for _, node := range nodes {
				describe(node)
			}
		}
		line("\nTo finish the removal, run:")
		line("  %s", again)
		line("\nTo take one back instead, keep it in the tfvars, start its VM if it is off, and reconcile." +
			"\nA VM Terraform already destroyed needs `talops up`.")
		for _, node := range gone {
			line("  qm start %d    (on the Proxmox host that has it)", node.vmid)
		}
		line("  talops reconcile")
	}
}
