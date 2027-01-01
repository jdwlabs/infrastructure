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
	"sort"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/discovery"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/haproxy"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

func (app *App) RunReconcile(ctx context.Context) error {
	cfg := app.Cfg
	stateMgr := state.NewManager(cfg, app.Logger)

	// Resolve terraform.tfvars path (tries configured path, then parent directory)
	if err := stateMgr.ResolveTFVarsPath(); err != nil {
		app.Logger.Warn("could not locate terraform.tfvars", zap.Error(err))
	}

	// Load additional fields from terraform.tfvars (cluster_name, proxmox tokens)
	if err := stateMgr.LoadTerraformExtras(ctx); err != nil {
		app.Logger.Warn("could not load terraform extras", zap.String("path", cfg.TerraformTFVars), zap.Error(err))
	}

	if err := cfg.Validate(); err != nil {
		app.Logger.Error("configuration incomplete", zap.Error(err))
		return fmt.Errorf("configuration incomplete: %w", err)
	}

	app.Logger.Info("starting reconciliation",
		zap.String("cluster", cfg.ClusterName),
		zap.Bool("dry_run", cfg.DryRun),
		zap.Bool("plan_mode", cfg.PlanMode),
	)

	if app.Session != nil && app.Session.AuditLog != nil {
		app.Session.AuditLog.WriteEntry("RECONCILE-START", fmt.Sprintf("cluster=%s dry_run=%v plan_mode=%v generate_only=%v", cfg.ClusterName, cfg.DryRun, cfg.PlanMode, cfg.GenerateOnly))
	}

	if cfg.GenerateOnly {
		return app.runGenerateOnly(ctx, stateMgr)
	}

	if cfg.InsecureSSH {
		app.Logger.Warn("SSH host key verification is disabled (--insecure-ssh)")
	}
	scanner := discovery.NewScanner(cfg.ProxmoxSSHUser, cfg.ProxmoxNodeIPs, cfg.InsecureSSH)
	defer scanner.Close()
	talosClient := talos.NewClient(cfg)
	talosClient.SetLogger(app.Logger)
	if app.Session != nil && app.Session.AuditLog != nil {
		talosClient.SetAuditLogger(app.Session.AuditLog)
	}
	k8sClient := kubectl.NewClient(app.Logger)
	k8sClient.SetContext(cfg.ClusterName)
	k8sClient.DrainTimeout = cfg.DrainTimeout
	if app.Session != nil && app.Session.AuditLog != nil {
		k8sClient.SetAuditLogger(app.Session.AuditLog)
	}

	// Configure SSH authentication for scanner
	if cfg.ProxmoxSSHKeyPath != "" {
		if err := scanner.SetPrivateKey(cfg.ProxmoxSSHKeyPath); err != nil {
			app.Logger.Warn("failed to set SSH private key for scanner", zap.String("key_path", cfg.ProxmoxSSHKeyPath), zap.Error(err))
		}
	}

	// Preflight: verify SSH connectivity to HAProxy before doing any work
	if !cfg.SkipPreflight && !cfg.DryRun && cfg.HAProxyIP != nil {
		if err := app.preflightHAProxy(cfg); err != nil {
			return err
		}
	}

	// Refresh Proxmox node IP map from the cluster
	if !cfg.SkipPreflight {
		app.Logger.Info("refreshing proxmox node IPs")
		scanner.RefreshProxmoxNodes(ctx)
	}

	// Initialize Talos client
	if err := talosClient.Initialize(ctx); err != nil {
		app.Logger.Error("failed to initialize talos client", zap.Error(err))
		return fmt.Errorf("initialize talos client: %w", err)
	}

	// Phase 1: Load states
	app.Logger.Info("loading desired state from terraform")
	desired, err := stateMgr.LoadDesiredState(ctx)
	if err != nil {
		app.Logger.Error("failed to load desired state", zap.Error(err))
		return fmt.Errorf("load desired state: %w", err)
	}
	if len(desired) == 0 {
		app.Logger.Error("no nodes defined in desired state")
		return fmt.Errorf("no nodes defined in desired state - check your terraform.tfvars")
	}
	app.Logger.Info("loaded desired state", zap.Int("nodes", len(desired)))

	app.Logger.Info("loading deployed state")
	deployed, err := stateMgr.LoadDeployedState(ctx)
	if err != nil {
		app.Logger.Error("failed to load deployed state", zap.Error(err))
		return fmt.Errorf("load deployed state: %w", err)
	}

	// Generate node configs for desired nodes whose on-disk YAML is missing or
	// stale. Staleness is detected by comparing the recorded template hash
	// against the current config-generation inputs, so a template-only change
	// (embedded patch, per-cluster override, per-node patch, base config)
	// regenerates the YAML; the plan's config-hash comparison then picks up the
	// difference and schedules a gated per-node apply.
	for vmid, spec := range desired {
		configPath := stateMgr.NodeConfigPath(vmid, spec.Role)
		_, statErr := os.Stat(configPath)
		configExists := statErr == nil

		currentTemplateHash, hashErr := talosClient.NodeTemplateHash(spec)
		if hashErr != nil {
			app.Logger.Warn("failed to compute template hash", zap.Int("vmid", int(vmid)), zap.Error(hashErr))
		}

		reason := configRegenReason(configExists, deployed.NodeTemplateHash(vmid), currentTemplateHash)
		if reason == "" {
			continue
		}

		app.Logger.Info("generating config for node",
			zap.Int("vmid", int(vmid)),
			zap.String("role", string(spec.Role)),
			zap.String("reason", reason))
		if _, err := talosClient.GenerateNodeConfig(ctx, spec, cfg.SecretsDir); err != nil {
			app.Logger.Error("failed to generate node config", zap.Error(err))
			return fmt.Errorf("generate config for VMID %d: %w", vmid, err)
		}
	}

	// Phase 2: Discovery
	app.Logger.Info("discovering live state")
	vmids := make([]types.VMID, 0, len(desired))
	for vmid := range desired {
		vmids = append(vmids, vmid)
	}

	var live map[types.VMID]*types.LiveNode
	if !cfg.SkipPreflight {
		if err := scanner.RepopulateARP(ctx); err != nil {
			app.Logger.Warn("ARP repopulation failed", zap.Error(err))
		}
		live, err = scanner.DiscoverVMs(ctx, vmids)
		if err != nil {
			app.Logger.Error("failed to discover VMs", zap.Error(err))
			return fmt.Errorf("discover VMs: %w", err)
		}

		// A short sweep must not render a full-confidence plan. Every node the
		// scan missed is a node the plan treats as absent, so it proposes
		// rewriting a config for a machine whose real state was never read --
		// including, potentially, a control plane while etcd is at bare quorum.
		if len(live) < len(vmids) {
			app.Logger.Error("discovery found fewer nodes than desired",
				zap.Int("found", len(live)),
				zap.Int("desired", len(vmids)),
				zap.Bool("allow_partial", cfg.AllowPartial))
			if !cfg.AllowPartial {
				return fmt.Errorf(
					"discovery found %d of %d nodes: resolve the unreachable hosts (check SSH host keys with `ssh-keyscan -t rsa,ecdsa,ed25519 <host>` and the addresses in tfvars), or pass --allow-partial-discovery to plan against partial state",
					len(live), len(vmids))
			}
			app.Logger.Warn("continuing against partial live state at operator request")
		} else {
			app.Logger.Info("discovered live state", zap.Int("found", len(live)))
		}

		for vmid, node := range live {
			if node.IP != nil {
				app.Logger.Debug("discovered VM", zap.Int("vmid", int(vmid)), zap.String("ip", node.IP.String()), zap.String("status", string(node.Status)))
			} else {
				app.Logger.Debug("discovered VM (no IP)", zap.Int("vmid", int(vmid)), zap.String("mac", node.MAC), zap.String("status", string(node.Status)))
			}
		}

		// Mark nodes that are already joined Talos cluster members
		if deployed.BootstrapCompleted && len(deployed.ControlPlanes) > 0 {
			if members, err := talosClient.GetClusterMembers(ctx, deployed.ControlPlanes[0].IP); err == nil {
				scanner.MarkJoinedNodes(members, live)
			}
		}

		// Preflight: verify Talos API (port 50000) is reachable on discovered VMs
		app.Logger.Info("running Talos API preflight checks")
		for vmid, node := range live {
			if node.IP == nil {
				continue
			}
			addr := fmt.Sprintf("%s:50000", node.IP)
			conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				app.Logger.Warn("Talos API not reachable on VM (may not be booted yet)",
					zap.Int("vmid", int(vmid)), zap.String("ip", node.IP.String()), zap.Error(err))
			} else {
				_ = conn.Close()
				app.Logger.Debug("Talos API reachable", zap.Int("vmid", int(vmid)), zap.String("ip", node.IP.String()))
			}
		}
	} else {
		live = make(map[types.VMID]*types.LiveNode)
	}

	// Phase 3: Build plan
	app.Logger.Info("building reconciliation plan")
	plan, err := stateMgr.BuildReconcilePlan(ctx, desired, deployed, live)
	if err != nil {
		app.Logger.Error("failed to build reconciliation plan", zap.Error(err))
		return fmt.Errorf("build plan: %w", err)
	}

	app.keepNodes(plan)
	if err := selectNodes(plan, deployed, cfg.ReconcileNodes); err != nil {
		return err
	}

	sortForUpdate(plan.UpdateConfigs, desired)

	// Asked before the plan is shown, so that it says what reboots.
	var assessErr error
	if deployed.BootstrapCompleted && (cfg.PlanMode || !cfg.DryRun) {
		plan.Reboots, plan.Diffs, assessErr = app.assessUpdates(ctx, plan, desired, deployed, stateMgr, talosClient)
	}

	app.DisplayPlan(plan)

	if cfg.PlanMode {
		app.Logger.Info("plan mode - exiting without changes")
		if deployed.BootstrapCompleted {
			app.warnCordoned(ctx, k8sClient, deployed)
		}
		var versionErr error
		if configuresNodes(plan) && deployed.BootstrapCompleted {
			versionErr = app.checkKubernetesVersion(ctx, k8sClient, deployed, plan)
		}
		return errors.Join(app.checkIdentities(ctx, deployed, app.removalAPI(talosClient)), assessErr, versionErr)
	}
	if assessErr != nil {
		return fmt.Errorf("%w\nNo node was changed. If a server is off, start its VM or take it out of the tfvars. "+
			"Then run `talops reconcile` again", assessErr)
	}

	// Backfill template hashes for unchanged nodes: state files written before
	// hash tracking (or after a template revert) regenerate identical YAMLs, so
	// no apply is needed - just record the hash so the next run skips the regen.
	if !cfg.DryRun {
		backfilled := false
		for _, vmid := range plan.NoOp {
			spec, exists := desired[vmid]
			if !exists {
				continue
			}
			templateHash, hashErr := talosClient.NodeTemplateHash(spec)
			if hashErr != nil || templateHash == "" {
				continue
			}
			if stateMgr.SetNodeTemplateHash(deployed, vmid, spec.Role, templateHash) {
				backfilled = true
			}
		}
		if backfilled {
			if err := stateMgr.Save(ctx, deployed); err != nil {
				app.Logger.Warn("failed to save backfilled template hashes", zap.Error(err))
			} else {
				app.Logger.Info("recorded template hashes for unchanged nodes")
			}
		}
	}

	if plan.IsEmpty() {
		app.Logger.Info("no node changes required")
		if deployed.BootstrapCompleted && !cfg.DryRun {
			app.warnCordoned(ctx, k8sClient, deployed)
		}
		if err := app.updateHAProxy(ctx, cfg, deployed, stateMgr); err != nil {
			return err
		}
		return nil
	}

	// Confirm if not auto-approved
	if !cfg.AutoApprove && !cfg.DryRun {
		if !app.PromptConfirm("Proceed with changes? [y/N]: ") {
			return nil
		}
	}

	// Phase 4: Execute
	if err := app.executePlan(ctx, plan, desired, deployed, live, stateMgr, scanner, talosClient, k8sClient); err != nil {
		app.Logger.Error("plan execution failed", zap.Error(err))
		if app.Session != nil && app.Session.AuditLog != nil {
			app.Session.AuditLog.WriteEntry("RECONCILE-END", fmt.Sprintf("cluster=%s status=failed error=%v", cfg.ClusterName, err))
		}
		return fmt.Errorf("execute plan: %w", err)
	}

	app.Logger.Info("reconciliation complete")
	if app.Session != nil && app.Session.AuditLog != nil {
		app.Session.AuditLog.WriteEntry("RECONCILE-END", fmt.Sprintf("cluster=%s status=success", cfg.ClusterName))
	}
	return nil
}

