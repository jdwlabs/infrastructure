package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

const (
	cp0Address     = `proxmox_virtual_environment_vm.controlplane["cp-0"]`
	cp1Address     = `proxmox_virtual_environment_vm.controlplane["cp-1"]`
	cp2Address     = `proxmox_virtual_environment_vm.controlplane["cp-2"]`
	worker0Address = `proxmox_virtual_environment_vm.worker["worker-0"]`
	worker1Address = `proxmox_virtual_environment_vm.worker["worker-1"]`
	devVMAddress   = `proxmox_virtual_environment_vm.dev_vm`
	haproxyAddress = `proxmox_virtual_environment_vm.haproxy["haproxy-1"]`
)

// fakeTerraform records its arguments and answers from files in its own
// directory. A plan writes its -out file only when it is accepted, as the real
// binary does, and applying a destroy leaves state-after behind.
const fakeTerraform = `#!/bin/sh
here=$(dirname "$0")
echo "terraform $*" >> "$here/calls"
refuse_if_told() {
	if [ "$(cat "$here/plan-exit")" = 1 ]; then
		echo "Error: Instance cannot be destroyed" >&2
		exit 1
	fi
}
case "$1" in
state)
	[ "$2" = list ] || exit 0
	[ -e "$here/state-unreadable" ] && exit 1
	cat "$here/state-list"
	;;
plan)
	refuse_if_told
	for arg in "$@"; do
		case "$arg" in -out=*) : > "${arg#-out=}" ;; esac
	done
	exit "$(cat "$here/plan-exit")"
	;;
show)
	if [ -z "$3" ]; then cat "$here/state.json"; exit 0; fi
	[ -e "$here/plan-unreadable" ] && exit 1
	cat "$here/plan.json"
	;;
version) echo '{"terraform_version":"1.17.3"}' ;;
apply | destroy)
	refuse_if_told
	if [ -e "$here/apply-seconds" ]; then sleep "$(cat "$here/apply-seconds")"; fi
	if [ "$1" = apply ] && [ -e "$here/apply-fails" ]; then echo "Error: Saved plan is stale" >&2; exit 1; fi
	if [ -e "$here/state-after" ]; then cp "$here/state-after" "$here/state-list"; fi
	if [ -e "$here/lose-state-after" ]; then : > "$here/state-unreadable"; fi
	;;
esac
`

const fakeKubectl = `#!/bin/sh
here=$(dirname "$0")
echo "kubectl $*" >> "$here/calls"
case "$*" in
*kube-apiserver*)
	if [ -f "$here/apiservers" ]; then cat "$here/apiservers"; exit; fi
	echo "kube-apiserver-cp-0 registry.k8s.io/kube-apiserver:v1.36.0"
	;;
*bootID*)
	for n in cp-0 cp-1 cp-2 cp-3 cp-4 worker-0 worker-1; do echo "$n $(cat "$here/boot-$n" 2>/dev/null || echo first)"; done
	;;
*volumes.longhorn.io*)
	if [ -f "$here/volumes" ]; then cat "$here/volumes"; fi
	;;
*systemUUID*)
	for n in cp-0 cp-1 cp-2 cp-3 cp-4 worker-0 worker-1; do echo "$n uuid-$n"; done
	;;
*"get nodes"*)
	if [ -f "$here/nodes" ]; then cat "$here/nodes"; exit; fi
	echo "cp-0 Ready control-plane 1d v1.36.0 127.0.0.10 <none> Talos"
	echo "cp-1 Ready control-plane 1d v1.36.0 127.0.0.11 <none> Talos"
	echo "cp-2 Ready control-plane 1d v1.36.0 127.0.0.12 <none> Talos"
	echo "cp-3 Ready control-plane 1d v1.36.0 127.0.0.13 <none> Talos"
	echo "cp-4 Ready control-plane 1d v1.36.0 127.0.0.14 <none> Talos"
	echo "worker-0 Ready <none> 1d v1.36.0 127.0.0.20 <none> Talos"
	echo "worker-1 Ready <none> 1d v1.36.0 127.0.0.21 <none> Talos"
	;;
esac
`

const fakeTalosctl = `#!/bin/sh
echo "talosctl $*" >> "$(dirname "$0")/calls"
`

// fakeTalos answers for the Talos API and records what was done to nodes
// alongside the other stand-ins' calls.
type fakeTalos struct {
	calls                                  string
	membersErr, memberErr, removeMemberErr error
	members                                []talos.EtcdMember
	dead                                   string
	// machines overrides the system UUID at an address; "" answers nothing.
	machines map[string]string
	// uuidErr fails the system UUID of a machine that otherwise answers.
	uuidErr error
	// hung answers no question before the caller gives up.
	hung string
	// silent holds addresses whose etcd does not answer for itself.
	silent []string
	// answersAs overrides the member an address says it is.
	answersAs map[string]uint64
	// resetErr fails every reset.
	resetErr error
	// removalsBeforeErr is how many removals succeed before removeMemberErr.
	removalsBeforeErr int

	// reboots names the addresses whose new config takes a reboot, and stuck
	// those that never report the new boot.
	reboots, stuck []string
	// unready says which addresses Talos calls not ready.
	unready func(address string) bool
	// alarms is what etcd reports at an address.
	alarms map[string]string
	// bootstrapErr fails starting etcd, and etcdWaitErr the wait for it.
	bootstrapErr, etcdWaitErr error
	// applyErr fails every config sent to a running node.
	applyErr error
	// afterDryRun runs once a node has been asked what a config takes.
	afterDryRun func()
	// movesAfterSend has another machine take the address once a blank one has
	// been sent its config, which the next attempt then finds.
	movesAfterSend bool
}

func (f *fakeTalos) record(call string) {
	file, err := os.OpenFile(f.calls, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		panic(err)
	}
	defer func() { _ = file.Close() }()
	_, _ = fmt.Fprintln(file, call)
}

func (f *fakeTalos) GetEtcdMembers(ctx context.Context, endpoint net.IP) ([]talos.EtcdMember, error) {
	f.record("talos etcd-members")
	if f.hung == endpoint.String() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	// As the real client, nothing is asked once the caller has given up.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if endpoint.String() == f.dead {
		return nil, errors.New("connection refused")
	}
	return f.members, f.membersErr
}

// GetEtcdStatus answers for every address not named as dead or silent, as the
// member etcdMembers puts there.
func (f *fakeTalos) GetEtcdStatus(ctx context.Context, ip net.IP) (talos.EtcdStatus, error) {
	f.record("talos etcd-status " + ip.String())
	if f.hung == ip.String() {
		<-ctx.Done()
		return talos.EtcdStatus{}, ctx.Err()
	}
	if ip.String() == f.dead || slices.Contains(f.silent, ip.String()) {
		return talos.EtcdStatus{}, errors.New("connection refused")
	}
	id := memberID(ip)
	if other, ok := f.answersAs[ip.String()]; ok {
		id = other
	}
	status := talos.EtcdStatus{MemberID: id, Leader: 1}
	if alarm := f.alarms[ip.String()]; alarm != "" {
		status.Errors = []string{alarm}
	}
	return status, nil
}

// memberID is the etcd member ID of the control plane at ip.
func memberID(ip net.IP) uint64 {
	return uint64(ip.To4()[3])
}

// etcdMembers is one member per address.
func etcdMembers(ips ...string) []talos.EtcdMember {
	members := make([]talos.EtcdMember, len(ips))
	for i, ip := range ips {
		members[i] = talos.EtcdMember{ID: memberID(net.ParseIP(ip)), Hostname: ip}
	}
	return members
}

