package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/app"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/state"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

var version = "dev"

// Execute builds the root command, runs it, and returns any error.
func Execute() error {
	a := app.New(version)

	var runErr error
	defer func() {
		a.Close(runErr)
	}()

	rootCmd := newRootCmd(a)
	// Printed here instead, after the run's files are written: the print blocks
	// for as long as a paused pager does.
	rootCmd.SilenceErrors = true
	runErr = rootCmd.Execute()
	a.Close(runErr)
	a.Session = nil // prevent double-close in defer
	if runErr != nil {
		rootCmd.PrintErrln(rootCmd.ErrPrefix(), runErr.Error())
		return runErr
	}
	return nil
}

// newRootCmd builds the full command tree around a, so a test can run a
// subcommand through the same persistent hooks the binary does.
func newRootCmd(a *app.App) *cobra.Command {
	var allowStaleVault bool
	var fetchVault bool

	rootCmd := &cobra.Command{
		Use:   "talops",
		Short: "Provision and operate the jdwlabs infrastructure",
		Long: `talops covers four areas: Terraform provisioning of every VM (` + "`infra`" + `), the
Talos cluster's own lifecycle (` + "`bootstrap`" + `, ` + "`reconcile`" + `, ` + "`upgrade`" + `, ` + "`upgrade-k8s`" + `, ` + "`status`" + `, ...),
and the two hosts it converges outside that cluster — the HAProxy load
balancer (` + "`haproxy`" + `) and the vLLM GPU host (` + "`vllm`" + `).`,
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// Anchor to the repo root first so clusters/, terraform/, and the
			// vault resolve identically regardless of the invocation directory.
			if err := a.AnchorToRepoRoot(cmd); err != nil {
				return err
			}
			if err := a.InitConfig(cmd); err != nil {
				return err
			}
			if err := a.InitSession(cmd); err != nil {
				return err
			}
			// Decrypt the committed vault into the plaintext working files
			// before anything reads them (tfvars first, so path resolution
			// below can find a freshly hydrated terraform.tfvars).
			// A previewed add-device re-keys nothing, so it has no use for
			// plaintext copies and must not leave them on disk.
			if !isDryRunAddDevice(cmd, a.Cfg.DryRun) {
				if err := a.HydrateSecrets(); err != nil {
					return err
				}
			}
			a.MarkReadOnly(cmd)
			if err := a.CheckVaultGit(allowStaleVault, fetchVault); err != nil {
				return err
			}
			a.ResolveAllPaths()
			// Scaffold the per-cluster .gitignore only now that the cluster
			// name is final (flag/env/tfvars all merged).
			a.EnsureClusterScaffold(cmd)
			return nil
		},
	}

	cfg := a.Cfg

	// Global flags
	rootCmd.PersistentFlags().StringVarP(&cfg.ClusterName, "cluster", "c", types.DefaultClusterName, "Cluster name")
	rootCmd.PersistentFlags().StringVarP(&cfg.TerraformTFVars, "tfvars", "t", "terraform.tfvars", "Path to terraform.tfvars")
	rootCmd.PersistentFlags().BoolVarP(&cfg.AutoApprove, "auto-approve", "a", false, "Skip confirmations")
	rootCmd.PersistentFlags().BoolVarP(&cfg.DryRun, "dry-run", "d", false, "Simulate only")
	rootCmd.PersistentFlags().BoolVarP(&cfg.SkipPreflight, "skip-preflight", "s", false, "Skip connectivity checks")
	rootCmd.PersistentFlags().BoolVar(&cfg.AllowPartial, "allow-partial-discovery", false, "Continue when discovery finds fewer nodes than desired (default: abort)")
	rootCmd.PersistentFlags().StringVarP(&cfg.LogLevel, "log-level", "l", "info", "Log level (debug, info, warn, error)")
	rootCmd.PersistentFlags().StringVarP(&cfg.ProxmoxSSHKeyPath, "ssh-key", "k", cfg.ProxmoxSSHKeyPath, "Path to SSH private key")
	rootCmd.PersistentFlags().BoolVarP(&cfg.ForceReconfigure, "force-reconfigure", "f", false, "Force reconfigure all nodes")
	rootCmd.PersistentFlags().StringVar(&cfg.LogDir, "log-dir", cfg.LogDir, "Log directory")
	rootCmd.PersistentFlags().BoolVar(&cfg.NoColor, "no-color", cfg.NoColor, "Disable colored output")
	rootCmd.PersistentFlags().StringVar(&cfg.ControlPlaneEndpoint, "control-plane-endpoint", "", "Control plane endpoint (e.g., cluster.example.com)")
	rootCmd.PersistentFlags().StringVar(&cfg.KubernetesVersion, "kubernetes-version", "", "Kubernetes version (e.g., v1.37.1)")
	rootCmd.PersistentFlags().StringVar(&cfg.TalosVersion, "talos-version", "", "Talos version (e.g., v1.14.4)")
	rootCmd.PersistentFlags().StringVar(&cfg.InstallerImage, "installer-image", "", "Talos installer image")
	rootCmd.PersistentFlags().StringVar(&cfg.HAProxyLoginUser, "haproxy-user", "", "HAProxy SSH login user")
	rootCmd.PersistentFlags().StringVar(&cfg.HAProxySSHKeyPath, "haproxy-ssh-key", "", "Path to SSH private key for HAProxy (defaults to --ssh-key)")
	rootCmd.PersistentFlags().StringVar(&cfg.HAProxyStatsUser, "haproxy-stats-user", "", "HAProxy stats username")
	rootCmd.PersistentFlags().StringVar(&cfg.HAProxyStatsPassword, "haproxy-stats-password", "", "HAProxy stats password")
	rootCmd.PersistentFlags().IntVar(&cfg.IngressHTTPNodePort, "ingress-http-nodeport", 0, "Ingress HTTP NodePort (HAProxy :80 backend)")
	rootCmd.PersistentFlags().IntVar(&cfg.IngressTLSNodePort, "ingress-tls-nodeport", 0, "Ingress TLS NodePort (HAProxy :443 backend)")
	rootCmd.PersistentFlags().BoolVar(&cfg.InsecureSSH, "insecure-ssh", false, "Skip SSH host key verification (INSECURE)")
	rootCmd.PersistentFlags().StringVar(&cfg.TerraformDir, "terraform-dir", "", "Directory containing Terraform files (default: auto-detect)")
	rootCmd.PersistentFlags().StringVar(&cfg.PatchDir, "patch-dir", "", "Directory for patch template overrides")
	rootCmd.PersistentFlags().BoolVar(&allowStaleVault, "allow-stale-vault", false, "Operate even if the local branch is behind upstream (vault may be stale)")
	rootCmd.PersistentFlags().BoolVar(&fetchVault, "fetch", false, "Run git fetch before the stale-vault check for an accurate behind-count")

	rootCmd.AddCommand(
		bootstrapCmd(a),
		reconcileCmd(a),
		statusCmd(a),
		resetCmd(a),
		infraCmd(a),
		haproxyCmd(a),
		vllmCmd(a),
		upCmd(a),
		downCmd(a),
		pruneNodesCmd(a),
		upgradeCmd(a),
		upgradeK8sCmd(a),
		secretsCmd(a),
		versionCmd(version),
	)

	return rootCmd
}