// keepNodes takes the nodes whose VMs `up` was told to keep out of the plan,
// along with the re-adding of one that was only changing role.
func (app *App) keepNodes(plan *types.ReconcilePlan) {
	for _, departing := range slices.Concat(plan.RemoveControlPlanes, plan.RemoveWorkers) {
		if !app.keptVMs[departing] {
			continue
		}
		kept := func(vmid types.VMID) bool { return vmid == departing }
		plan.RemoveControlPlanes = slices.DeleteFunc(plan.RemoveControlPlanes, kept)
		plan.RemoveWorkers = slices.DeleteFunc(plan.RemoveWorkers, kept)
		plan.AddControlPlanes = slices.DeleteFunc(plan.AddControlPlanes, kept)
		plan.AddWorkers = slices.DeleteFunc(plan.AddWorkers, kept)
	}
}

// configRegenReason decides whether a node's on-disk YAML must be regenerated
// before planning, and why. Empty string means the config is current. An
// unknown stored hash (state file predating template-hash tracking) forces a
// regeneration but never an apply: the plan's config-hash comparison decides
// whether the freshly rendered YAML actually differs from what was deployed.
func configRegenReason(configExists bool, storedTemplateHash, currentTemplateHash string) string {
	switch {
	case !configExists:
		return "config file missing"
	case currentTemplateHash == "":
		return ""
	case storedTemplateHash == "":
		return "template hash not yet tracked in state"
	case storedTemplateHash != currentTemplateHash:
		return "template inputs changed"
	default:
		return ""
	}
}