func (f *fakeTalos) GetEtcdMemberIDByIP(_ context.Context, _, ip net.IP) (uint64, error) {
	return memberID(ip), f.memberErr
}

func (f *fakeTalos) RemoveEtcdMember(_ context.Context, _ net.IP, id uint64) error {
	f.record("talos remove-etcd-member")
	if f.removalsBeforeErr > 0 {
		f.removalsBeforeErr--
	} else if f.removeMemberErr != nil {
		return f.removeMemberErr
	}
	f.members = slices.DeleteFunc(slices.Clone(f.members), func(m talos.EtcdMember) bool { return m.ID == id })
	return nil
}

func (f *fakeTalos) ResetNode(_ context.Context, ip net.IP, _ bool) error {
	f.record("talos reset " + ip.String())
	return f.resetErr
}

// machineNames is the VM behind each address and VMID of the test cluster.
var machineNames = map[string]string{
	"127.0.0.10": "cp-0", "127.0.0.11": "cp-1", "127.0.0.12": "cp-2", "127.0.0.13": "cp-3", "127.0.0.14": "cp-4",
	"127.0.0.20": "worker-0", "127.0.0.21": "worker-1",
	"200": "cp-0", "201": "cp-1", "202": "cp-2", "203": "cp-3", "204": "cp-4", "300": "worker-0", "301": "worker-1",
}

func (f *fakeTalos) SystemUUID(_ context.Context, ip net.IP) (string, error) {
	uuid, overridden := f.machines[ip.String()]
	switch {
	case f.uuidErr != nil:
		return "", f.uuidErr
	case overridden && uuid != "":
		return uuid, nil
	case overridden || ip.String() == f.dead:
		return "", errors.New("connection refused")
	}
	return "uuid-" + machineNames[ip.String()], nil
}

func (f *fakeTalos) NodeVersion(ctx context.Context, ip net.IP) (string, error) {
	if f.hung == ip.String() {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if uuid, overridden := f.machines[ip.String()]; (overridden && uuid == "") || ip.String() == f.dead {
		return "", errors.New("connection refused")
	}
	return "v1.14.4", nil
}

func (f *fakeTalos) MaintenanceSystemUUID(ctx context.Context, ip net.IP) (string, error) {
	f.record("talos maintenance-uuid " + ip.String())
	return f.SystemUUID(ctx, ip)
}

func (f *fakeTalos) ApplyConfig(_ context.Context, ip net.IP, _ string, _ bool) error {
	f.record("talos apply " + ip.String())
	return nil
}

func (f *fakeTalos) DryRunConfig(_ context.Context, ip net.IP, _ string) (bool, string, error) {
	f.record("talos dry-run " + ip.String())
	if f.afterDryRun != nil {
		f.afterDryRun()
	}
	return slices.Contains(f.reboots, ip.String()), "+  changed at " + ip.String(), nil
}

func (f *fakeTalos) ApplyRunningConfig(_ context.Context, ip net.IP, _ string, reboot bool) error {
	f.record(fmt.Sprintf("talos apply %s reboot=%v", ip, reboot))
	if f.applyErr == nil && reboot && !slices.Contains(f.stuck, ip.String()) {
		boot := filepath.Join(filepath.Dir(f.calls), "boot-"+machineNames[ip.String()])
		return os.WriteFile(boot, []byte("second"), 0600)
	}
	return f.applyErr
}

func (f *fakeTalos) MachineReady(_ context.Context, ip net.IP) error {
	if f.unready != nil && f.unready(ip.String()) {
		return errors.New("not ready")
	}
	return nil
}

func (f *fakeTalos) BootstrapEtcd(_ context.Context, ip net.IP) error {
	f.record("talos bootstrap " + ip.String())
	return f.bootstrapErr
}

func (f *fakeTalos) WaitForEtcdHealthy(context.Context, net.IP, time.Duration) error {
	return f.etcdWaitErr
}

// errApplied stops a run once the stand-in has taken a config.
var errApplied = errors.New("config taken by the stand-in")

// ApplyConfigWithRetry asks the proof as a machine in maintenance mode would be
// asked, and takes the config only if it passes.
func (f *fakeTalos) ApplyConfigWithRetry(ctx context.Context, ip net.IP, _ string, _ types.Role, _ int, proof talos.Proof) error {
	if err := proof(ctx, true); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.record("talos apply " + ip.String())
	if f.movesAfterSend {
		f.machines = map[string]string{ip.String(): "uuid-devbox"}
		return proof(ctx, true)
	}
	return errApplied
}

// fakeProxmox holds the VMs of the test cluster, but for those in gone.
type fakeProxmox struct {
	gone []int
	err  error
	// down names the Proxmox host of every VM as down.
	down string
}

func (f *fakeProxmox) VMUUID(_ context.Context, vmid int) (string, bool, string, error) {
	if f.err != nil || slices.Contains(f.gone, vmid) {
		return "", false, "", f.err
	}
	return "uuid-" + machineNames[strconv.Itoa(vmid)], true, f.down, nil
}

// liveCluster is a bootstrapped cluster of one control plane and two workers,
// with stand-ins for every binary that could reach it. worker-1 has left the
// tfvars, so `up` wants to remove it.
type liveCluster struct {
	app       *App
	console   *bytes.Buffer
	bin       string
	stateFile string
	talos     *fakeTalos
}

// quickGates runs the waits for a reconfigured node without sleeping.
func quickGates(t *testing.T) {
	t.Helper()
	timeout, poll, settle := nodeBackTimeout, nodeBackPoll, configSettle
	nodeBackTimeout, nodeBackPoll, configSettle = 500*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { nodeBackTimeout, nodeBackPoll, configSettle = timeout, poll, settle })
}

