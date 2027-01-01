package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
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
	upgradeNodeTimeout  = 10 * time.Minute
	upgradePollInterval = 10 * time.Second
)

// upgradeNodeEntry carries per-node data for the upgrade sequence.
type upgradeNodeEntry struct {
	VMID types.VMID
	IP   net.IP
	Role types.Role
}

// upgradeDeps abstracts the Talos and kubectl API calls made during upgrade
// so the orchestration logic can be unit-tested without a real cluster.
type upgradeDeps interface {
	NodeVersion(ctx context.Context, ip net.IP) (string, error)
	NodeExtensions(ctx context.Context, ip net.IP) (map[string]string, error)
	Upgrade(ctx context.Context, ip net.IP, image string) error
	WaitForEtcdMembers(ctx context.Context, ip net.IP, expected int, d time.Duration) error
	GetNodeNameByIP(ctx context.Context, ip net.IP) (string, error)
	WaitForNodeReady(ctx context.Context, nodeName string, d time.Duration) error
	CordonNode(ctx context.Context, nodeName string) error
	UncordonNode(ctx context.Context, nodeName string) error
	WaitForLonghornVolumesHealthy(ctx context.Context, d time.Duration) error
	SystemUUID(ctx context.Context, ip net.IP) (string, error)
	GetParsedNodes(ctx context.Context) ([]kubectl.KubeNode, error)
	NodeSystemUUIDs(ctx context.Context) (map[string]string, error)
}

// realUpgradeDeps wires real talos.Client + kubectl.Client to the upgradeDeps interface.
type realUpgradeDeps struct {
	talos   *talos.Client
	kubectl *kubectl.Client
}

func (r *realUpgradeDeps) NodeVersion(ctx context.Context, ip net.IP) (string, error) {
	return r.talos.NodeVersion(ctx, ip)
}

func (r *realUpgradeDeps) NodeExtensions(ctx context.Context, ip net.IP) (map[string]string, error) {
	return r.talos.NodeExtensions(ctx, ip)
}

func (r *realUpgradeDeps) Upgrade(ctx context.Context, ip net.IP, image string) error {
	return r.talos.Upgrade(ctx, ip, image)
}

func (r *realUpgradeDeps) WaitForEtcdMembers(ctx context.Context, ip net.IP, expected int, d time.Duration) error {
	return r.talos.WaitForEtcdMembers(ctx, ip, expected, d)
}

func (r *realUpgradeDeps) GetNodeNameByIP(ctx context.Context, ip net.IP) (string, error) {
	return r.kubectl.GetNodeNameByIP(ctx, ip)
}

func (r *realUpgradeDeps) WaitForNodeReady(ctx context.Context, nodeName string, d time.Duration) error {
	return r.kubectl.WaitForNodeReady(ctx, nodeName, d)
}

func (r *realUpgradeDeps) CordonNode(ctx context.Context, nodeName string) error {
	return r.kubectl.CordonNode(ctx, nodeName)
}

func (r *realUpgradeDeps) UncordonNode(ctx context.Context, nodeName string) error {
	return r.kubectl.UncordonNode(ctx, nodeName)
}

func (r *realUpgradeDeps) WaitForLonghornVolumesHealthy(ctx context.Context, d time.Duration) error {
	return r.kubectl.WaitForLonghornVolumesHealthy(ctx, d)
}

func (r *realUpgradeDeps) SystemUUID(ctx context.Context, ip net.IP) (string, error) {
	return r.talos.SystemUUID(ctx, ip)
}

func (r *realUpgradeDeps) NodeSystemUUIDs(ctx context.Context) (map[string]string, error) {
	return r.kubectl.NodeSystemUUIDs(ctx)
}

func (r *realUpgradeDeps) GetParsedNodes(ctx context.Context) ([]kubectl.KubeNode, error) {
	return r.kubectl.GetParsedNodes(ctx)
}