// runGenerateOnly regenerates every desired node's config YAML from the
// current patch templates without contacting any node. Deployed state is left
// untouched: the next reconcile compares the regenerated YAMLs against the
// recorded config hashes and plans gated per-node applies for any that differ.
func (app *App) runGenerateOnly(ctx context.Context, stateMgr *state.Manager) error {
	cfg := app.Cfg

	desired, err := stateMgr.LoadDesiredState(ctx)
	if err != nil {
		app.Logger.Error("failed to load desired state", zap.Error(err))
		return fmt.Errorf("load desired state: %w", err)
	}
	if len(desired) == 0 {
		app.Logger.Error("no nodes defined in desired state")
		return fmt.Errorf("no nodes defined in desired state - check your terraform.tfvars")
	}

	talosClient := talos.NewClient(cfg)
	talosClient.SetLogger(app.Logger)
	if app.Session != nil && app.Session.AuditLog != nil {
		talosClient.SetAuditLogger(app.Session.AuditLog)
	}

	vmids := make([]types.VMID, 0, len(desired))
	for vmid := range desired {
		vmids = append(vmids, vmid)
	}
	sort.Slice(vmids, func(i, j int) bool { return vmids[i] < vmids[j] })

	for _, vmid := range vmids {
		spec := desired[vmid]
		app.Logger.Info("regenerating node config",
			zap.Int("vmid", int(vmid)),
			zap.String("role", string(spec.Role)),
			zap.String("path", stateMgr.NodeConfigPath(vmid, spec.Role)))
		if _, err := talosClient.GenerateNodeConfig(ctx, spec, cfg.SecretsDir); err != nil {
			app.Logger.Error("failed to generate node config", zap.Int("vmid", int(vmid)), zap.Error(err))
			return fmt.Errorf("generate config for VMID %d: %w", vmid, err)
		}
	}

	app.Logger.Info("node configs regenerated - no nodes contacted",
		zap.Int("nodes", len(vmids)),
		zap.String("hint", "run 'talops reconcile' to plan gated applies for changed configs"))
	return nil
}

// updateSessionCounters refreshes the session counters from the current plan and deployed state.
// Called at the start of executePlan and again after bootstrap recovery rebuilds the plan.
func (app *App) updateSessionCounters(plan *types.ReconcilePlan, deployed *types.ClusterState) {
	if app.Session == nil {
		return
	}
	app.Session.ControlPlanes = len(deployed.ControlPlanes)
	app.Session.Workers = len(deployed.Workers)
	app.Session.AddedNodes = len(plan.AddControlPlanes) + len(plan.AddWorkers)
	app.Session.RemovedNodes = len(plan.RemoveControlPlanes) + len(plan.RemoveWorkers)
	app.Session.UpdatedConfigs = len(plan.UpdateConfigs)
	app.Session.BootstrapNeeded = plan.NeedsBootstrap
}

// executeBootstrap deploys the first control plane (if needed) and bootstraps etcd.
// Handle two cases:
//  1. Fresh bootstrap: deploy first CP from AddControlPlanes, then bootstrap etcd
//  2. Deferred bootstrap: CPs already deployed but etcd never bootstrapped (e.g. previous
//     run applied configs but crashed before etcd init) - bootstrap etcd on existing CP
//
// Returns the VMID of the bootstrapped node so Phase 3 can skip re-deploying it.
func (app *App) executeBootstrap(
	ctx context.Context,
	plan *types.ReconcilePlan,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
	live map[types.VMID]*types.LiveNode,
	stateMgr *state.Manager,
	scanner *discovery.Scanner,
	talosClient *talos.Client,
	audit func(string, string),
) (types.VMID, error) {
	cfg := app.Cfg

	// Before any config is sent: a first start skips every wait between nodes.
	if !cfg.DryRun {
		if err := app.refuseStartedCluster(ctx, app.removalAPI(talosClient), desired, deployed, live); err != nil {
			return 0, err
		}
	}

	app.Logger.Info("executing bootstrap")
	audit("BOOTSTRAP-START", fmt.Sprintf("control_planes=%d workers=%d", len(plan.AddControlPlanes), len(plan.AddWorkers)))

	// A recorded control plane may already run etcd, so one is never started on
	// another node while it is listed.
	if len(plan.AddControlPlanes) > 0 && len(deployed.ControlPlanes) == 0 {
		// Fresh bootstrap: deploy the first CP then bootstrap etcd on it
		firstVMID := plan.AddControlPlanes[0]
		spec := desired[firstVMID]

		if cfg.DryRun {
			app.Logger.Info("would bootstrap first control plane",
				zap.Int("vmid", int(firstVMID)),
				zap.String("name", spec.Name))
			deployed.BootstrapCompleted = true
			if err := stateMgr.Save(ctx, deployed); err != nil {
				app.Logger.Error("failed to save state after bootstrap", zap.Error(err))
				return firstVMID, fmt.Errorf("save state after bootstrap: %w", err)
			}
			return firstVMID, nil
		}

		newIP, err := app.deployNode(ctx, spec, live, deployed, stateMgr, scanner, talosClient)
		if err != nil {
			app.Logger.Error("bootstrap first control plane failed", zap.Int("vmid", int(firstVMID)), zap.Error(err))
			return 0, fmt.Errorf("bootstrap first CP: %w", err)
		}
		if err := app.bootstrapEtcdAndWait(ctx, talosClient, stateMgr, deployed, newIP, firstVMID); err != nil {
			return 0, err
		}

		deployed.BootstrapCompleted = true
		if err := stateMgr.Save(ctx, deployed); err != nil {
			app.Logger.Error("failed to save state after bootstrap", zap.Error(err))
			return firstVMID, fmt.Errorf("save state after bootstrap: %w", err)
		}

		// Wait for other CPs to join etcd (they will be deployed in Phase 3).
		// For a fresh bootstrap only the first CP is deployed here; the rest join later.
		// No quorum wait needed yet - Phase 3 handles the remaining CPs.
		return firstVMID, nil
	}

	// Deferred bootstrap: CPs already in deployed state but etcd was never initialized.
	// This happens when a previous run deployed Talos configs but failed before etcd bootstrap.
	if len(deployed.ControlPlanes) > 0 {
		firstCP := deployed.ControlPlanes[0]

		if cfg.DryRun {
			app.Logger.Info("would bootstrap etcd on existing first control plane",
				zap.Int("vmid", int(firstCP.VMID)))
			deployed.BootstrapCompleted = true
			if err := stateMgr.Save(ctx, deployed); err != nil {
				return firstCP.VMID, fmt.Errorf("save state after deferred bootstrap: %w", err)
			}
			return firstCP.VMID, nil
		}
		app.Logger.Info("bootstrapping etcd on already-deployed control plane",
			zap.String("ip", firstCP.IP.String()), zap.Int("vmid", int(firstCP.VMID)))

		if err := app.bootstrapEtcdAndWait(ctx, talosClient, stateMgr, deployed, firstCP.IP, firstCP.VMID); err != nil {
			return 0, err
		}

		deployed.BootstrapCompleted = true
		if err := stateMgr.Save(ctx, deployed); err != nil {
			return firstCP.VMID, fmt.Errorf("save state after deferred bootstrap: %w", err)
		}

		// In deferred mode, all CPs are already deployed with configs.
		// Wait for them to join etcd so we have quorum before K8s API starts.
		if len(deployed.ControlPlanes) > 1 {
			if err := talosClient.WaitForEtcdMembers(ctx, firstCP.IP, len(deployed.ControlPlanes), 3*time.Minute); err != nil {
				app.Logger.Warn("not all CPs joined etcd within timeout; continuing",
					zap.Int("expected", len(deployed.ControlPlanes)),
					zap.Error(err))
			}
		}

		return firstCP.VMID, nil
	}

	app.Logger.Warn("bootstrap requested but no control planes available")
	return 0, nil
}

// refuseStartedCluster stops a first start if etcd answers with members at the
// address of any control plane: the record is then wrong, and a run going by it
// would send configs to a running cluster without waiting for any node.
func (app *App) refuseStartedCluster(
	ctx context.Context,
	nodes removalTalos,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
	live map[types.VMID]*types.LiveNode,
) error {
	var addresses []net.IP
	add := func(ip net.IP) {
		if ip != nil && !slices.ContainsFunc(addresses, ip.Equal) {
			addresses = append(addresses, ip)
		}
	}
	for _, cp := range deployed.ControlPlanes {
		add(cp.IP)
	}
	for _, vmid := range slices.Sorted(maps.Keys(desired)) {
		if node, found := live[vmid]; found && desired[vmid].Role == types.RoleControlPlane {
			add(node.IP)
		}
	}
	// A machine not yet started, or still blank, does not answer this.
	for _, ip := range addresses {
		probeCtx, cancel := context.WithTimeout(ctx, controlPlaneProbeTimeout)
		members, err := nodes.GetEtcdMembers(probeCtx, ip)
		cancel()
		if err == nil && len(members) > 0 {
			return app.startedCluster(fmt.Sprintf("etcd at %s answers with %d member(s)", ip, len(members)))
		}
	}
	return ctx.Err()
}