func newLiveCluster(t *testing.T) *liveCluster {
	t.Helper()
	quickGates(t)
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in binaries are shell scripts")
	}

	bin := t.TempDir()
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(content), mode))
	}
	write(filepath.Join(bin, "terraform"), fakeTerraform, 0755)
	write(filepath.Join(bin, "kubectl"), fakeKubectl, 0755)
	write(filepath.Join(bin, "talosctl"), fakeTalosctl, 0755)
	write(filepath.Join(bin, "calls"), "", 0644)
	write(filepath.Join(bin, "plan-exit"), "0", 0644)
	write(filepath.Join(bin, "state-list"), strings.Join([]string{
		cp0Address, worker0Address, worker1Address, devVMAddress, haproxyAddress,
	}, "\n")+"\n", 0644)
	write(filepath.Join(bin, "state-after"), devVMAddress+"\n"+haproxyAddress+"\n", 0644)
	write(filepath.Join(bin, "state.json"), stateShowJSON(t, cp0Address, worker0Address, worker1Address), 0644)
	write(filepath.Join(bin, "plan.json"), destroyPlanJSON(t, cp0Address, worker0Address, worker1Address), 0644)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Cluster state lives under the working directory.
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("KUBECONFIG", filepath.Join(root, "kubeconfig"))

	tfDir := filepath.Join(root, "terraform")
	tfvars := filepath.Join(tfDir, "terraform.tfvars")
	write(tfvars, `talos_control_configuration = [
  {
    node_name = "pve1"
    vm_name   = "cp-0"
    vmid      = 200
    cpu_cores = 4
    memory    = 8192
    disk_size = 50
  }
]
talos_worker_configuration = [
  {
    node_name = "pve1"
    vm_name   = "worker-0"
    vmid      = 300
    cpu_cores = 4
    memory    = 8192
    disk_size = 50
  }
]
`, 0644)

	secretsDir := filepath.Join(root, "clusters", "test", "secrets")
	write(filepath.Join(secretsDir, "talosconfig"), "context: test\ncontexts:\n  test:\n    endpoints: []\n", 0600)

	deployed, err := json.Marshal(types.ClusterState{
		ClusterName:        "test",
		BootstrapCompleted: true,
		FirstControlPlane:  200,
		ControlPlanes:      []types.NodeState{{VMID: 200, IP: net.ParseIP("127.0.0.10")}},
		Workers: []types.NodeState{
			{VMID: 300, IP: net.ParseIP("127.0.0.20")},
			{VMID: 301, IP: net.ParseIP("127.0.0.21")},
		},
	})
	require.NoError(t, err)
	stateFile := filepath.Join(root, "clusters", "test", "state", "bootstrap-state.json")
	write(stateFile, string(deployed), 0600)

	logger := zaptest.NewLogger(t)
	console := &bytes.Buffer{}
	talosAPI := &fakeTalos{calls: filepath.Join(bin, "calls"),
		members: etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12")}
	return &liveCluster{
		talos: talosAPI,
		app: &App{
			Cfg: &types.Config{
				ClusterName: "test",
				// What the stand-in nodes run.
				KubernetesVersion: "v1.36.0",
				TerraformDir:      tfDir,
				TerraformTFVars:   tfvars,
				SecretsDir:        secretsDir,
				AutoApprove:       true,
				NoColor:           true,
			},
			removalTalos: talosAPI,
			proxmox:      &fakeProxmox{},
			Logger:       logger,
			Session:      &logging.RunSession{Logger: logger, Console: console, ConsoleFile: io.Discard},
		},
		console:   console,
		bin:       bin,
		stateFile: stateFile,
	}
}

// destroyPlanJSON is what terraform show prints for a plan deleting addresses.
func destroyPlanJSON(t *testing.T, addresses ...string) string {
	t.Helper()
	plan := terraform.PlanOutput{}
	for _, address := range addresses {
		plan.ResourceChanges = append(plan.ResourceChanges, terraform.ResourceChange{
			Address: address,
			Change: terraform.Change{
				Actions: []string{"delete"},
				Before:  map[string]interface{}{"vm_id": vmIDs[address]},
			},
		})
	}
	data, err := json.Marshal(plan)
	require.NoError(t, err)
	return string(data)
}

var vmIDs = map[string]int{cp0Address: 200, cp1Address: 201, cp2Address: 202, worker0Address: 300, worker1Address: 301}

// stateShowJSON is what terraform show prints for a state holding the VMs.
func stateShowJSON(t *testing.T, addresses ...string) string {
	t.Helper()
	root := &terraform.RootModule{}
	for _, address := range addresses {
		root.Resources = append(root.Resources, terraform.StateResource{
			Address: address,
			Type:    "proxmox_virtual_environment_vm",
			Values:  map[string]interface{}{"vm_id": vmIDs[address], "node_name": "pve1"},
		})
	}
	data, err := json.Marshal(terraform.StateOutput{Values: &terraform.StateValues{RootModule: root}})
	require.NoError(t, err)
	return string(data)
}

// upPlanJSON is what terraform show prints for a deploy plan deleting addresses.
func upPlanJSON(t *testing.T, addresses ...string) string {
	t.Helper()
	plan := terraform.PlanOutput{}
	for _, address := range addresses {
		resourceType, _, _ := strings.Cut(address, ".")
		plan.ResourceChanges = append(plan.ResourceChanges, terraform.ResourceChange{
			Address: address,
			Type:    resourceType,
			Change: terraform.Change{
				Actions: []string{"delete"},
				Before:  map[string]interface{}{"vm_id": vmIDs[address]},
			},
		})
	}
	data, err := json.Marshal(plan)
	require.NoError(t, err)
	return string(data)
}

// planUp makes the next deploy plan delete addresses.
func (c *liveCluster) planUp(t *testing.T, addresses ...string) {
	t.Helper()
	c.set(t, "plan-exit", "2")
	c.set(t, "plan.json", upPlanJSON(t, addresses...))
}

// set overwrites one of the files the fake terraform answers from.
func (c *liveCluster) set(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, name), []byte(content), 0644))
}

func (c *liveCluster) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.bin, "calls"))
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (c *liveCluster) state(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(c.stateFile)
	require.NoError(t, err)
	return string(data)
}

// requireUntouched fails if anything but read-only commands ran, or if the
// record of which nodes are deployed changed. Identifying a node only lists
// them, so no other kubectl call means no drain or removal started.
func (c *liveCluster) requireUntouched(t *testing.T, stateBefore string) {
	t.Helper()
	for _, call := range c.calls(t) {
		if call == "kubectl --context test cluster-info" || call == "talos etcd-members" ||
			strings.HasPrefix(call, "kubectl --context test get nodes ") ||
			strings.HasPrefix(call, "talos etcd-status ") {
			continue
		}
		if call == "" {
			continue
		}
		fields := strings.Fields(call)
		require.Equal(t, "terraform", fields[0], "node tooling ran: %s", call)
		require.NotContains(t, []string{"apply", "destroy"}, fields[1], "terraform changed something: %s", call)
	}
	require.Equal(t, stateBefore, c.state(t), "deployed node state changed")
}

func firstCall(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(call string) bool { return strings.HasPrefix(call, prefix) })
}

func answerPrompts(t *testing.T, answers ...string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = io.WriteString(w, strings.Join(answers, "\n")+"\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	stdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = stdin
		_ = r.Close()
	})
}

func TestRunDown_RefusedPlanLeavesNodesUntouched(t *testing.T) {
	for _, force := range []bool{false, true} {
		for _, skipDrain := range []bool{false, true} {
			t.Run(map[bool]string{false: "plain", true: "force"}[force]+
				map[bool]string{false: "", true: " skip-drain"}[skipDrain], func(t *testing.T) {
				c := newLiveCluster(t)
				c.set(t, "plan-exit", "1")
				before := c.state(t)

				err := c.app.RunDown(context.Background(), skipDrain, force)

				require.ErrorContains(t, err, "Instance cannot be destroyed")
				c.requireUntouched(t, before)
			})
		}
	}
}

func TestRunDown_UnreadableStateLeavesNodesUntouched(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "force"}[force], func(t *testing.T) {
			c := newLiveCluster(t)
			c.set(t, "state-unreadable", "")
			before := c.state(t)

			err := c.app.RunDown(context.Background(), false, force)

			require.ErrorContains(t, err, "state list")
			c.requireUntouched(t, before)
		})
	}
}

func TestRunDown_DeclinedPlanLeavesNodesUntouched(t *testing.T) {
	c := newLiveCluster(t)
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "yes", "no")
	before := c.state(t)

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	require.NotEqual(t, -1, firstCall(c.calls(t), "terraform plan"), "the plan should have been offered")
	c.requireUntouched(t, before)
}

func TestRunDown_DryRunLeavesNodesUntouched(t *testing.T) {
	c := newLiveCluster(t)
	c.app.Cfg.DryRun = true
	before := c.state(t)

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	require.NotEqual(t, -1, firstCall(c.calls(t), "terraform plan"), "a dry run should still plan")
	c.requireUntouched(t, before)
}

