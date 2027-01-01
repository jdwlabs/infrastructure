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

// destroyProgress is how far a confirmed destroy of the Talos VMs got.
type destroyProgress struct {
	vms []stateVM
	// drained holds the Kubernetes nodes the run set out to drain, by VMID.
	drained map[types.VMID]string
	// poweredOff and applying: VMs were told to stop; Terraform was started.
	poweredOff, applying bool
}

// printDestroyRecovery is what to do after a destroy stops. It speaks only of
// what the run had got to.
func (app *App) printDestroyRecovery(at destroyProgress, opts destroyOptions) {
	drained := len(at.drained) > 0
	if len(at.vms) == 0 || (!drained && !at.poweredOff && !at.applying) {
		return
	}
	w := app.Session.Console
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }

	line("\nHOW TO RECOVER")
	switch {
	case at.applying:
		state := "VMs may be powered off"
		if drained {
			state = "Nodes may be cordoned, VMs may be powered off"
		}
		line("%s, and Terraform may have destroyed some of them. The bootstrap record is unchanged.", state)
	case at.poweredOff:
		line("VMs may be powered off. Nothing was destroyed, and the bootstrap record is unchanged.")
	default:
		line("Nodes may be cordoned. No VM was powered off or destroyed.")
	}

	if at.applying || at.poweredOff {
		line("\nVMs:")
		for _, vm := range at.vms {
			name := vm.name
			if node := at.drained[types.VMID(vm.id)]; node != "" {
				name += ", Kubernetes node " + node
			}
			line("  VMID %d on %s (%s)", vm.id, vm.node, strings.TrimPrefix(name, ", "))
		}
		line("\nTo keep the cluster, see which VMs still exist and start those:")
		for _, vm := range at.vms {
			line("  %s", app.qmCommand("status", vm))
			line("  %s", app.qmCommand("start", vm))
		}
	}
	if drained {
		app.printUncordon(w, sortedNodeNames(at.drained))
	}

	command := opts.again
	if opts.allowUnrecorded {
		command += " --destroy-unrecorded-vms"
	}
	switch {
	case !at.applying && !at.poweredOff:
		line("\nTo finish the teardown instead, run it again:")
		line("  %s", command)
		line("If a drain fails again, --allow-failed-drain goes on past it and --skip-drain drains nothing.")
		return
	case opts.drains:
		// Nodes whose VMs are off or gone cannot be drained.
		command += " --skip-drain"
		line("\nTo finish the teardown instead (a destroyed VM cannot be started again):")
	default:
		line("\nTo finish the destroy instead (a destroyed VM cannot be started again):")
	}
	line("  %s", command)
	if at.applying {
		line("\nIf every VM above is confirmed gone but a cluster is still recorded:")
		line("  talops down --clear-record")
	}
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

// touchedNode is a node a removal has drained or changed.
type touchedNode struct {
	vmid types.VMID
	ip   net.IP
	name string
	// What has happened to it, in the order a removal goes. saved means the
	// record no longer lists it.
	outOfEtcd, deleted, reset, saved bool
}

// taken reports whether more than a drain has happened to the node.
func (n touchedNode) taken() bool { return n.outOfEtcd || n.deleted || n.reset || n.saved }

// touch returns the entry of a node a removal is changing.
func (app *App) touch(vmid types.VMID, ip net.IP) *touchedNode {
	for i := range app.touched {
		if app.touched[i].vmid == vmid {
			return &app.touched[i]
		}
	}
	app.touched = append(app.touched, touchedNode{vmid: vmid, ip: ip})
	return &app.touched[len(app.touched)-1]
}

// printRemovalRecovery is what to do after a run stops once it has drained or
// changed nodes it was removing. again is the command that finishes the removal.
func (app *App) printRemovalRecovery(again string) {
	if len(app.touched) == 0 {
		return
	}
	w := app.Session.Console
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	describe := func(node touchedNode, facts ...string) {
		who := node.ip.String()
		if node.name != "" {
			who += ", Kubernetes node " + node.name
		}
		line("  VMID %d (%s)%s", node.vmid, who, strings.Join(facts, ""))
	}

	var cordoned, reset, notReset []touchedNode
	for _, node := range app.touched {
		switch {
		case !node.taken():
			cordoned = append(cordoned, node)
		case node.reset:
			reset = append(reset, node)
		default:
			notReset = append(notReset, node)
		}
	}
	facts := func(node touchedNode) []string {
		var facts []string
		if node.outOfEtcd {
			facts = append(facts, ", out of etcd")
		}
		switch {
		case node.deleted:
			facts = append(facts, ", deleted from Kubernetes")
		case node.name != "":
			facts = append(facts, ", still listed in Kubernetes")
		}
		if node.saved {
			return append(facts, ", dropped from the record")
		}
		return append(facts, ", still in the record")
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
	if len(reset)+len(notReset) == 0 {
		return
	}
	for _, group := range []struct {
		title string
		nodes []touchedNode
	}{{"Already reset and taken out of the cluster:", reset}, {"Taken out of the cluster but NOT reset:", notReset}} {
		if len(group.nodes) == 0 {
			continue
		}
		line("\n%s", group.title)
		for _, node := range group.nodes {
			describe(node, facts(node)...)
		}
	}

	// `up` and `infra deploy` have yet to delete the VMs; `reconcile` is done with a node once the
	// record has dropped it.
	unfinished := again != "talops reconcile" || slices.ContainsFunc(app.touched, func(n touchedNode) bool {
		return n.taken() && !n.saved
	})
	if unfinished {
		line("\nFinish the removal first:")
		line("  %s", again)
		// A node the record still lists is not added again by any command.
		line("A node can only be added again once its removal is finished and the record no longer lists it.")
	} else {
		line("\nThese removals are finished. To do what the run had left, run:")
		line("  %s", again)
	}
	if len(reset) > 0 {
		line("\nTo have a reset node back then: put it in the tfvars, start its VM if it is off, and reconcile." +
			"\nA VM Terraform has destroyed by then needs `talops up`.")
		for _, node := range reset {
			line("  qm start %d    (on the Proxmox host that has it)", node.vmid)
		}
		line("  talops reconcile")
	}
	if len(notReset) > 0 {
		line("\nA node that was NOT reset still holds its configuration, and a control plane its old etcd data," +
			"\nso it cannot be added again as it is. Keep its VM off:")
		for _, node := range notReset {
			line("  qm stop %d    (on the Proxmox host that has it)", node.vmid)
		}
		line("To use it again, have the VM recreated: with it out of the tfvars `talops up` destroys it, and once" +
			"\nit is back in the tfvars `talops up` creates and configures it.")
	}
}