// proveUpgradeNode refuses to go on unless the machine at the node's address is
// its VM and, once there is a node name to act on, so is the node of that name.
func (app *App) proveUpgradeNode(ctx context.Context, deps upgradeDeps, entry upgradeNodeEntry, nodeName string) error {
	if err := app.proveMachine(ctx, entry.VMID, entry.IP, deps.SystemUUID); err != nil {
		return unproven(err, entry.VMID, entry.IP)
	}
	if nodeName == "" {
		return nil
	}
	machine, err := deps.SystemUUID(ctx, entry.IP)
	if err != nil {
		return unproven(err, entry.VMID, entry.IP)
	}
	nodes, err := deps.NodeSystemUUIDs(ctx)
	if err != nil {
		return unproven(fmt.Errorf("the system UUID of node %s could not be read: %w", nodeName, err), entry.VMID, entry.IP)
	}
	if !strings.EqualFold(nodes[nodeName], machine) {
		return unproven(fmt.Errorf("node %s is not that machine: system UUID %q, the VM has %q",
			nodeName, nodes[nodeName], machine), entry.VMID, entry.IP)
	}
	return nil
}

// RunUpgrade is the entry point for `talops upgrade`.
func (app *App) RunUpgrade(ctx context.Context, nodesFlag, imageFlag string) error {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)

	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		app.Logger.Warn("could not locate terraform.tfvars", zap.Error(err))
	}
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		app.Logger.Warn("could not load terraform extras", zap.Error(err))
	}

	deployed, err := stateMgr.LoadDeployedState(ctx)
	if err != nil {
		return fmt.Errorf("load deployed state: %w", err)
	}
	if !deployed.BootstrapCompleted {
		return fmt.Errorf("cluster has not completed bootstrap — run 'talops reconcile' first")
	}

	targetImage := cfg.InstallerImage
	if imageFlag != "" {
		targetImage = imageFlag
	}
	if targetImage == "" {
		return fmt.Errorf("target image is required: set installer_image in tfvars or pass --image")
	}

	var nodeFilter []net.IP
	if nodesFlag != "" {
		nodeFilter, err = parseNodeIPs(nodesFlag)
		if err != nil {
			return fmt.Errorf("parse --nodes flag: %w", err)
		}
	}

	talosClient := talos.NewClient(cfg)
	talosClient.SetLogger(app.Logger)
	if app.Session != nil && app.Session.AuditLog != nil {
		talosClient.SetAuditLogger(app.Session.AuditLog)
	}
	if err := talosClient.Initialize(ctx); err != nil {
		return fmt.Errorf("initialize talos client: %w", err)
	}

	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(cfg.ClusterName)
	if app.Session != nil && app.Session.AuditLog != nil {
		k8sClient.SetAuditLogger(app.Session.AuditLog)
	}

	deps := &realUpgradeDeps{talos: talosClient, kubectl: k8sClient}
	return app.runUpgradeWithState(ctx, deployed, nodeFilter, targetImage, deps)
}