func TestRunDown_AcceptedPlanDrainsThenDestroysOnlyTalosNodes(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "force"}[force], func(t *testing.T) {
			c := newLiveCluster(t)

			require.NoError(t, c.app.RunDown(context.Background(), false, force))

			calls := c.calls(t)
			plan := firstCall(calls, "terraform plan -destroy")
			drain := firstCall(calls, "kubectl --context test drain")
			apply := firstCall(calls, "terraform apply")
			require.NotEqual(t, -1, plan)
			require.NotEqual(t, -1, drain)
			require.NotEqual(t, -1, apply)
			assert.Less(t, plan, drain, "drained before the plan was accepted")
			assert.Less(t, drain, apply, "destroyed before the drain")

			var targets []string
			for _, arg := range strings.Fields(calls[plan]) {
				if target, ok := strings.CutPrefix(arg, "-target="); ok {
					targets = append(targets, target)
				}
			}
			assert.ElementsMatch(t, talosNodeTargets, targets)

			var after types.ClusterState
			require.NoError(t, json.Unmarshal([]byte(c.state(t)), &after))
			assert.False(t, after.BootstrapCompleted, "the next up must bootstrap afresh")
			assert.Empty(t, after.ControlPlanes)
			assert.Empty(t, after.Workers)
		})
	}
}

func TestRunDown_NodesLeftInStateKeepBootstrapState(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "state-after", worker0Address+"\n"+devVMAddress+"\n")
	before := c.state(t)

	err := c.app.RunDown(context.Background(), true, false)

	require.ErrorContains(t, err, "still in state")
	require.Equal(t, before, c.state(t))
}

func TestRunDown_NoTalosNodesInStateKeepsBootstrapRecord(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		for _, force := range []bool{false, true} {
			t.Run(map[bool]string{false: "plain", true: "force"}[force]+
				map[bool]string{false: "", true: " dry-run"}[dryRun], func(t *testing.T) {
				c := newLiveCluster(t)
				c.set(t, "state-list", devVMAddress+"\n")
				c.app.Cfg.DryRun = dryRun
				before := c.state(t)

				err := c.app.RunDown(context.Background(), false, force)

				require.ErrorContains(t, err, "bootstrap record still describes a cluster")
				c.requireUntouched(t, before)
			})
		}
	}
}

func TestRunDown_UnconfirmedDestroyKeepsBootstrapRecord(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "force"}[force], func(t *testing.T) {
			c := newLiveCluster(t)
			c.set(t, "lose-state-after", "")
			before := c.state(t)

			err := c.app.RunDown(context.Background(), true, force)

			require.ErrorContains(t, err, "could not be read")
			require.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
			require.Equal(t, before, c.state(t))
		})
	}
}

func TestRunDown_UnexpectedPlanLeavesNodesUntouched(t *testing.T) {
	const surprise = "proxmox_virtual_environment_file.surprise"
	tests := []struct {
		name    string
		arrange func(t *testing.T, c *liveCluster)
		wantErr string
	}{
		{
			name: "reaches beyond the Talos nodes",
			arrange: func(t *testing.T, c *liveCluster) {
				c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, worker0Address, worker1Address, surprise))
			},
			wantErr: surprise,
		},
		{
			name:    "cannot be read",
			arrange: func(t *testing.T, c *liveCluster) { c.set(t, "plan-unreadable", "") },
			wantErr: "read destroy plan",
		},
		{
			name:    "deletes nothing",
			arrange: func(t *testing.T, c *liveCluster) { c.set(t, "plan.json", destroyPlanJSON(t)) },
			wantErr: "deletes nothing",
		},
	}
	for _, tt := range tests {
		for _, force := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: "", true: " force"}[force], func(t *testing.T) {
				c := newLiveCluster(t)
				tt.arrange(t, c)
				before := c.state(t)

				err := c.app.RunDown(context.Background(), false, force)

				require.ErrorContains(t, err, tt.wantErr)
				c.requireUntouched(t, before)
			})
		}
	}
}

func TestRunDown_ShowsThePlanBeforeTheFinalQuestion(t *testing.T) {
	c := newLiveCluster(t)
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "yes", "no")

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	planned, _, asked := strings.Cut(c.console.String(), "to confirm:")
	require.True(t, asked, "the final question was never asked")
	_, planned, _ = strings.Cut(planned, "to plan it:")
	for _, want := range []string{
		cp0Address, worker0Address, worker1Address,
		`cluster "test"`, "etcd", "Longhorn", "etcd snapshot",
	} {
		assert.Contains(t, planned, want)
	}
	assert.NotContains(t, planned, devVMAddress)
}

func TestRunDown_DryRunAsksNothing(t *testing.T) {
	c := newLiveCluster(t)
	c.app.Cfg.AutoApprove = false
	c.app.Cfg.DryRun = true
	answerPrompts(t)
	before := c.state(t)

	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	assert.NotContains(t, c.console.String(), "Type ")
	assert.Contains(t, c.console.String(), worker1Address)
	c.requireUntouched(t, before)
}

func TestRunInfraDestroy_ListsThePlannedDeletions(t *testing.T) {
	const image = "proxmox_virtual_environment_download_file.image"
	c := newLiveCluster(t)
	c.app.Cfg.DryRun = true
	c.set(t, "plan.json", destroyPlanJSON(t, cp0Address, image))

	require.NoError(t, c.app.RunInfraDestroy(context.Background(), c.app.Cfg.TerraformDir, false, true))

	assert.Contains(t, c.console.String(), cp0Address)
	assert.Contains(t, c.console.String(), image)
	assert.Contains(t, c.console.String(), "kubectl drain")
}

func TestRunUp_RefusedPlanLeavesNodesUntouched(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "plan-exit", "1")
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "Instance cannot be destroyed")
	c.requireUntouched(t, before)
}

func TestRunUp_DeclinedPlanLeavesNodesUntouched(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "n")
	before := c.state(t)

	require.NoError(t, c.app.RunUp(context.Background(), false))

	require.NotEqual(t, -1, firstCall(c.calls(t), "terraform plan"), "the plan should have been offered")
	c.requireUntouched(t, before)
}

func TestRunUp_AcceptedPlanRemovesDepartingNodeBeforeApply(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)

	// The config stops short of what reconcile needs, so the run ends right
	// after the infrastructure step instead of looking for real machines.
	err := c.app.RunUp(context.Background(), false)
	require.ErrorContains(t, err, "configuration incomplete")

	calls := c.calls(t)
	plan := firstCall(calls, "terraform plan")
	drain := firstCall(calls, "kubectl --context test drain worker-1")
	apply := firstCall(calls, "terraform apply")
	require.NotEqual(t, -1, plan)
	require.NotEqual(t, -1, drain)
	require.NotEqual(t, -1, apply)
	assert.Less(t, plan, drain, "node removed before the plan was accepted")
	assert.Less(t, drain, apply, "VM destroyed before its node was removed")
	assert.Equal(t, -1, firstCall(calls, "kubectl --context test drain worker-0"))
	assert.Equal(t, -1, firstCall(calls, "kubectl --context test drain cp-0"))
}