func isDryRunAddDevice(cmd *cobra.Command, dryRun bool) bool {
	return dryRun && cmd.Name() == "add-device" && cmd.Parent() != nil && cmd.Parent().Name() == "secrets"
}

func bootstrapCmd(a *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "bootstrap",
		Short: "Initial cluster deployment",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			return a.RunReconcile(ctx)
		},
	}
}

func reconcileCmd(a *app.App) *cobra.Command {
	var planMode bool
	var generateOnly bool
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Reconcile cluster with terraform.tfvars",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()

			if planMode {
				a.Cfg.PlanMode = true
				a.Cfg.DryRun = true
			}
			if generateOnly {
				a.Cfg.GenerateOnly = true
			}

			return a.RunReconcile(ctx)
		},
	}
	cmd.Flags().BoolVarP(&planMode, "plan", "p", false, "Show changes without applying")
	cmd.Flags().BoolVar(&generateOnly, "generate-only", false, "Regenerate node config YAMLs from templates without contacting nodes")
	cmd.Flags().StringVar(&a.Cfg.ReconcileNodes, "nodes", "",
		"Comma-separated addresses of the only nodes to give new configs (default: all that have one)")
	allowFailedDrainFlag(cmd, a)
	return cmd
}

func allowFailedDrainFlag(cmd *cobra.Command, a *app.App) {
	cmd.Flags().BoolVar(&a.Cfg.AllowFailedDrain, "allow-failed-drain", false,
		"Remove or destroy a node even if draining it fails (not implied by --force or --auto-approve)")
	cmd.Flags().DurationVar(&a.Cfg.DrainTimeout, "drain-timeout", kubectl.DefaultDrainTimeout,
		"How long to wait for the pods of each drained node to leave")
}