// runUpgradeWithState contains the upgrade orchestration logic. The deps parameter
// allows injecting test doubles without touching the real cluster.
func (app *App) runUpgradeWithState(ctx context.Context, deployed *types.ClusterState, nodeFilter []net.IP, targetImage string, deps upgradeDeps) error {
	cfg := app.Cfg

	// Refused here, before any node is contacted: the run could neither tell
	// which nodes still need this image nor prove that one had booted it.
	target, err := parseUpgradeTarget(targetImage)
	if err != nil {
		return err
	}

	plan := buildUpgradePlan(deployed, nodeFilter)
	// A mistyped --nodes IP is silently dropped by the plan, so a one-node-at-a-time
	// run would report success without touching the node.
	if err := checkNodeFilterMatched(plan, nodeFilter); err != nil {
		return err
	}
	if len(plan) == 0 {
		app.Logger.Info("no nodes to upgrade (empty plan)")
		return nil
	}

	if app.Session != nil && app.Session.AuditLog != nil {
		app.Session.AuditLog.WriteEntry("UPGRADE-START", fmt.Sprintf("cluster=%s image=%s nodes=%d dry_run=%v",
			cfg.ClusterName, targetImage, len(plan), cfg.DryRun))
	}

	app.printUpgradePlan(plan, target, deps, ctx)
	listed, listErr := deps.GetParsedNodes(ctx)
	cordoned := cordonedNodes(listed, deployed, nil)

	if cfg.PlanMode || cfg.DryRun {
		if len(cordoned) > 0 {
			app.warn(app.cordonedWarning(cordoned))
		}
		app.Logger.Info("plan mode — exiting without changes")
		return nil
	}

	if !cfg.AutoApprove && app.Session != nil {
		if !app.PromptConfirm(fmt.Sprintf("Upgrade %d node(s) to %s? [y/N]: ", len(plan), targetImage)) {
			return nil
		}
	}

	again := fmt.Sprintf("talops upgrade --image %s", targetImage)
	if len(nodeFilter) > 0 {
		again += " with the same --nodes"
	}
	// An upgrade takes a node down, and one left cordoned takes none of its pods.
	if listErr != nil {
		return fmt.Errorf("no node was changed: the nodes could not be listed to look for cordoned ones: %w", listErr)
	}
	if len(cordoned) > 0 {
		return fmt.Errorf("no node was changed: %s. Then run `%s` again", app.cordonedWarning(cordoned), again)
	}
	// Every node of the run is vetted before the first one is touched.
	for _, entry := range plan {
		if err := app.proveUpgradeNode(ctx, deps, entry, ""); err != nil {
			return fmt.Errorf("%w\nNo node was changed. %s, then run `%s` again",
				err, identityCheck(entry.VMID, entry.IP), again)
		}
	}

	var done []types.VMID
	for _, entry := range plan {
		if err := app.upgradeOneNode(ctx, entry, target, deployed, deps); err != nil {
			if app.Session != nil && app.Session.AuditLog != nil {
				app.Session.AuditLog.WriteEntry("UPGRADE-END", fmt.Sprintf("cluster=%s status=failed node=%s error=%v",
					cfg.ClusterName, entry.IP, err))
			}
			err = fmt.Errorf("upgrade node %s (VMID %d) failed: %w", entry.IP, entry.VMID, err)
			if errors.Is(err, errIdentity) {
				err = fmt.Errorf("%w\nUpgraded and checked before it: VMIDs %v. %s, then run `%s` again",
					err, done, identityCheck(entry.VMID, entry.IP), again)
			}
			return err
		}
		done = append(done, entry.VMID)
	}

	if app.Session != nil && app.Session.AuditLog != nil {
		app.Session.AuditLog.WriteEntry("UPGRADE-END", fmt.Sprintf("cluster=%s status=success nodes=%d image=%s",
			cfg.ClusterName, len(plan), targetImage))
	}
	app.Logger.Info("upgrade complete", zap.Int("nodes", len(plan)), zap.String("image", targetImage))
	return nil
}