// controlPlanes records the three control planes 200 to 202 and leaves only the
// first keep of them in the tfvars.
func (c *liveCluster) controlPlanes(t *testing.T, keep int) {
	t.Helper()
	var deployed types.ClusterState
	require.NoError(t, json.Unmarshal([]byte(c.state(t)), &deployed))
	deployed.ControlPlanes = []types.NodeState{
		{VMID: 200, IP: net.ParseIP("127.0.0.10")},
		{VMID: 201, IP: net.ParseIP("127.0.0.11")},
		{VMID: 202, IP: net.ParseIP("127.0.0.12")},
	}
	c.record(t, deployed)
	c.controlPlanesWanted(t, keep)
}

// controlPlanesWanted puts the first keep control planes in the tfvars.
func (c *liveCluster) controlPlanesWanted(t *testing.T, keep int) {
	t.Helper()
	var blocks []string
	for i := range keep {
		blocks = append(blocks, fmt.Sprintf("{\n node_name = \"pve1\"\n vm_name = \"cp-%d\"\n vmid = %d\n cpu_cores = 4\n memory = 8192\n disk_size = 50\n }", i, 200+i))
	}
	tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
	require.NoError(t, err)
	_, workers, ok := strings.Cut(string(tfvars), "talos_worker_configuration")
	require.True(t, ok)
	content := "talos_control_configuration = [" + strings.Join(blocks, ",\n") + "]\ntalos_worker_configuration" + workers
	require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars, []byte(content), 0644))
}

// requireNothingRemoved fails if any node was drained or reset, or terraform
// changed something.
func (c *liveCluster) requireNothingRemoved(t *testing.T) {
	t.Helper()
	for _, call := range c.calls(t) {
		for _, forbidden := range []string{"terraform apply", "terraform destroy", "talos reset", "talos remove-etcd-member"} {
			require.NotContains(t, call, forbidden)
		}
		require.NotContains(t, call, " drain ")
	}
}

func TestRunUp_FailedRemovalCheckStopsBeforeTheQuestion(t *testing.T) {
	allowSeveralVMs(t)
	tests := []struct {
		name    string
		arrange func(t *testing.T, c *liveCluster)
		wantErr string
	}{
		{
			name:    "quorum refused",
			arrange: func(_ *testing.T, c *liveCluster) { c.talos.members = etcdMembers("127.0.0.10", "127.0.0.12") },
			wantErr: "would violate etcd quorum",
		},
		{
			name: "no talosconfig",
			arrange: func(t *testing.T, c *liveCluster) {
				require.NoError(t, os.Remove(filepath.Join(c.app.Cfg.SecretsDir, "talosconfig")))
			},
			wantErr: "talosconfig",
		},
		{
			name: "unreadable talosconfig",
			arrange: func(t *testing.T, c *liveCluster) {
				require.NoError(t, os.WriteFile(filepath.Join(c.app.Cfg.SecretsDir, "talosconfig"), []byte("{{"), 0600))
			},
			wantErr: "initialize talos client",
		},
		{
			name: "no kubeconfig",
			arrange: func(t *testing.T, c *liveCluster) {
				require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte("#!/bin/sh\nexit 1\n"), 0755))
			},
			wantErr: "kubeconfig refresh",
		},
	}
	for _, tt := range tests {
		for _, autoApprove := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: "", true: " auto-approve"}[autoApprove], func(t *testing.T) {
				c := newLiveCluster(t)
				c.planUp(t, cp2Address, worker1Address)
				c.controlPlanes(t, 2)
				tt.arrange(t, c)
				c.app.Cfg.AutoApprove = autoApprove
				answerPrompts(t, "y")
				before := c.state(t)

				err := c.app.RunUp(context.Background(), false)

				require.ErrorContains(t, err, tt.wantErr)
				assert.NotContains(t, c.console.String(), "Proceed with deployment", "asked about a plan that cannot run")
				c.requireNothingRemoved(t)
				assert.Equal(t, before, c.state(t))
			})
		}
	}
}

func TestRunUp_FailedEtcdRemovalStopsBeforeApply(t *testing.T) {
	allowSeveralVMs(t)
	for name, arrange := range map[string]func(*fakeTalos){
		"member lookup": func(f *fakeTalos) { f.memberErr = errors.New("etcd is unreachable") },
		"removal":       func(f *fakeTalos) { f.removeMemberErr = errors.New("etcd is unreachable") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.planUp(t, cp2Address, worker1Address)
			c.controlPlanes(t, 2)
			arrange(c.talos)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "etcd is unreachable")
			calls := c.calls(t)
			assert.Equal(t, -1, firstCall(calls, "terraform apply"))
			assert.Equal(t, -1, firstCall(calls, "talos reset 127.0.0.12"), "reset a current etcd member")

			var after types.ClusterState
			require.NoError(t, json.Unmarshal([]byte(c.state(t)), &after))
			assert.Len(t, after.ControlPlanes, 3)
			assert.Len(t, after.Workers, 1, "the worker removed first should be recorded as gone")
		})
	}
}

func TestRunUp_NamesPlanAddressesAndDepartingNodesBeforeAsking(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.planUp(t, cp2Address, worker1Address)
	c.controlPlanes(t, 2)
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "n")
	before := c.state(t)

	require.NoError(t, c.app.RunUp(context.Background(), false))

	shown, _, asked := strings.Cut(c.console.String(), "Proceed with deployment")
	require.True(t, asked, "never asked")
	for _, want := range []string{cp2Address, worker1Address, "VMID 202 (127.0.0.12)", "VMID 301 (127.0.0.21)", "drained and reset"} {
		assert.Contains(t, shown, want)
	}
	c.requireUntouched(t, before)
}

func TestRunUp_KeepsNodeWhoseVMThePlanDoesNotDelete(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t)

	err := c.app.RunUp(context.Background(), false)
	require.ErrorContains(t, err, "configuration incomplete")

	calls := c.calls(t)
	require.NotEqual(t, -1, firstCall(calls, "terraform apply"))
	for _, call := range calls {
		assert.NotContains(t, call, " drain ")
		assert.NotContains(t, call, "talos reset")
	}
}

func TestRunUp_UnreadablePlanStops(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.set(t, "plan-unreadable", "")
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "read plan")
	c.requireUntouched(t, before)
}

// record replaces the bootstrap record.
func (c *liveCluster) record(t *testing.T, deployed types.ClusterState) {
	t.Helper()
	data, err := json.Marshal(deployed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(c.stateFile, data, 0600))
}

var unrecorded = map[string]func(t *testing.T, c *liveCluster){
	"no record file": func(t *testing.T, c *liveCluster) { require.NoError(t, os.Remove(c.stateFile)) },
	"empty record": func(t *testing.T, c *liveCluster) {
		c.record(t, types.ClusterState{ClusterName: "test"})
	},
	"failed bootstrap": func(t *testing.T, c *liveCluster) {
		c.record(t, types.ClusterState{ClusterName: "test",
			ControlPlanes: []types.NodeState{{VMID: 200, IP: net.ParseIP("127.0.0.10")}}})
	},
	"other VMIDs": func(t *testing.T, c *liveCluster) {
		c.record(t, types.ClusterState{ClusterName: "test", BootstrapCompleted: true,
			ControlPlanes: []types.NodeState{{VMID: 900}},
			Workers:       []types.NodeState{{VMID: 901}, {VMID: 902}}})
	},
}