func statusCmd(a *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show current cluster status",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			return a.RunStatus(ctx)
		},
	}
}

func resetCmd(a *app.App) *cobra.Command {
	var purgeVault bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Reset cluster state",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Load terraform extras so cluster name is resolved from tfvars
			stateMgr := state.NewManager(a.Cfg, a.Logger)
			if err := stateMgr.ResolveTFVarsPath(); err != nil {
				a.Logger.Warn("could not locate terraform.tfvars", zap.Error(err))
			}
			if err := stateMgr.LoadTerraformExtras(context.Background()); err != nil {
				a.Logger.Warn("could not load terraform extras", zap.String("path", a.Cfg.TerraformTFVars), zap.Error(err))
			}

			clusterDir := filepath.Join("clusters", a.Cfg.ClusterName)
			prompt := fmt.Sprintf("Are you sure you want to reset cluster %q (%s)? [y/N]: ", a.Cfg.ClusterName, clusterDir)
			if purgeVault {
				prompt = fmt.Sprintf("Reset cluster %q AND DELETE its encrypted vault (%s)? This destroys the only backup of the Talos secrets. [y/N]: ",
					a.Cfg.ClusterName, filepath.Join(clusterDir, "vault"))
			}
			if !a.Cfg.AutoApprove {
				if !a.PromptConfirm(prompt) {
					return nil
				}
			}

			// Remove the plaintext working state. The encrypted vault/ is
			// preserved unless --purge-vault is given, so a reset does not
			// destroy the recoverable secrets bundle.
			if purgeVault {
				if err := os.RemoveAll(clusterDir); err != nil {
					a.Logger.Error("Remove cluster failed", zap.Error(err))
					return fmt.Errorf("remove cluster dir: %w", err)
				}
			} else {
				entries, err := os.ReadDir(clusterDir)
				if err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("read cluster dir: %w", err)
				}
				for _, e := range entries {
					if e.Name() == "vault" {
						continue
					}
					path := filepath.Join(clusterDir, e.Name())
					if err := os.RemoveAll(path); err != nil {
						a.Logger.Error("Remove failed", zap.String("path", path), zap.Error(err))
						return fmt.Errorf("remove %s: %w", path, err)
					}
				}
			}
			a.Logger.Info("Reset cluster", zap.String("clusterDir", clusterDir), zap.Bool("purge_vault", purgeVault))
			return nil
		},
	}
	cmd.Flags().BoolVar(&purgeVault, "purge-vault", false, "Also delete the encrypted vault (destroys the secrets backup)")
	return cmd
}

func infraCmd(a *app.App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "infra",
		Short: "Manage infrastructure (Terraform VM provisioning)",
	}

	cmd.PersistentFlags().BoolVar(&a.Cfg.SkipBackup, "skip-backup", false, "Skip backup creation before operations")

	cmd.AddCommand(
		infraDeployCmd(a),
		infraDestroyCmd(a),
		infraPlanCmd(a),
		infraStatusCmd(a),
		infraCleanupCmd(a),
	)

	return cmd
}