func (app *App) startedCluster(answer string) error {
	record := filepath.Join("clusters", app.Cfg.ClusterName, "state", "bootstrap-state.json")
	return fmt.Errorf("the bootstrap record of cluster %q says it was never started, but %s. Nothing more was "+
		"sent, and no flag gets past this.\nIf this is the new cluster whose first start stopped, record that by "+
		"hand: follow \"A first start that stopped\" in terraform/README.md. It checks that this is that cluster "+
		"and ends with setting \"bootstrap_completed\": true in %s. Otherwise this is the wrong record or the "+
		"wrong cluster: restore the right record", app.Cfg.ClusterName, answer, record)
}

// bootstrapEtcdAndWait runs etcd bootstrap on a control plane and waits for it to be healthy.
func (app *App) bootstrapEtcdAndWait(
	ctx context.Context,
	talosClient *talos.Client,
	stateMgr *state.Manager,
	deployed *types.ClusterState,
	ip net.IP,
	vmid types.VMID,
) error {
	nodes := app.removalAPI(talosClient)
	// Saved first, as a run stopped from here on leaves a cluster that can only
	// be recognised by a record that names its node.
	if err := stateMgr.Save(ctx, deployed); err != nil {
		return fmt.Errorf("save state before starting etcd: %w", err)
	}
	app.Logger.Info("bootstrapping etcd on first control plane", zap.String("ip", ip.String()), zap.Int("vmid", int(vmid)))
	if err := nodes.BootstrapEtcd(ctx, ip); err != nil {
		if errors.Is(err, talos.ErrEtcdStarted) {
			return app.startedCluster(fmt.Sprintf("etcd at %s says it was already started", ip))
		}
		app.Logger.Error("etcd bootstrap failed", zap.String("ip", ip.String()), zap.Int("vmid", int(vmid)), zap.Error(err))
		return fmt.Errorf("bootstrap etcd: %w", err)
	}

	if err := nodes.WaitForEtcdHealthy(ctx, ip, 5*time.Minute); err != nil {
		app.Logger.Error("etcd health check timed out", zap.String("ip", ip.String()), zap.Int("vmid", int(vmid)), zap.Error(err))
		return fmt.Errorf("wait for etcd healthy: %w", err)
	}
	app.Logger.Info("first control plane ready (API + etcd)", zap.String("ip", ip.String()), zap.Int("vmid", int(vmid)))
	return nil
}

// deployNode handles the apply -> reboot -> wait -> hash flow for adding a node
func (app *App) deployNode(
	ctx context.Context,
	spec *types.NodeSpec,
	live map[types.VMID]*types.LiveNode,
	deployed *types.ClusterState,
	stateMgr *state.Manager,
	scanner *discovery.Scanner,
	talosClient *talos.Client,
) (net.IP, error) {
	vmid, role := spec.VMID, spec.Role
	node, ok := live[vmid]
	if !ok || node.IP == nil {
		// Retry IP discovery up to 3 times with 10s intervals - VMs may still be booting
		const maxRetries = 3
		for attempt := 1; attempt <= maxRetries; attempt++ {
			app.Logger.Info("VM not in live map, re-discovering",
				zap.Int("vmid", int(vmid)),
				zap.Int("attempt", attempt),
				zap.Int("max_attempts", maxRetries))
			if err := scanner.RepopulateARP(ctx); err != nil {
				app.Logger.Warn("ARP repopulation failed", zap.Error(err))
			}
			liveNodes, err := scanner.DiscoverVMs(ctx, []types.VMID{vmid})
			if err != nil {
				app.Logger.Error("failed to discover VM", zap.Int("vmid", int(vmid)), zap.Error(err))
			} else {
				node, ok = liveNodes[vmid]
				if ok && node.IP != nil {
					break
				}
			}
			if attempt < maxRetries {
				app.Logger.Info("VM IP not yet available, waiting before retry",
					zap.Int("vmid", int(vmid)),
					zap.Duration("wait", 10*time.Second))
				select {
				case <-ctx.Done():
					return nil, fmt.Errorf("context cancelled waiting for VM %d IP: %w", vmid, ctx.Err())
				case <-time.After(10 * time.Second):
				}
			}
		}
		if !ok || node == nil || node.IP == nil {
			app.Logger.Error("VM IP not discovered after retries", zap.Int("vmid", int(vmid)))
			return nil, fmt.Errorf("VM %d IP not discovered after %d attempts", vmid, maxRetries)
		}
	}

	configPath := stateMgr.NodeConfigPath(vmid, role)
	app.Logger.Info("applying config", zap.Int("vmid", int(vmid)), zap.String("role", string(role)))
	if app.Session != nil && app.Session.AuditLog != nil {
		app.Session.AuditLog.WriteEntry("APPLY-CONFIG", fmt.Sprintf("vmid=%d role=%s ip=%s", vmid, role, node.IP))
	}
	nodes := app.removalAPI(talosClient)
	proven := false
	proof := func(ctx context.Context, insecure bool) error {
		read := nodes.SystemUUID
		if insecure {
			read = nodes.MaintenanceSystemUUID
		}
		if err := app.proveMachine(ctx, vmid, node.IP, read); err != nil {
			return err
		}
		if !proven {
			// The machine may take the config even when what follows fails, so its
			// VMID stops counting as removed before it is sent.
			if err := stateMgr.ForgetRemoved(ctx, deployed, vmid); err != nil {
				return fmt.Errorf("save state before configuring VMID %d: %w", vmid, err)
			}
			proven = true
		}
		return nil
	}
	if err := nodes.ApplyConfigWithRetry(ctx, node.IP, configPath, role, 5, proof); err != nil {
		switch {
		case !proven:
			err = fmt.Errorf("%w\nNo config was sent to VMID %d. %s, then run `talops reconcile` again",
				unproven(err, vmid, node.IP), vmid, identityCheck(vmid, node.IP))
		case errors.Is(err, errIdentity):
			err = fmt.Errorf("%w\nAn earlier attempt sent VMID %d its config, so it may have it. %s, "+
				"then run `talops reconcile` again", err, vmid, identityCheck(vmid, node.IP))
		}
		app.Logger.Error("failed to apply config", zap.Int("vmid", int(vmid)), zap.String("role", string(role)), zap.Error(err))
		return nil, fmt.Errorf("apply config to %s %d: %w", role, vmid, err)
	}

	monitor := discovery.NewRebootMonitor(vmid, node.IP, node.MAC, scanner, app.Logger)
	newIP, err := monitor.WaitForReady(ctx, 5*time.Minute)
	if err != nil {
		app.Logger.Error("node reboot wait failed", zap.Int("vmid", int(vmid)), zap.String("role", string(role)), zap.Error(err))
		return nil, fmt.Errorf("wait for %s %d reboot: %w", role, vmid, err)
	}

	if err := talosClient.WaitForAPI(ctx, newIP); err != nil {
		app.Logger.Error("Talos API not reachable", zap.Int("vmid", int(vmid)), zap.String("role", string(role)), zap.Error(err))
		return nil, fmt.Errorf("wait for %s %d API: %w", role, vmid, err)
	}

	configHash, hashErr := talos.HashFile(configPath)
	if hashErr != nil {
		app.Logger.Warn("failed to hash config file", zap.Int("vmid", int(vmid)), zap.Error(hashErr))
	}
	templateHash, hashErr := talosClient.NodeTemplateHash(spec)
	if hashErr != nil {
		app.Logger.Warn("failed to compute template hash", zap.Int("vmid", int(vmid)), zap.Error(hashErr))
	}
	stateMgr.UpdateNodeState(deployed, vmid, newIP.String(), configHash, templateHash, role)

	app.Logger.Info("node deployed, Talos API responding", zap.Int("vmid", int(vmid)), zap.String("role", string(role)), zap.String("ip", newIP.String()))
	return newIP, nil
}