func TestRunDown_StateNotMatchingRecordLeavesNodesUntouched(t *testing.T) {
	for name, arrange := range unrecorded {
		for _, force := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: " force"}[force], func(t *testing.T) {
				c := newLiveCluster(t)
				arrange(t, c)
				before, _ := os.ReadFile(c.stateFile)

				err := c.app.RunDown(context.Background(), false, force)

				require.ErrorContains(t, err, "--destroy-unrecorded-vms")
				for _, call := range c.calls(t) {
					assert.NotContains(t, call, "terraform apply")
					assert.NotContains(t, call, "terraform destroy")
					assert.NotContains(t, call, "kubectl")
				}
				after, _ := os.ReadFile(c.stateFile)
				assert.Equal(t, string(before), string(after))
			})
		}
	}
}

func TestRunDown_UnrecordedVMsOverride(t *testing.T) {
	for name, arrange := range unrecorded {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			arrange(t, c)
			c.app.Cfg.DestroyUnrecordedVMs = true

			require.NoError(t, c.app.RunDown(context.Background(), true, false))

			require.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
		})
	}
}

func TestRunDown_UnrecordedVMsOverrideStillAsks(t *testing.T) {
	c := newLiveCluster(t)
	unrecorded["empty record"](t, c)
	c.app.Cfg.DestroyUnrecordedVMs = true
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "yes", "no")

	require.NoError(t, c.app.RunDown(context.Background(), true, false))

	assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestRunDown_OtherClusterNameIsRefused(t *testing.T) {
	for _, override := range []bool{false, true} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("override=%v force=%v", override, force), func(t *testing.T) {
				c := newLiveCluster(t)
				tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars,
					append([]byte("cluster_name = \"test\"\n"), tfvars...), 0644))
				c.app.Cfg.ClusterName = "scratch"
				c.app.Cfg.DestroyUnrecordedVMs = override
				before := c.state(t)

				err = c.app.RunDown(context.Background(), false, force)

				require.ErrorContains(t, err, `the tfvars describe cluster "test"`)
				c.requireUntouched(t, before)
				assert.NotContains(t, c.console.String(), "This deletes cluster")
			})
		}
	}
}

// needsBootstrap reports what reconcile would plan for freshly created VMs
// whose configs render as before.
func (c *liveCluster) needsBootstrap(t *testing.T) (empty, bootstrap bool) {
	t.Helper()
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(context.Background())
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(context.Background())
	require.NoError(t, err)
	for vmid, spec := range desired {
		path := mgr.NodeConfigPath(vmid, spec.Role)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte("config"), 0600))
		hash, err := talos.HashFile(path)
		require.NoError(t, err)
		for _, nodes := range [][]types.NodeState{deployed.ControlPlanes, deployed.Workers} {
			for i := range nodes {
				if nodes[i].VMID == vmid {
					nodes[i].ConfigHash = hash
				}
			}
		}
	}
	// The departed worker would otherwise count as a change of its own.
	deployed.Workers = slices.DeleteFunc(deployed.Workers, func(n types.NodeState) bool { return n.VMID == 301 })
	c.record(t, *deployed)
	plan, err := mgr.BuildReconcilePlan(context.Background(), desired, deployed, nil)
	require.NoError(t, err)
	return plan.IsEmpty(), plan.NeedsBootstrap
}

// destroyWithoutRecordingIt leaves the VMs destroyed and the record stale.
func destroyWithoutRecordingIt(t *testing.T, c *liveCluster) {
	t.Helper()
	c.set(t, "lose-state-after", "")
	err := c.app.RunDown(context.Background(), true, false)
	require.ErrorContains(t, err, "--clear-record")
	require.NoError(t, os.Remove(filepath.Join(c.bin, "state-unreadable")))
	require.NoError(t, os.Remove(filepath.Join(c.bin, "lose-state-after")))
}

func TestRunDown_ClearRecordAfterAnUnrecordedDestroy(t *testing.T) {
	c := newLiveCluster(t)
	destroyWithoutRecordingIt(t, c)

	err := c.app.RunDown(context.Background(), true, false)
	require.ErrorContains(t, err, "talops down --clear-record", "the rerun must name the way out")

	empty, _ := c.needsBootstrap(t)
	require.True(t, empty, "the stale record should be what hides the new machines")

	c.app.Cfg.ClearRecord = true
	require.NoError(t, c.app.RunDown(context.Background(), false, false))

	empty, bootstrap := c.needsBootstrap(t)
	assert.False(t, empty, "up would report no node changes required")
	assert.True(t, bootstrap)
}

func TestRunDown_ClearRecordIsConfirmed(t *testing.T) {
	for _, force := range []bool{false, true} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("force=%v dry-run=%v", force, dryRun), func(t *testing.T) {
				c := newLiveCluster(t)
				c.set(t, "state-list", devVMAddress+"\n")
				c.app.Cfg.ClearRecord = true
				c.app.Cfg.AutoApprove = false
				c.app.Cfg.DryRun = dryRun
				answerPrompts(t, "n")
				before := c.state(t)

				require.NoError(t, c.app.RunDown(context.Background(), false, force))

				c.requireUntouched(t, before)
			})
		}
	}
}

func TestRunDown_ClearRecordRefusedWhileVMsRemain(t *testing.T) {
	c := newLiveCluster(t)
	c.app.Cfg.ClearRecord = true
	before := c.state(t)

	err := c.app.RunDown(context.Background(), false, false)

	require.ErrorContains(t, err, "still lists 3 Talos VM(s)")
	c.requireUntouched(t, before)
}

func TestRunDown_UnsavedRecordResetIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	c := newLiveCluster(t)
	dir := filepath.Dir(c.stateFile)
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })

	err := c.app.RunDown(context.Background(), true, false)

	require.ErrorContains(t, err, "talops down --clear-record")
	require.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestRunDown_FailedApplyNeverFallsBackToAnUncheckedDestroy(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "force"}[force], func(t *testing.T) {
			c := newLiveCluster(t)
			c.set(t, "apply-fails", "")
			before := c.state(t)

			err := c.app.RunDown(context.Background(), true, force)

			require.ErrorContains(t, err, "terraform apply")
			assert.Equal(t, -1, firstCall(c.calls(t), "terraform destroy"))
			assert.Equal(t, before, c.state(t))
		})
	}
}

func TestRunDown_ForceDoesNotKillASlowDestroy(t *testing.T) {
	saved := forceDestroyTimeout
	forceDestroyTimeout = 2 * time.Second
	t.Cleanup(func() { forceDestroyTimeout = saved })
	c := newLiveCluster(t)
	c.set(t, "apply-seconds", "3")

	require.NoError(t, c.app.RunDown(context.Background(), true, true))

	var after types.ClusterState
	require.NoError(t, json.Unmarshal([]byte(c.state(t)), &after))
	assert.False(t, after.BootstrapCompleted)
}

// onWrite runs act the first time trigger is written, which is how a test acts
// while a question waits for its answer.
type onWrite struct {
	io.Writer
	trigger string
	act     func()
}

func (w *onWrite) Write(p []byte) (int, error) {
	if w.act != nil && strings.Contains(string(p), w.trigger) {
		w.act()
		w.act = nil
	}
	return w.Writer.Write(p)
}

func TestRunUp_TFVarsEditedDuringTheQuestionRemovesNothingMore(t *testing.T) {
	c := newLiveCluster(t)
	c.planUp(t, worker1Address)
	c.app.Cfg.AutoApprove = false
	answerPrompts(t, "y")
	edited := false
	c.app.Session.Console = &onWrite{Writer: c.console, trigger: "Proceed with deployment", act: func() {
		tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars,
			[]byte(strings.Replace(string(tfvars), "vmid      = 300", "vmid      = 399", 1)), 0644))
		edited = true
	}}

	err := c.app.RunUp(context.Background(), false)
	require.ErrorContains(t, err, "configuration incomplete")

	require.True(t, edited)
	calls := c.calls(t)
	require.NotEqual(t, -1, firstCall(calls, "kubectl --context test drain worker-1"))
	assert.Equal(t, -1, firstCall(calls, "kubectl --context test drain worker-0"))
}