func infraDeployCmd(a *app.App) *cobra.Command {
	var skipPlan bool

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy or update cluster infrastructure",
		Long: `Plan the infrastructure with Terraform and apply it. Use 'talops up' to take
nodes out of the cluster. A plan may replace one worker of a bootstrapped
cluster, which is drained and removed first; 'talops reconcile' then adds it.

A plan that destroys or replaces a control plane VM of a bootstrapped cluster
is refused unless etcd keeps its quorum without that member. A plan that
updates, replaces or deletes more than one Talos VM or load balancer VM, or one
of each, is refused.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()

			tfDir, err := a.ResolveTerraformDir()
			if err != nil {
				return err
			}
			return a.RunInfraDeploy(ctx, tfDir, skipPlan)
		},
	}

	cmd.Flags().BoolVar(&skipPlan, "skip-plan", false, "Skip detailed plan summary")
	cmd.Flags().BoolVar(&a.Cfg.DestroyUnrecordedVMs, "destroy-unrecorded-vms", false,
		"Apply a plan that deletes control planes or replaces workers the bootstrap record does not list (not implied by --auto-approve)")
	allowFailedDrainFlag(cmd, a)

	return cmd
}

func infraDestroyCmd(a *app.App) *cobra.Command {
	var (
		force    bool
		graceful bool
	)

	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Destroy cluster infrastructure",
		Long: `Destroy everything Terraform manages. The Talos VMs in the state and in the
plan must match the bootstrap record, and a plan that deletes any other VM is
refused, with or without --force and --auto-approve.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()

			tfDir, err := a.ResolveTerraformDir()
			if err != nil {
				return err
			}
			return a.RunInfraDestroy(ctx, tfDir, force, graceful)
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "Skip the confirmation and graceful VM stop, and do not refresh")
	cmd.Flags().BoolVar(&graceful, "graceful", true, "Gracefully stop VMs before destroying")

	return cmd
}

func infraPlanCmd(a *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "plan",
		Short: "Preview infrastructure changes without applying",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()

			tfDir, err := a.ResolveTerraformDir()
			if err != nil {
				return err
			}
			return a.RunInfraPlan(ctx, tfDir)
		},
	}
}

func infraStatusCmd(a *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show current infrastructure deployment state",
		RunE: func(cmd *cobra.Command, args []string) error {
			tfDir, err := a.ResolveTerraformDir()
			if err != nil {
				return err
			}
			return a.RunInfraStatus(tfDir)
		},
	}
}

func infraCleanupCmd(a *app.App) *cobra.Command {
	var all bool

	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Remove generated Terraform files",
		RunE: func(cmd *cobra.Command, args []string) error {
			tfDir, err := a.ResolveTerraformDir()
			if err != nil {
				return err
			}
			return a.RunInfraCleanup(tfDir, all)
		},
	}

	cmd.Flags().BoolVar(&all, "all", false, "Also remove .terraform/, backups/, and deploy state")

	return cmd
}

func upCmd(a *app.App) *cobra.Command {
	var skipInfra bool

	cmd := &cobra.Command{
		Use:   "up",
		Short: "Provision infrastructure and bootstrap cluster",
		Long: `Plan the infrastructure with Terraform, apply it, then bootstrap or reconcile
the cluster.

Nodes that left the tfvars, and whose VMs the plan deletes, are listed before
the question and are drained and reset after it. One whose VM the plan does not
delete is left in the cluster, and the run prints how to remove it. A failed etcd quorum, Talos or
kubeconfig check, a plan that cannot be read, or one deleting VMs the bootstrap
record does not list, stops the run before that.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			return a.RunUp(ctx, skipInfra)
		},
	}

	allowFailedDrainFlag(cmd, a)
	cmd.Flags().BoolVar(&a.Cfg.DestroyUnrecordedVMs, "destroy-unrecorded-vms", false,
		"Apply a plan that deletes Talos VMs the bootstrap record does not list, without draining them (not implied by --auto-approve)")
	cmd.Flags().BoolVar(&skipInfra, "skip-infra", false, "Skip Terraform provisioning, run only reconcile")

	return cmd
}

func pruneNodesCmd(a *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "prune-nodes",
		Short: "Delete NotReady K8s node objects not in the desired state",
		Long: `Remove the Kubernetes node objects left over from machines that no longer exist,
such as those of interrupted operations. A node is deleted only if it is
NotReady and not cordoned, is listed at no recorded address, and reports a
system UUID that no VM of the record or the tfvars has in Proxmox. Otherwise it
is kept, and the command says why. reconcile and up do the same when they end.

Use --dry-run to preview which nodes would be deleted.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			return a.RunPruneNodes(ctx)
		},
	}
}