func (app *App) executePlan(
	ctx context.Context,
	plan *types.ReconcilePlan,
	desired map[types.VMID]*types.NodeSpec,
	deployed *types.ClusterState,
	live map[types.VMID]*types.LiveNode,
	stateMgr *state.Manager,
	scanner *discovery.Scanner,
	talosClient *talos.Client,
	k8sClient *kubectl.Client,
) (err error) {
	cfg := app.Cfg

	// A load-balancer push that reached only some instances does not stop the
	// plan: the instances that took it are serving the new backends, and
	// stopping here would strand a half-built cluster behind an outage the
	// group has already absorbed. It still fails the run, once everything else
	// is done, so the divergence is never the thing nobody noticed.
	var lbDivergence error
	// Only this run's removals: the VMs of earlier ones in `up` are gone by now.
	app.touched = nil
	defer func() {
		if err != nil {
			app.printRemovalRecovery("talops reconcile")
		}
		if err == nil {
			err = lbDivergence
		}
	}()

	// Populate session counters early so SUMMARY.txt has data even on error
	app.updateSessionCounters(plan, deployed)

	var bootstrappedVMID types.VMID

	audit := func(tag, msg string) {
		if app.Session != nil && app.Session.AuditLog != nil {
			app.Session.AuditLog.WriteEntry(tag, msg)
		}
	}

	// Phase 0: Bootstrap first CP if needed (or deferred etcd bootstrap on existing CP)
	if plan.NeedsBootstrap {
		vmid, err := app.executeBootstrap(ctx, plan, desired, deployed, live, stateMgr, scanner, talosClient, audit)
		if err != nil {
			return err
		}
		bootstrappedVMID = vmid
	}

	// Validate kubeconfig before any kubectl operations.
	// During reconciliation (not initial bootstrap), the kubeconfig may contain a stale
	// CA certificate if cluster secrets were regenerated. Re-fetch from Talos API if invalid.
	if deployed.BootstrapCompleted && !plan.NeedsBootstrap && !cfg.DryRun && len(deployed.ControlPlanes) > 0 {
		kubeconfigMgr := talos.NewKubeconfigManager(talosClient, app.Logger)
		if err := kubeconfigMgr.Verify(ctx, cfg.ClusterName); err != nil {
			app.Logger.Warn("kubeconfig validation failed, refreshing from Talos API",
				zap.String("cluster", cfg.ClusterName),
				zap.Error(err))
			audit("KUBECONFIG-REFRESH", fmt.Sprintf("reason=validation_failed cluster=%s", cfg.ClusterName))

			fetch := func(ctx context.Context, ip net.IP) error {
				return kubeconfigMgr.FetchAndMerge(ctx, ip, cfg.ClusterName, cfg.ControlPlaneEndpoint)
			}
			if fetchErr := app.renewLogin(ctx, app.removalAPI(talosClient), deployed.ControlPlanes, fetch); fetchErr != nil {
				// This is what recreated VMs look like, but also a short outage or
				// a broken client, and clearing the record of a running cluster
				// cannot be undone here.
				app.Logger.Warn("kubeconfig refresh failed", zap.Error(fetchErr))
				answering, unasked := app.answeringControlPlane(ctx, app.removalAPI(talosClient), deployed.ControlPlanes)
				if answering != nil {
					return fmt.Errorf("refresh kubeconfig: the bootstrap record is unchanged, and no rebuild "+
						"is offered because control plane %s answers. Fix the cause below and run "+
						"`talops reconcile` again. To repair one node meanwhile, check what its file in "+
						"clusters/%s/nodes changes with `talosctl -n <address> apply-config --file <file> --dry-run`, "+
						"then send it without --dry-run: %w", answering, cfg.ClusterName, fetchErr)
				}
				if len(unasked) > 0 {
					return fmt.Errorf("refresh kubeconfig: the bootstrap record is unchanged, and no rebuild "+
						"is offered because control plane VMID(s) %v could not be asked; give each its address in the "+
						"record and run `talops reconcile` again: %w", unasked, fetchErr)
				}
				if !app.confirmRebuild(ctx) {
					return fmt.Errorf("no recorded control plane answers, the bootstrap record is unchanged; "+
						"retry once one does, or, if the VMs were recreated, run `talops reconcile` without "+
						"--auto-approve and confirm the rebuild: %w", fetchErr)
				}

				// Preserve audit trail before clearing state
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

				deployed.BootstrapCompleted = false
				deployed.ControlPlanes = nil
				deployed.Workers = nil
				deployed.FirstControlPlane = 0

				// Rebuild the plan as a fresh bootstrap
				newPlan, rebuildErr := stateMgr.BuildReconcilePlan(ctx, desired, deployed, live)
				if rebuildErr != nil {
					return fmt.Errorf("rebuild plan for bootstrap recovery: %w", rebuildErr)
				}
				newPlan.NeedsBootstrap = true
				plan = newPlan
				app.Logger.Info("recovered to bootstrap mode",
					zap.Int("add_cps", len(plan.AddControlPlanes)),
					zap.Int("add_workers", len(plan.AddWorkers)))
				app.DisplayPlan(plan)

				// Update session counters to reflect the recovery plan
				app.updateSessionCounters(plan, deployed)

				// Execute bootstrap now - Phase 0 already passed, so we must run it here
				vmid, err := app.executeBootstrap(ctx, plan, desired, deployed, live, stateMgr, scanner, talosClient, audit)
				if err != nil {
					return err
				}
				bootstrappedVMID = vmid
			} else {
				if verifyErr := kubeconfigMgr.Verify(ctx, cfg.ClusterName); verifyErr != nil {
					app.Logger.Error("kubeconfig still invalid after refresh", zap.Error(verifyErr))
					return fmt.Errorf("kubeconfig verification after refresh: %w", verifyErr)
				}
				app.Logger.Info("kubeconfig refreshed successfully", zap.String("cluster", cfg.ClusterName))
			}
		}
	}

	if !cfg.DryRun {
		if err := requireAddresses(deployed, plan); err != nil {
			return err
		}
	}

	// Checked before any node is touched, so a refusal leaves workers in place too.
	if len(plan.RemoveControlPlanes) > 0 && len(deployed.ControlPlanes) > 0 && !cfg.DryRun {
		if _, err := checkControlPlaneRemoval(ctx, app.removalAPI(talosClient), deployed.ControlPlanes, plan.RemoveControlPlanes, nil); err != nil {
			app.Logger.Error("quorum safety check failed", zap.Error(err))
			return err
		}
		app.Logger.Info("quorum safety check passed",
			zap.Int("current_cps", len(deployed.ControlPlanes)),
			zap.Int("removing", len(plan.RemoveControlPlanes)))
	}

	if !cfg.DryRun {
		if err := app.identifyDeparting(ctx, k8sClient, app.removalAPI(talosClient), deployed, plan); err != nil {
			return err
		}
		// Every node to be reconfigured is vetted before the run changes any.
		for _, vmid := range plan.UpdateConfigs {
			ip := recordedIP(deployed, vmid)
			if _, wanted := desired[vmid]; !wanted || ip == nil {
				continue
			}
			if err := app.proveMachine(ctx, vmid, ip, app.removalAPI(talosClient).SystemUUID); err != nil {
				return fmt.Errorf("%w\nNo node was removed or reconfigured. %s. If the server is off, start its VM "+
					"or take it out of the tfvars. Then run `talops reconcile` again",
					unproven(err, vmid, ip), identityCheck(vmid, ip))
			}
		}
	}

	// A new config can reboot a node while one left cordoned takes no pods.
	if !cfg.DryRun && deployed.BootstrapCompleted && !plan.NeedsBootstrap {
		listed, err := k8sClient.GetParsedNodes(ctx)
		switch names := cordonedNodes(listed, deployed, slices.Concat(plan.RemoveControlPlanes, plan.RemoveWorkers)); {
		case len(names) > 0 && len(plan.UpdateConfigs) > 0:
			return fmt.Errorf("nothing was changed: %s. Then run `talops reconcile` again", app.cordonedWarning(names))
		case len(names) > 0:
			app.warn(app.cordonedWarning(names))
		case err != nil:
			app.Logger.Warn("could not look for cordoned nodes", zap.Error(err))
		}
	}

	// Checked here, after the login to the cluster is known to work.
	if !cfg.DryRun && deployed.BootstrapCompleted && !plan.NeedsBootstrap && configuresNodes(plan) {
		if err := app.checkKubernetesVersion(ctx, k8sClient, deployed, plan); err != nil {
			return err
		}
	}

	// Taken before the record shrinks: a node whose deletion failed is still listed.
	recorded := recordedAddresses(deployed)
	var removed []types.VMID
	const next = "Fix the cause and run `talops reconcile` again."

	// Phase 1: Remove workers
	if len(plan.RemoveWorkers) > 0 {
		app.Logger.Info("removing workers", zap.Int("count", len(plan.RemoveWorkers)))
		audit("REMOVE-WORKERS", fmt.Sprintf("count=%d vmids=%v", len(plan.RemoveWorkers), plan.RemoveWorkers))

		for _, vmid := range plan.RemoveWorkers {
			var progress removalProgress
			stop := func(err error) error { return app.removalStopped(err, removed, vmid, progress, next) }
			if err := ctx.Err(); err != nil {
				return stop(fmt.Errorf("node removal interrupted: %w", err))
			}
			if cfg.DryRun {
				app.Logger.Info("would remove worker", zap.Int("vmid", int(vmid)))
				continue
			}

			var nodeIP net.IP
			for _, w := range deployed.Workers {
				if w.VMID == vmid {
					nodeIP = w.IP
					break
				}
			}

			if nodeIP != nil {
				if err := app.removeNodeFromCluster(ctx, k8sClient, app.removalAPI(talosClient), vmid, nodeIP, recorded, nil, &progress); err != nil {
					return stop(err)
				}
			}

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
	}

	// Phase 2: Remove control planes (with quorum check)
	if len(plan.RemoveControlPlanes) > 0 {
		app.Logger.Info("removing control planes", zap.Int("count", len(plan.RemoveControlPlanes)))
		audit("REMOVE-CPS", fmt.Sprintf("count=%d vmids=%v", len(plan.RemoveControlPlanes), plan.RemoveControlPlanes))

		for i, vmid := range plan.RemoveControlPlanes {
			var progress removalProgress
			stop := func(err error) error { return app.removalStopped(err, removed, vmid, progress, next) }
			if err := ctx.Err(); err != nil {
				return stop(fmt.Errorf("node removal interrupted: %w", err))
			}
			if cfg.DryRun {
				app.Logger.Info("would remove control plane", zap.Int("vmid", int(vmid)))
				continue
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
					return checkControlPlaneRemoval(ctx, app.removalAPI(talosClient), deployed.ControlPlanes, plan.RemoveControlPlanes[i:], nil)
				}
				if err := app.removeNodeFromCluster(ctx, k8sClient, app.removalAPI(talosClient), vmid, nodeIP, recorded, quorum, &progress); err != nil {
					return stop(err)
				}
			}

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
	}

	// Phase 3: Add remaining control planes (sequential for etcd safety)
	if len(plan.AddControlPlanes) > 0 {
		app.Logger.Info("adding control planes", zap.Int("count", len(plan.AddControlPlanes)))
		audit("ADD-CPS", fmt.Sprintf("count=%d vmids=%v", len(plan.AddControlPlanes), plan.AddControlPlanes))

		for _, vmid := range plan.AddControlPlanes {
			if plan.NeedsBootstrap && vmid == bootstrappedVMID {
				continue
			}

			spec := desired[vmid]

			if cfg.DryRun {
				app.Logger.Info("would add control plane",
					zap.Int("vmid", int(vmid)),
					zap.String("name", spec.Name),
				)
				continue
			}

			if _, err := app.deployNode(ctx, spec, live, deployed, stateMgr, scanner, talosClient); err != nil {
				app.saveAfterRefusal(ctx, stateMgr, deployed, err)
				app.Logger.Error("failed to add control plane", zap.Int("vmid", int(vmid)), zap.Error(err))
				return fmt.Errorf("add CP %d: %w", vmid, err)
			}
		}
	}

	// Phase 4: Update HAProxy config
	// Always update when CPs exist - CP IPs may change during reboots (DHCP)
	// even when no CP membership change occurred.
	if err := app.updateHAProxy(ctx, cfg, deployed, stateMgr); err != nil {
		if !isHAProxyDivergence(err) {
			return err
		}
		lbDivergence = err
	}

	// Phase 5: Fetch kubeconfig after bootstrap
	if plan.NeedsBootstrap && deployed.BootstrapCompleted && !cfg.DryRun {
		app.EnsureEndpointResolvable()

		kubeconfigMgr := talos.NewKubeconfigManager(talosClient, app.Logger)
		if len(deployed.ControlPlanes) > 0 {
			cpIP := deployed.ControlPlanes[0].IP

			// Wait for K8s API to accept connections. After etcd bootstrap the API
			// server can take 1-3 minutes to start (needs etcd quorum, scheduler,
			// controller-manager initialization).
			if err := kubeconfigMgr.WaitForKubernetesAPI(ctx, cpIP, 5*time.Minute); err != nil {
				app.Logger.Warn("Kubernetes API did not become reachable within timeout",
					zap.String("ip", cpIP.String()),
					zap.Error(err))
				// Non-fatal: kubeconfig fetch will fail below but we continue
			}

			// Retry kubeconfig fetch - even after the API port opens, the first
			// attempt can race with TLS certificate provisioning.
			var kubeconfigFetched bool
			const maxFetchAttempts = 3
			for attempt := 1; attempt <= maxFetchAttempts; attempt++ {
				if err := kubeconfigMgr.FetchAndMerge(ctx, cpIP, cfg.ClusterName, cfg.ControlPlaneEndpoint); err != nil {
					app.Logger.Warn("kubeconfig fetch attempt failed",
						zap.Int("attempt", attempt),
						zap.Int("max_attempts", maxFetchAttempts),
						zap.Error(err))
					if attempt < maxFetchAttempts {
						select {
						case <-ctx.Done():
							break
						case <-time.After(15 * time.Second):
						}
					}
					continue
				}
				kubeconfigFetched = true
				break
			}

			if kubeconfigFetched {
				if err := kubeconfigMgr.Verify(ctx, cfg.ClusterName); err != nil {
					app.Logger.Warn("kubeconfig verification failed after fetch", zap.Error(err))
				}
			} else {
				app.Logger.Warn("kubeconfig fetch failed after all attempts (can retry with 'talops reconcile')")
			}
		}

		// talosctl config is updated after Phase 8 for all reconcile runs
	}

	// Phase 6: Add workers (parallel, max 3 concurrent)
	if len(plan.AddWorkers) > 0 {
		app.Logger.Info("adding workers", zap.Int("count", len(plan.AddWorkers)))
		audit("ADD-WORKERS", fmt.Sprintf("count=%d vmids=%v", len(plan.AddWorkers), plan.AddWorkers))

		g, gctx := errgroup.WithContext(ctx)
		sem := make(chan struct{}, 3)

		for _, vmid := range plan.AddWorkers {
			vmid, spec := vmid, desired[vmid]

			g.Go(func() error {
				sem <- struct{}{}
				defer func() { <-sem }()

				select {
				case <-gctx.Done():
					return gctx.Err()
				default:
				}

				if cfg.DryRun {
					app.Logger.Info("would add worker",
						zap.Int("vmid", int(vmid)),
						zap.String("name", spec.Name))
					return nil
				}

				if _, err := app.deployNode(gctx, spec, live, deployed, stateMgr, scanner, talosClient); err != nil {
					return fmt.Errorf("add worker %d: %w", vmid, err)
				}
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			app.saveAfterRefusal(ctx, stateMgr, deployed, err)
			app.Logger.Error("worker deployment failed", zap.Error(err))
			return err
		}
	}

	// Phase 6b: Wait for newly added nodes to reach Ready
	newNodeVMIDs := append(plan.AddControlPlanes, plan.AddWorkers...)
	if len(newNodeVMIDs) > 0 && !cfg.DryRun && deployed.BootstrapCompleted {
		app.Logger.Info("waiting for new nodes to become Ready", zap.Int("count", len(newNodeVMIDs)))
		const nodeReadyTimeout = 5 * time.Minute

		for _, vmid := range newNodeVMIDs {
			// Skip the bootstrapped CP (already handled by etcd health wait)
			if plan.NeedsBootstrap && vmid == bootstrappedVMID {
				continue
			}

			var nodeIP net.IP
			for _, cp := range deployed.ControlPlanes {
				if cp.VMID == vmid {
					nodeIP = cp.IP
					break
				}
			}
			if nodeIP == nil {
				for _, w := range deployed.Workers {
					if w.VMID == vmid {
						nodeIP = w.IP
						break
					}
				}
			}
			if nodeIP == nil {
				app.Logger.Warn("cannot wait for node readiness: IP not in deployed state", zap.Int("vmid", int(vmid)))
				continue
			}

			nodeName, err := k8sClient.GetNodeNameByIP(ctx, nodeIP)
			if err != nil {
				app.Logger.Warn("cannot resolve node name for readiness wait", zap.Int("vmid", int(vmid)), zap.Error(err))
				continue
			}

			if err := k8sClient.WaitForNodeReady(ctx, nodeName, nodeReadyTimeout); err != nil {
				app.Logger.Warn("node readiness wait timed out", zap.Int("vmid", int(vmid)), zap.String("node", nodeName), zap.Error(err))
			} else {
				app.Logger.Info("node is Ready", zap.Int("vmid", int(vmid)), zap.String("node", nodeName))
			}
		}
	}

	// Phase 6c: Re-update HAProxy with workers included in ingress backends
	// Phase 4 runs before workers are deployed so IngressNodes only has CPs.
	// Now that workers are deployed and ready, re-generate to include them.
	if len(plan.AddWorkers) > 0 && !cfg.DryRun && len(deployed.ControlPlanes) > 0 {
		err := app.updateHAProxy(ctx, cfg, deployed, stateMgr)
		switch {
		case err == nil:
			// This push carries everything Phase 4's did and more, so landing
			// it on every instance settles a divergence left there.
			lbDivergence = nil
			app.Logger.Info("HAProxy updated with worker ingress nodes", zap.Int("ingressNodes", len(deployed.Workers)))
		case isHAProxyDivergence(err):
			lbDivergence = err
		default:
			return fmt.Errorf("HAProxy update (post-worker) failed: %w", err)
		}
	}

	// Phase 7: Update configs
	if len(plan.UpdateConfigs) > 0 {
		app.Logger.Info("updating configurations", zap.Int("count", len(plan.UpdateConfigs)))
		if cfg.DryRun {
			for _, vmid := range plan.UpdateConfigs {
				app.Logger.Info("would update config", zap.Int("vmid", int(vmid)))
			}
		} else if err := app.updateConfigs(ctx, plan, desired, deployed, stateMgr, talosClient, k8sClient); err != nil {
			return err
		}
	}

	// Phase 8: Save final state
	if !cfg.DryRun {
		deployed.Timestamp = time.Now()
		if err := stateMgr.Save(ctx, deployed); err != nil {
			app.Logger.Error("failed to save final state", zap.Error(err))
			return fmt.Errorf("save state: %w", err)
		}
	}

	// Phase 9: Configure talosctl endpoints/nodes and merge into ~/.talos/config
	if !cfg.DryRun && deployed.BootstrapCompleted && len(deployed.ControlPlanes) > 0 {
		app.ConfigureTalosctl(deployed)
	}

	// Phase 10: Post-reconciliation verification
	if !cfg.DryRun && deployed.BootstrapCompleted {
		app.VerifyCluster(ctx, talosClient, k8sClient, deployed)
	}

	// Phase 11: Sweep stale K8s node objects
	if deployed.BootstrapCompleted {
		deleted, err := app.SweepStaleNodes(ctx, k8sClient, desired, deployed)
		if err != nil {
			app.Logger.Warn("stale node sweep completed with errors", zap.Error(err))
		}
		if deleted > 0 {
			action := "deleted"
			if cfg.DryRun {
				action = "would delete"
			}
			app.Logger.Info("stale node sweep complete",
				zap.String("action", action),
				zap.Int("count", deleted))
			audit("SWEEP-STALE-NODES", fmt.Sprintf("action=%s count=%d", action, deleted))
		}
	}

	// Update session counters with final deployed state
	if app.Session != nil {
		app.Session.ControlPlanes = len(deployed.ControlPlanes)
		app.Session.Workers = len(deployed.Workers)
	}

	return nil
}

// recordedIP is the address the record has for a node in use, nil if none.
func recordedIP(deployed *types.ClusterState, vmid types.VMID) net.IP {
	for _, node := range slices.Concat(deployed.ControlPlanes, deployed.Workers) {
		if node.VMID == vmid && node.IP != nil {
			return node.IP
		}
	}
	return nil
}

// saveAfterRefusal records the nodes already configured when one is refused.
func (app *App) saveAfterRefusal(ctx context.Context, stateMgr *state.Manager, deployed *types.ClusterState, err error) {
	if !errors.Is(err, errIdentity) {
		return
	}
	if saveErr := stateMgr.Save(ctx, deployed); saveErr != nil {
		app.Logger.Warn("failed to save state", zap.Error(saveErr))
	}
}

// answeringControlPlane returns the first recorded control plane that answers,
// or those that could not be asked. Each has its own time limit, so one that
// hangs does not speak for the rest.
func (app *App) answeringControlPlane(ctx context.Context, nodes removalTalos, recorded []types.NodeState) (net.IP, []types.VMID) {
	var unasked []types.VMID
	for _, cp := range recorded {
		if cp.IP != nil && controlPlaneAnswers(ctx, nodes, cp.IP) {
			return cp.IP, nil
		}
		if cp.IP == nil || ctx.Err() != nil {
			unasked = append(unasked, cp.VMID)
		}
	}
	return nil, unasked
}

// controlPlaneProbeTimeout bounds each question to a control plane.
var controlPlaneProbeTimeout = 10 * time.Second

// controlPlaneAnswers reports whether the control plane serves the Kubernetes
// API or answers an authenticated Talos call. The Talos port alone says nothing:
// a recreated VM listens on it too, but does not hold this cluster's certificates.
func controlPlaneAnswers(ctx context.Context, nodes removalTalos, ip net.IP) bool {
	probe := func(ask func(context.Context) error) bool {
		ctx, cancel := context.WithTimeout(ctx, controlPlaneProbeTimeout)
		defer cancel()
		return ask(ctx) == nil
	}
	return probe(func(ctx context.Context) error {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), "6443"))
		if err == nil {
			_ = conn.Close()
		}
		return err
	}) || probe(func(ctx context.Context) error {
		_, err := nodes.GetEtcdMembers(ctx, ip)
		return err
	}) || probe(func(ctx context.Context) error {
		_, err := nodes.NodeVersion(ctx, ip)
		return err
	})
}