// upgradeOneNode runs the full upgrade sequence for a single node.
// Returns an error on failure; the caller must abort the run.
func (app *App) upgradeOneNode(ctx context.Context, entry upgradeNodeEntry, target upgradeTarget, deployed *types.ClusterState, deps upgradeDeps) (err error) {
	// Appended to any failure, and moved on as the run changes what is true of
	// the node: a rollback suggested for an unchanged node could revert a
	// healthy one.
	advice := "nothing was changed on the node"
	// cordoned is the node this run has cordoned and not yet let back.
	var cordoned string
	// requested: the node may be running something else than before.
	var requested bool
	defer func() {
		if err == nil {
			return
		}
		// A rollback goes by the address too, so it is not advised for one that
		// is no longer the node.
		if requested && (errors.Is(err, errIdentity) ||
			app.proveMachine(ctx, entry.VMID, entry.IP, deps.SystemUUID) != nil) {
			advice = fmt.Sprintf("the upgrade was requested, but what answers at %s is not proven to be the node: "+
				"do not roll back or reset by that address", entry.IP)
		}
		if cordoned != "" {
			advice += fmt.Sprintf("; node %s is still cordoned: once it is proven and healthy, "+
				"`kubectl --context %s uncordon %s`", cordoned, app.Cfg.ClusterName, cordoned)
		}
		err = fmt.Errorf("%w (%s)", err, advice)
	}()

	targetImage := target.image
	log := app.Logger.With(
		zap.Int("vmid", int(entry.VMID)),
		zap.String("ip", entry.IP.String()),
		zap.String("role", string(entry.Role)),
	)

	if app.Session != nil && app.Session.AuditLog != nil {
		app.Session.AuditLog.WriteEntry("UPGRADE-NODE", fmt.Sprintf("vmid=%d ip=%s role=%s image=%s",
			entry.VMID, entry.IP, entry.Role, targetImage))
	}

	// A node already at the target skips only the reboot: a rerun after a failed
	// post-upgrade gate must re-check it, or the next node is upgraded on a
	// cluster that never proved healthy.
	if err := app.proveUpgradeNode(ctx, deps, entry, ""); err != nil {
		return err
	}
	current, err := readNodeInstall(ctx, deps, entry.IP)
	if err != nil {
		return fmt.Errorf("cannot tell what %s is running, so it was left untouched: %w", entry.IP, err)
	}
	if target.unprovable(current) {
		return fmt.Errorf("%s runs %s but reports no schematic or installer marker, so it was left untouched: "+
			"check `talosctl get extensions` on it", entry.IP, current.version)
	}
	alreadyAtTarget := target.matches(current)
	if alreadyAtTarget {
		log.Info("node already at target release and installer, running post-upgrade checks only",
			zap.String("version", current.version),
			zap.String("schematic", current.schematic),
			zap.String("installer_marker", current.marker))
	} else {
		log.Info("upgrading node",
			zap.String("current_version", current.version),
			zap.String("current_schematic", current.schematic),
			zap.String("current_installer_marker", current.marker),
			zap.String("target_image", targetImage))
	}

	before := fmt.Sprintf("version %s, schematic %s", current.version, cmp.Or(current.schematic, "none"))
	if current.marker != "" {
		before += ", installer marker " + current.marker
	}

	if alreadyAtTarget {
		advice = "this run did not upgrade the node, which was already at the target: " +
			"find out why the check fails before considering a rollback"
	}

	// Every gate after the reboot needs the Kubernetes node name, so resolve it
	// while nothing has changed yet: failing here aborts with the node untouched.
	nodeName, err := deps.GetNodeNameByIP(ctx, entry.IP)
	if err != nil {
		return fmt.Errorf("resolve kubernetes node name for %s: %w", entry.IP, err)
	}

	if !alreadyAtTarget {
		// Workers are cordoned so no new workloads land on them before the reboot.
		if entry.Role == types.RoleWorker {
			if err := app.proveUpgradeNode(ctx, deps, entry, nodeName); err != nil {
				return err
			}
			if err := deps.CordonNode(ctx, nodeName); err != nil {
				return fmt.Errorf("cordon worker %s: %w", nodeName, err)
			}
			cordoned = nodeName
		}

		if err := app.proveUpgradeNode(ctx, deps, entry, nodeName); err != nil {
			advice = "the node was not upgraded"
			return err
		}
		requested = true
		if err := deps.Upgrade(ctx, entry.IP, targetImage); err != nil {
			advice = "the upgrade request failed and may not have reached the node: check it, " +
				"and use `talosctl rollback` only if its version, schematic or installer marker changed from " + before
			if cordoned != "" {
				if proofErr := app.proveUpgradeNode(ctx, deps, entry, nodeName); proofErr != nil {
					log.Warn("leaving the node cordoned", zap.Error(proofErr))
				} else if deps.UncordonNode(ctx, nodeName) == nil {
					cordoned = ""
				}
			}
			return fmt.Errorf("trigger upgrade: %w", err)
		}

		advice = "the upgrade was requested but the node has not reported the target: check it, " +
			"and use `talosctl rollback` only if its version, schematic or installer marker changed from " + before
		log.Info("upgrade triggered, waiting for node to reboot and become ready")

		// The upgrade call returns before the node reboots, and until it does the
		// API, the node's Ready condition and Longhorn all still look healthy. Only
		// the node reporting the target release and installer, which it did not
		// before, proves it rebooted into the new image.
		if err := waitForNodeTarget(ctx, deps, entry.IP, target, upgradeNodeTimeout); err != nil {
			return err
		}
		advice = "use `talosctl rollback` on that node if needed"
	}

	// The reboot is where an address is most likely to change hands, and what
	// answers now is what the health checks would pass.
	if err := app.proveUpgradeNode(ctx, deps, entry, ""); err != nil {
		return err
	}

	// Control planes additionally need etcd to recover. A member list served
	// by the upgraded node itself needs its etcd up and in quorum; a peer would
	// answer while this member is still down.
	if entry.Role == types.RoleControlPlane {
		if err := deps.WaitForEtcdMembers(ctx, entry.IP, len(deployed.ControlPlanes), upgradeNodeTimeout); err != nil {
			return fmt.Errorf("etcd not healthy after upgrading %s: %w", entry.IP, err)
		}
	}

	if err := deps.WaitForNodeReady(ctx, nodeName, upgradeNodeTimeout); err != nil {
		return fmt.Errorf("node %s not Ready after upgrade: %w", nodeName, err)
	}

	// Workers: uncordon and then wait for Longhorn to heal before the next worker.
	if entry.Role == types.RoleWorker {
		if err := app.proveUpgradeNode(ctx, deps, entry, nodeName); err != nil {
			return err
		}
		if err := deps.UncordonNode(ctx, nodeName); err != nil {
			return fmt.Errorf("uncordon worker %s: %w", nodeName, err)
		}
		cordoned = ""
		// Give Longhorn time to replicate data back before stressing the next node.
		if err := deps.WaitForLonghornVolumesHealthy(ctx, upgradeNodeTimeout); err != nil {
			return fmt.Errorf("longhorn volumes degraded after upgrading %s: %w", entry.IP, err)
		}
	}

	log.Info("node upgrade complete")
	return nil
}