func TestRunUp_ControlPlaneRemovalKeepsQuorum(t *testing.T) {
	allowSeveralVMs(t)
	for keep, allowed := range map[int]bool{2: true, 1: false, 0: false} {
		t.Run(fmt.Sprintf("3 to %d", keep), func(t *testing.T) {
			c := newLiveCluster(t)
			c.controlPlanes(t, keep)
			c.planUp(t, []string{cp0Address, cp1Address, cp2Address}[keep:]...)
			before := c.state(t)

			err := c.app.RunUp(context.Background(), false)

			if allowed {
				require.ErrorContains(t, err, "configuration incomplete")
				require.NotEqual(t, -1, firstCall(c.calls(t), "talos remove-etcd-member"))
				return
			}
			require.ErrorContains(t, err, "quorum safety check failed")
			c.requireNothingRemoved(t)
			assert.Equal(t, before, c.state(t))
		})
	}
}

// Even members the record does not know of must not let the last recorded
// control plane go.
func TestCheckControlPlaneRemoval_NoneWouldRemain(t *testing.T) {
	c := newLiveCluster(t)
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.12", "127.0.0.13", "127.0.0.14")

	_, err := checkControlPlaneRemoval(context.Background(), c.talos,
		[]types.NodeState{{VMID: 200, IP: net.ParseIP("127.0.0.10")}}, []types.VMID{200}, nil)

	require.ErrorContains(t, err, "no recorded control plane would remain")
}

func TestRemoveNodeFromCluster_NoEndpointIsAnError(t *testing.T) {
	c := newLiveCluster(t)
	k8s := kubectl.NewClient(c.app.Logger)

	err := c.app.removeNodeFromCluster(context.Background(), k8s, c.talos, 200,
		net.ParseIP("127.0.0.10"), nil, func(context.Context) (controlPlaneRemoval, error) {
			return controlPlaneRemoval{}, nil
		}, &removalProgress{})

	require.ErrorContains(t, err, "no control plane left")
	assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
}

func TestRunUp_DeletingAnUnrecordedVMIsRefused(t *testing.T) {
	allowSeveralVMs(t)
	for name, arrange := range unrecorded {
		for _, autoApprove := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: " auto-approve"}[autoApprove], func(t *testing.T) {
				c := newLiveCluster(t)
				arrange(t, c)
				c.planUp(t, cp0Address, worker1Address)
				c.app.Cfg.AutoApprove = autoApprove
				answerPrompts(t, "y")

				err := c.app.RunUp(context.Background(), false)

				require.ErrorContains(t, err, "--destroy-unrecorded-vms")
				assert.NotContains(t, c.console.String(), "Proceed with deployment")
				c.requireNothingRemoved(t)
			})
		}
	}
}

func TestRunUp_UnrecordedWorkerIsRefused(t *testing.T) {
	c := newLiveCluster(t)
	c.record(t, types.ClusterState{ClusterName: "test", BootstrapCompleted: true,
		ControlPlanes: []types.NodeState{{VMID: 200, IP: net.ParseIP("127.0.0.10")}}})
	c.planUp(t, worker1Address)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "[301]")
	c.requireNothingRemoved(t)
}

func TestRunUp_UnrecordedVMsOverride(t *testing.T) {
	c := newLiveCluster(t)
	require.NoError(t, os.Remove(c.stateFile))
	c.planUp(t, worker1Address)
	c.app.Cfg.DestroyUnrecordedVMs = true

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "configuration incomplete")
	require.NotEqual(t, -1, firstCall(c.calls(t), "terraform apply"))
}

func TestRunUp_DeletionWithoutVMIDStops(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "plan-exit", "2")
	c.set(t, "plan.json", `{"resource_changes":[{"address":"proxmox_virtual_environment_vm.worker[\"worker-1\"]",`+
		`"change":{"actions":["delete"]}}]}`)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "no VMID")
	c.requireNothingRemoved(t)
}

func TestRunUp_OtherClusterNameIsRefused(t *testing.T) {
	for _, skipInfra := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip-infra=%v", skipInfra), func(t *testing.T) {
			c := newLiveCluster(t)
			tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars,
				append([]byte("cluster_name = \"test\"\n"), tfvars...), 0644))
			c.app.Cfg.ClusterName = "scratch"
			c.planUp(t, worker1Address)

			err = c.app.RunUp(context.Background(), skipInfra)

			require.ErrorContains(t, err, `the tfvars describe cluster "test"`)
			c.requireNothingRemoved(t)
			assert.Equal(t, -1, firstCall(c.calls(t), "terraform plan"))
		})
	}
}

// cancelDuring returns a context that is cancelled once a stand-in records call,
// as Ctrl-C would while that command runs.
func (c *liveCluster) cancelDuring(t *testing.T, call string) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	calls := filepath.Join(c.bin, "calls")
	go func() {
		for ctx.Err() == nil {
			if data, err := os.ReadFile(calls); err == nil && strings.Contains(string(data), call) {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	t.Cleanup(cancel)
	// The drain stays running until the cancel kills it.
	kubectl := strings.Replace(fakeKubectl, "case \"$*\" in\n", "case \"$*\" in\n*\"drain worker-0\"*) exec sleep 20 ;;\n", 1)
	require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte(kubectl), 0755))
	return ctx
}

func TestRunUp_InterruptedDrainRecordsNoRemoval(t *testing.T) {
	allowSeveralVMs(t)
	c := newLiveCluster(t)
	c.planUp(t, worker0Address, worker1Address)
	tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
	require.NoError(t, err)
	controlPlanes, _, ok := strings.Cut(string(tfvars), "talos_worker_configuration")
	require.True(t, ok)
	require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars,
		[]byte(controlPlanes+"talos_worker_configuration = []\n"), 0644))
	before := c.state(t)

	err = c.app.RunUp(c.cancelDuring(t, "drain worker-0"), false)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, before, c.state(t), "a node still running was recorded as removed")
	calls := c.calls(t)
	assert.Equal(t, -1, firstCall(calls, "talos reset"))
	assert.Equal(t, -1, firstCall(calls, "kubectl --context test drain worker-1"))
	assert.Equal(t, -1, firstCall(calls, "terraform apply"))
}

// reconcileRemoval runs the execution step of a reconcile that removes the
// control planes in vmids from a cluster of three.
func (c *liveCluster) reconcileRemoval(t *testing.T, ctx context.Context, vmids ...types.VMID) error {
	t.Helper()
	c.controlPlanes(t, 3)
	mgr := state.NewManager(c.app.Cfg, c.app.Logger)
	desired, err := mgr.LoadDesiredState(ctx)
	require.NoError(t, err)
	deployed, err := mgr.LoadDeployedState(ctx)
	require.NoError(t, err)
	k8s := kubectl.NewClient(c.app.Logger)
	k8s.SetContext("test")
	return c.app.executePlan(ctx, &types.ReconcilePlan{RemoveControlPlanes: vmids}, desired, deployed, nil,
		mgr, nil, talos.NewClient(c.app.Cfg), k8s)
}