func upgradeCmd(a *app.App) *cobra.Command {
	var (
		nodes    string
		image    string
		planMode bool
	)

	cmd := &cobra.Command{
		Use:   "upgrade",
		Args:  cobra.NoArgs,
		Short: "Rolling upgrade of cluster nodes to a new Talos installer image",
		Long: `Upgrade Talos on each node in the cluster, one at a time, in a safe order:
control planes first (sorted by VMID), then workers (sorted by VMID).

The target must be a tagged Image Factory nocloud installer or our own
installer tagged <talos version>-iscsi.<n>, n >= 2; any other image is refused.
A node is upgraded unless it already reports both the target's Talos version and
its installer (the schematic, or the jdwlabs-installer marker extension), and
the run stops if either cannot be read.

talops itself only cordons a worker. Talos then drains the node during the
upgrade and reboots it even if some pods could not be evicted, so drain a
worker yourself before upgrading it.

Workers are cordoned before upgrade and uncordoned afterwards; the command
waits for Longhorn volume health before proceeding to the next worker.

On any failure the run aborts immediately. Follow the advice in the error
message about the affected node.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()

			if planMode {
				a.Cfg.PlanMode = true
				a.Cfg.DryRun = true
			}

			return a.RunUpgrade(ctx, nodes, image)
		},
	}

	cmd.Flags().StringVar(&nodes, "nodes", "", "Comma-separated list of node IPs to upgrade (default: all)")
	cmd.Flags().StringVar(&image, "image", "", "Talos installer image override (default: cfg.InstallerImage from tfvars)")
	cmd.Flags().BoolVarP(&planMode, "plan", "p", false, "Show per-node upgrade actions without applying")

	return cmd
}

func versionCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the talops version",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("talops " + version)
		},
	}
}

func downCmd(a *app.App) *cobra.Command {
	var (
		skipDrain bool
		force     bool
	)

	cmd := &cobra.Command{
		Use:   "down",
		Short: "Destroy the Talos nodes, leaving other machines alone",
		Long: `Destroy every Talos control plane and worker VM, including etcd and the data on
their disks. Other machines in the same Terraform state are left alone.

Terraform plans the destroy first. Nodes are drained and VMs stopped only once
that plan is accepted and confirmed. Use --dry-run to stop after the plan.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			return a.RunDown(ctx, skipDrain, force)
		},
	}

	cmd.Flags().BoolVar(&a.Cfg.ClearRecord, "clear-record", false,
		"Destroy nothing; clear the bootstrap record of a cluster whose Talos VMs are already gone from the state")
	cmd.Flags().BoolVar(&a.Cfg.DestroyUnrecordedVMs, "destroy-unrecorded-vms", false,
		"Destroy Talos VMs the bootstrap record does not list, such as a failed bootstrap's (not implied by --force or --auto-approve)")
	allowFailedDrainFlag(cmd, a)
	cmd.Flags().BoolVar(&skipDrain, "skip-drain", false, "Skip kubectl drain before destroying")
	cmd.Flags().BoolVar(&force, "force", false, "Skip the final confirmation and graceful VM stop (a refused plan still stops)")

	return cmd
}