// waitForNodeTarget polls the node until it reports the target release and
// installer. Errors while polling are expected (the node is rebooting) and only
// the deadline ends the wait.
func waitForNodeTarget(ctx context.Context, deps upgradeDeps, ip net.IP, target upgradeTarget, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(upgradePollInterval)
	defer ticker.Stop()

	var last nodeInstall
	var lastErr error
	for {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("node %s did not report the target release and installer of %s within %s (last error: %w)",
					ip, target.image, timeout, lastErr)
			}
			return fmt.Errorf("node %s did not report the target release and installer of %s within %s (last reported version %q, schematic %q, installer marker %q)",
				ip, target.image, timeout, last.version, last.schematic, last.marker)
		case <-ticker.C:
		}

		current, err := readNodeInstall(ctx, deps, ip)
		if err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		last = current
		if target.matches(current) {
			return nil
		}
	}
}

// checkNodeFilterMatched errors when any filter IP is absent from the plan.
func checkNodeFilterMatched(plan []upgradeNodeEntry, nodeFilter []net.IP) error {
	inPlan := make(map[string]bool, len(plan))
	for _, e := range plan {
		inPlan[e.IP.String()] = true
	}
	for _, ip := range nodeFilter {
		if !inPlan[ip.String()] {
			return fmt.Errorf("--nodes IP %s is not a deployed node", ip)
		}
	}
	return nil
}