// confirmRebuild asks whether to forget the recorded cluster and bootstrap a new
// one. --auto-approve does not answer it.
func (app *App) confirmRebuild(ctx context.Context) bool {
	if ctx.Err() != nil || app.Cfg.AutoApprove {
		return false
	}
	return app.PromptConfirm(fmt.Sprintf("\nNo recorded control plane answers. Clear the bootstrap record of cluster %q "+
		"and bootstrap it anew? Only for recreated VMs. [y/N]: ", app.Cfg.ClusterName))
}

// updateHAProxy regenerates and pushes the HAPRoxy config for the current
// deployed state. It is a no-op when no control planes exist. In dry-run mode
// it logs the intent without making changes.
func (app *App) updateHAProxy(
	ctx context.Context,
	cfg *types.Config,
	deployed *types.ClusterState,
	stateMgr *state.Manager,
) error {
	if len(deployed.ControlPlanes) == 0 {
		return nil
	}

	if cfg.DryRun {
		app.Logger.Info("would update HAProxy configuration", zap.Int("backends", len(deployed.ControlPlanes)))
		return nil
	}

	configStr, err := app.pushHAProxyConfig(ctx, cfg, deployed)
	if err != nil {
		return err
	}

	// Recorded on the same state object the caller saves, so a later reconcile
	// can report what talops last pushed without an SSH round-trip.
	deployed.HAProxyConfigHash = haproxy.Hash(configStr)
	if stateMgr != nil {
		if err := stateMgr.Save(ctx, deployed); err != nil {
			app.Logger.Warn("could not record HAProxy config hash", zap.Error(err))
		}
	}
	return nil
}