func TestReconcile_ControlPlaneRemovalStops(t *testing.T) {
	tests := map[string]struct {
		arrange func(f *fakeTalos)
		remove  []types.VMID
		wantErr string
	}{
		"no control plane would remain": {func(*fakeTalos) {}, []types.VMID{200, 201, 202}, "no recorded control plane"},
		"majority lost":                 {func(*fakeTalos) {}, []types.VMID{201, 202}, "violate etcd quorum"},
		"etcd removal fails": {func(f *fakeTalos) { f.removeMemberErr = errors.New("etcd is unreachable") },
			[]types.VMID{202}, "etcd is unreachable"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			tt.arrange(c.talos)

			err := c.reconcileRemoval(t, context.Background(), tt.remove...)

			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, -1, firstCall(c.calls(t), "talos reset"))
			var after types.ClusterState
			require.NoError(t, json.Unmarshal([]byte(c.state(t)), &after))
			assert.Len(t, after.ControlPlanes, 3)
		})
	}
}

// removeFirstControlPlane takes control plane 200, the first recorded, out of
// the tfvars.
func (c *liveCluster) removeFirstControlPlane(t *testing.T) {
	t.Helper()
	c.controlPlanes(t, 3)
	tfvars, err := os.ReadFile(c.app.Cfg.TerraformTFVars)
	require.NoError(t, err)
	edited := strings.Replace(string(tfvars), "vmid = 200", "vmid = 203", 1)
	require.NotEqual(t, string(tfvars), edited)
	require.NoError(t, os.WriteFile(c.app.Cfg.TerraformTFVars, []byte(edited), 0644))
	c.planUp(t, cp0Address)
	c.talos.dead = "127.0.0.10"
}

func TestRunUp_RemovesDeadControlPlane(t *testing.T) {
	for name, members := range map[string][]string{
		"still a member":  {"127.0.0.10", "127.0.0.11", "127.0.0.12"},
		"already removed": {"127.0.0.11", "127.0.0.12"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCluster(t)
			c.removeFirstControlPlane(t)
			c.talos.members = etcdMembers(members...)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "configuration incomplete")
			calls := c.calls(t)
			require.NotEqual(t, -1, firstCall(calls, "terraform apply"))
			assert.Equal(t, len(members) == 3, firstCall(calls, "talos remove-etcd-member") != -1)
		})
	}
}

func TestCheckControlPlaneRemoval_UnprovenAbsenceIsRefused(t *testing.T) {
	recorded := []types.NodeState{
		{VMID: 200, IP: net.ParseIP("127.0.0.10")},
		{VMID: 201, IP: net.ParseIP("127.0.0.11")},
		{VMID: 202, IP: net.ParseIP("127.0.0.12")},
	}
	c := newLiveCluster(t)
	// 202 may well be the member now at .99.
	c.talos.members = etcdMembers("127.0.0.10", "127.0.0.11", "127.0.0.99")

	_, err := checkControlPlaneRemoval(context.Background(), c.talos, recorded, []types.VMID{202}, nil)
	require.ErrorContains(t, err, "match no recorded control plane")

	recorded[2].IP = recorded[1].IP
	_, err = checkControlPlaneRemoval(context.Background(), c.talos, recorded, []types.VMID{202}, nil)
	require.ErrorContains(t, err, "recorded with the same address")
}

func TestRunUp_DepartingNodeWithoutAddressIsRefused(t *testing.T) {
	c := newLiveCluster(t)
	var deployed types.ClusterState
	require.NoError(t, json.Unmarshal([]byte(c.state(t)), &deployed))
	deployed.Workers[1].IP = nil
	c.record(t, deployed)
	c.planUp(t, worker1Address)
	before := c.state(t)

	err := c.app.RunUp(context.Background(), false)

	require.ErrorContains(t, err, "no address for VMID 301")
	c.requireNothingRemoved(t)
	assert.Equal(t, before, c.state(t))
}

func TestDrainAllNodes_NodeWithoutAddressCountsAsNotDrained(t *testing.T) {
	c := newLiveCluster(t)
	c.record(t, types.ClusterState{ClusterName: "test", Workers: []types.NodeState{{VMID: 300}}})

	require.ErrorContains(t, c.app.drainAllNodes(context.Background(), map[types.VMID]string{}), "failed to drain")
}

func TestVMsToStop(t *testing.T) {
	vm := func(address, node string, id float64) terraform.StateResource {
		return terraform.StateResource{
			Address: address,
			Type:    "proxmox_virtual_environment_vm",
			Values:  map[string]interface{}{"vm_id": id, "node_name": node},
		}
	}
	state := &terraform.StateOutput{Values: &terraform.StateValues{RootModule: &terraform.RootModule{
		Resources: []terraform.StateResource{
			vm(cp0Address, "pve1", 200),
			vm(worker0Address, "pve2", 300),
			vm(devVMAddress, "pve5", 500),
			vm(haproxyAddress, "pve3", 199),
			{Address: "proxmox_virtual_environment_file.dev_vm_cloud_init", Type: "proxmox_virtual_environment_file"},
		},
	}}}

	assert.Equal(t, []stateVM{{id: 200, node: "pve1"}, {id: 300, node: "pve2"}}, vmsToStop(state, talosNodeTargets),
		"a teardown must not stop the machines it keeps")
	assert.Len(t, vmsToStop(state, nil), 4)
	assert.Empty(t, vmsToStop(&terraform.StateOutput{}, nil))
}

func TestPlanEffects(t *testing.T) {
	change := func(address string, actions ...string) terraform.ResourceChange {
		return terraform.ResourceChange{Address: address, Change: terraform.Change{Actions: actions}}
	}
	plan := &terraform.PlanOutput{ResourceChanges: []terraform.ResourceChange{
		change(cp0Address, "delete"),
		change(worker0Address, "no-op"),
		change(devVMAddress, "no-op"),
		change("data.proxmox_nodes.all", "read"),
		change(haproxyAddress, "update"),
		change("proxmox_virtual_environment_file.snippet", "delete", "create"),
	}}

	deletions, outside := planEffects(plan, talosNodeTargets)
	assert.Equal(t, []string{cp0Address, "proxmox_virtual_environment_file.snippet"}, deletions)
	assert.Equal(t, []string{haproxyAddress, "proxmox_virtual_environment_file.snippet"}, outside)

	_, outside = planEffects(plan, nil)
	assert.Empty(t, outside)
}

func TestInTargets(t *testing.T) {
	assert.True(t, inTargets(worker0Address, talosNodeTargets))
	assert.True(t, inTargets("proxmox_virtual_environment_vm.worker", talosNodeTargets))
	assert.False(t, inTargets("proxmox_virtual_environment_vm.worker_gpu", talosNodeTargets))
	assert.False(t, inTargets(devVMAddress, talosNodeTargets))
	assert.True(t, inTargets(devVMAddress, nil))
}

// The targets are written out by hand, so a renamed resource would turn `down`
// into a plan that destroys nothing.
func TestTalosNodeTargetsExistInTerraform(t *testing.T) {
	tfDir := filepath.Join("..", "..", "..", "terraform")
	files, err := filepath.Glob(filepath.Join(tfDir, "*.tf"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	var config strings.Builder
	for _, file := range files {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		config.Write(data)
	}
	for _, target := range talosNodeTargets {
		resourceType, name, ok := strings.Cut(target, ".")
		require.True(t, ok)
		assert.Contains(t, config.String(), `resource "`+resourceType+`" "`+name+`"`)
	}
}