// buildUpgradePlan returns the ordered list of nodes to upgrade: control planes
// first (sorted by VMID), then workers (sorted by VMID). If nodeFilter is non-nil,
// only nodes whose IP appears in the filter are included.
func buildUpgradePlan(deployed *types.ClusterState, nodeFilter []net.IP) []upgradeNodeEntry {
	filterSet := make(map[string]bool, len(nodeFilter))
	for _, ip := range nodeFilter {
		filterSet[ip.String()] = true
	}
	include := func(ip net.IP) bool {
		if len(filterSet) == 0 {
			return true
		}
		return ip != nil && filterSet[ip.String()]
	}

	var plan []upgradeNodeEntry

	cps := make([]upgradeNodeEntry, 0, len(deployed.ControlPlanes))
	for _, cp := range deployed.ControlPlanes {
		if include(cp.IP) {
			cps = append(cps, upgradeNodeEntry{VMID: cp.VMID, IP: cp.IP, Role: types.RoleControlPlane})
		}
	}
	sort.Slice(cps, func(i, j int) bool { return cps[i].VMID < cps[j].VMID })
	plan = append(plan, cps...)

	workers := make([]upgradeNodeEntry, 0, len(deployed.Workers))
	for _, w := range deployed.Workers {
		if include(w.IP) {
			workers = append(workers, upgradeNodeEntry{VMID: w.VMID, IP: w.IP, Role: types.RoleWorker})
		}
	}
	sort.Slice(workers, func(i, j int) bool { return workers[i].VMID < workers[j].VMID })
	plan = append(plan, workers...)

	return plan
}

// parseNodeIPs parses a comma-separated list of IP addresses from a flag value.
// Returns nil when the input is empty (meaning "all nodes").
func parseNodeIPs(raw string) ([]net.IP, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	ips := make([]net.IP, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		ip := net.ParseIP(p)
		if ip == nil {
			return nil, fmt.Errorf("invalid IP address in --nodes flag: %q", p)
		}
		ips = append(ips, ip)
	}
	return ips, nil
}

// factoryInstallerRe matches a tagged Image Factory nocloud installer reference.
// Other platforms and secure boot are refused because nothing a node reports
// here tells them apart. It captures the schematic ID and the Talos release.
// A digest is allowed but not checked against what a node reports.
var factoryInstallerRe = regexp.MustCompile(`^factory\.talos\.dev/nocloud-installer/` +
	`([0-9a-f]{64}):(v\d+\.\d+\.\d+(?:-(?:alpha|beta|rc)\.\d+)?)(?:@sha256:[0-9a-f]{64})?$`)

// forkInstallerRe matches our own installer, whose tag is the Talos release
// plus a build revision. It captures the whole tag, the release and the revision.
var forkInstallerRe = regexp.MustCompile(`^ghcr\.io/jdwlabs/talos-installer:` +
	`((v\d+\.\d+\.\d+(?:-(?:alpha|beta|rc)\.\d+)?)-iscsi\.([1-9]\d*))(?:@sha256:[0-9a-f]{64})?$`)

// unmarkedForkRevision was built before the installer carried a marker, so no
// node can prove it booted it.
const unmarkedForkRevision = "1"

// upgradeTarget is an installer image together with what a node reports once
// it has booted it: the release, and either a schematic or an installer marker.
type upgradeTarget struct {
	image     string
	release   string
	schematic string
	marker    string
}

// nodeInstall is what a node reports about the system it booted.
type nodeInstall struct {
	version   string
	schematic string
	marker    string
}