// pushHAProxyConfig renders and installs the config through the validated,
// auto-rollback path, on every declared instance. Both reconcile and
// `talops haproxy apply` go through the same install path, so a fix to one is
// a fix to both.
func (app *App) pushHAProxyConfig(
	ctx context.Context,
	cfg *types.Config,
	deployed *types.ClusterState,
) (string, error) {
	haproxyConfig := haproxy.ConfigFromClusterState(cfg, deployed)
	configStr, err := haproxyConfig.Generate()
	if err != nil {
		app.Logger.Error("failed to generate HAProxy", zap.Error(err))
		return "", fmt.Errorf("generate HAProxy config: %w", err)
	}

	group, err := haproxy.ResolveGroup(cfg, "")
	if err != nil {
		return "", fmt.Errorf("resolve HAProxy instances: %w", err)
	}

	outcomes := haproxy.PushToAll(ctx, group.Instances, func(inst haproxy.Instance) (haproxy.Pusher, error) {
		client := app.createHAProxyClientFor(cfg, inst.Host)
		if client == nil {
			app.Logger.Error("HAProxy SSH auth not configured (no key file and no SSH agent)")
			return nil, fmt.Errorf("HAProxy SSH auth not configured: set --ssh-key, --haproxy-ssh-key, or ensure SSH_AUTH_SOCK is available")
		}
		return client, nil
	}, configStr)

	for _, o := range outcomes {
		if o.Err != nil {
			app.Logger.Error("HAProxy update failed",
				zap.String("host", o.Instance.Host),
				zap.String("user", cfg.HAProxyLoginUser),
				zap.Error(o.Err))
		}
	}

	if err := haproxy.PushError(outcomes); err != nil {
		if isHAProxyDivergence(err) {
			return "", err
		}
		return "", fmt.Errorf("HAProxy update failed: %w", err)
	}
	return configStr, nil
}

func isHAProxyDivergence(err error) bool {
	var divergent *haproxy.DivergenceError
	return errors.As(err, &divergent)
}

// preflightHAProxy checks SSH to the load balancer before any work starts.
// With several instances it fails only when none answers: one being down is
// what the group is for, and refusing to reconcile then would make the cluster
// unmanageable during exactly the outage it is meant to ride out.
func (app *App) preflightHAProxy(cfg *types.Config) error {
	group, err := haproxy.ResolveGroup(cfg, "")
	if err != nil {
		return fmt.Errorf("HAProxy preflight: %w", err)
	}

	reachable := 0
	var lastErr error
	for _, inst := range group.Instances {
		client := app.createHAProxyClientFor(cfg, inst.Host)
		if client == nil {
			return nil
		}
		app.Logger.Info("preflight: checking HAProxy SSH connectivity",
			zap.String("host", inst.Host),
			zap.String("user", cfg.HAProxyLoginUser))
		if err := client.CheckConnectivity(); err != nil {
			app.Logger.Error("preflight: HAProxy SSH connectivity check failed",
				zap.String("host", inst.Host),
				zap.String("user", cfg.HAProxyLoginUser),
				zap.Error(err))
			lastErr = fmt.Errorf("HAProxy SSH preflight failed (fix SSH auth to %s@%s or use --skip-preflight): %w",
				cfg.HAProxyLoginUser, inst.Host, err)
			continue
		}
		reachable++
	}

	if reachable == 0 && lastErr != nil {
		return lastErr
	}
	if lastErr != nil {
		app.Logger.Warn("preflight: continuing with an HAProxy instance unreachable; the push will report it",
			zap.Int("reachable", reachable), zap.Int("instances", len(group.Instances)))
		return nil
	}
	app.Logger.Info("preflight: HAProxy SSH connectivity OK")
	return nil
}

// createHAProxyClientFor builds an HAProxy SSH client with the best available auth method.
// Tries, in order: explicit haproxy key, proxmox key (with agent fallback), agent-only.
// Returns nil if no auth method is available.
func (app *App) createHAProxyClientFor(cfg *types.Config, host string) *haproxy.Client {
	client := haproxy.NewClient(cfg.HAProxyLoginUser, host, app.Logger, cfg.InsecureSSH)

	haproxyKeyPath := cfg.HAProxySSHKeyPath
	if haproxyKeyPath == "" {
		haproxyKeyPath = cfg.ProxmoxSSHKeyPath
	}

	if haproxyKeyPath != "" {
		if err := client.SetPrivateKey(haproxyKeyPath); err != nil {
			app.Logger.Warn("failed to load SSH key for HAProxy, trying SSH agent",
				zap.String("key_path", haproxyKeyPath),
				zap.Error(err))
			if !client.SetSSHAgent() {
				app.Logger.Error("no SSH auth available for HAProxy",
					zap.String("key_path", haproxyKeyPath),
					zap.String("host", host))
				return nil
			}
		}
		return client
	}

	// No key path configured - try SSH agent only
	if client.SetSSHAgent() {
		return client
	}
	return nil
}