func parseUpgradeTarget(image string) (upgradeTarget, error) {
	if m := factoryInstallerRe.FindStringSubmatch(image); m != nil {
		return upgradeTarget{image: image, schematic: m[1], release: m[2]}, nil
	}
	if m := forkInstallerRe.FindStringSubmatch(image); m != nil {
		if m[3] == unmarkedForkRevision {
			return upgradeTarget{}, fmt.Errorf("target image %q cannot be verified on a node, so nothing was changed: "+
				"-iscsi.%s carries no installer marker; use -iscsi.2 or later", image, m[3])
		}
		return upgradeTarget{image: image, marker: m[1], release: m[2]}, nil
	}
	return upgradeTarget{}, fmt.Errorf("target image %q cannot be verified on a node, so nothing was changed: "+
		"talops upgrades only to a tagged Image Factory nocloud installer "+
		"(factory.talos.dev/nocloud-installer/<schematic>:<talos version>) "+
		"or to ghcr.io/jdwlabs/talos-installer:<talos version>-iscsi.<n>", image)
}

// matches needs the release and the installer identity: the release alone
// cannot tell two installers apart. A forked target wants its exact tag, so any
// other revision, older or newer, is not a match.
func (t upgradeTarget) matches(n nodeInstall) bool {
	if n.version != t.release {
		return false
	}
	if t.marker != "" {
		return n.marker == t.marker
	}
	return n.schematic == t.schematic
}

// unprovable reports a node at the target release that shows no installer
// identity. Upgrading it could not be verified: if the extensions list was
// merely not populated yet, the identity would appear and satisfy the
// post-upgrade wait before any reboot. At another release the version proves
// the reboot.
func (t upgradeTarget) unprovable(n nodeInstall) bool {
	return n.version == t.release && n.schematic == "" && n.marker == ""
}

// readNodeInstall fails on an empty version, which leaves the node unknown. It
// passes a missing identity on, because whether that is safe to act on depends
// on the version: see unprovable.
func readNodeInstall(ctx context.Context, deps upgradeDeps, ip net.IP) (nodeInstall, error) {
	version, err := deps.NodeVersion(ctx, ip)
	if err != nil {
		return nodeInstall{}, fmt.Errorf("read Talos version: %w", err)
	}
	if version == "" {
		return nodeInstall{}, errors.New("read Talos version: node reported an empty version")
	}
	extensions, err := deps.NodeExtensions(ctx, ip)
	if err != nil {
		return nodeInstall{}, fmt.Errorf("read extensions: %w", err)
	}
	return nodeInstall{
		version:   version,
		schematic: extensions[talos.SchematicExtension],
		marker:    extensions[talos.InstallerMarkerExtension],
	}, nil
}

// printUpgradePlan logs or displays the per-node action list for plan/dry-run mode.
func (app *App) printUpgradePlan(plan []upgradeNodeEntry, target upgradeTarget, deps upgradeDeps, ctx context.Context) {
	app.Logger.Info("upgrade plan",
		zap.String("target_image", target.image),
		zap.String("target_version", target.release),
		zap.String("target_schematic", target.schematic),
		zap.String("target_installer_marker", target.marker),
		zap.Int("total_nodes", len(plan)))

	for _, entry := range plan {
		current, err := readNodeInstall(ctx, deps, entry.IP)
		action := "upgrade"
		switch {
		case err != nil:
			action = "none (cannot read node; a run stops here)"
			app.Logger.Warn("could not read node", zap.String("ip", entry.IP.String()), zap.Error(err))
		case target.unprovable(current):
			action = "none (no schematic or installer marker at the target release; a run stops here)"
			app.Logger.Warn("node reports no schematic or installer marker, check `talosctl get extensions`", zap.String("ip", entry.IP.String()))
		case target.matches(current):
			action = "skip (already at target)"
		}
		app.Logger.Info("node",
			zap.Int("vmid", int(entry.VMID)),
			zap.String("ip", entry.IP.String()),
			zap.String("role", string(entry.Role)),
			zap.String("current_version", current.version),
			zap.String("current_schematic", current.schematic),
			zap.String("current_installer_marker", current.marker),
			zap.String("action", action))
	}
}
