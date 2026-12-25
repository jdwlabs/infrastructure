package talos

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"gopkg.in/yaml.v3"
)

//go:embed patches/control-plane.yaml
var controlPlanePatchTemplate string

//go:embed patches/worker.yaml
var workerPatchTemplate string

// NodeConfig handles generation and management of Talos node configurations
type NodeConfig struct {
	cfg   *types.Config
	audit *logging.AuditLogger
}

// NewNodeConfig creates a new NodeConfig generator
func NewNodeConfig(cfg *types.Config) *NodeConfig {
	return &NodeConfig{cfg: cfg}
}

// SetAuditLogger attaches an audit logger for command tracking
func (nc *NodeConfig) SetAuditLogger(audit *logging.AuditLogger) {
	nc.audit = audit
}

// execCommandAudited runs a command with full audit logging if available, returning combined output
func (nc *NodeConfig) execCommandAudited(name string, args ...string) ([]byte, error) {
	if nc.audit != nil {
		ac := nc.audit.Command(name, args...)
		return ac.CombinedOutput()
	}
	cmd := exec.Command(name, args...)
	return cmd.CombinedOutput()
}

// templateData holds the values for config template rendering
type templateData struct {
	Hostname                string
	DefaultDisk             string
	DefaultNetworkInterface string
	HAProxyIP               string
	ControlPlaneEndpoint    string
	InstallerImage          string
	ClusterName             string

	// UnattendedInstall and MultidocKubernetes gate which schema a role patch
	// targets. The base config is generated with --talos-version, so on a
	// 1.14+ contract it already carries the multi-document forms; a patch that
	// also sets the deprecated v1alpha1 field is rejected as a conflict, while
	// a patch that sets the new documents is unknown to a node below 1.14.
	UnattendedInstall  bool
	MultidocKubernetes bool
	// MultidocEtcd is separate because etcd moved to its own document a
	// release after the Kubernetes components did.
	MultidocEtcd bool
	// MultidocResolver gates the per-node DNS settings on whether the base
	// config carries a ResolverConfig document.
	MultidocResolver bool
}

// versionContract parses cfg's Talos version the way `talosctl gen config`
// does, so patch rendering and base config generation agree on the schema.
func versionContract(talosVersion string) (*talosconfig.VersionContract, error) {
	contract, err := talosconfig.ParseContractFromVersion("v" + strings.TrimPrefix(talosVersion, "v"))
	if err != nil {
		return nil, fmt.Errorf("parse talos version %q: %w", talosVersion, err)
	}
	return contract, nil
}

// GenerateBaseConfigs generate cluster secrets and base configs using talosctl.
// This produces secrets.yaml, control-plane.yaml, worker.yaml, and talosconfig in SecretsDir
func (nc *NodeConfig) GenerateBaseConfigs() error {
	if err := nc.ensureTalosctlSupportsPin(); err != nil {
		return err
	}

	secretsDir := nc.cfg.SecretsDir
	if err := os.MkdirAll(secretsDir, 0700); err != nil {
		return fmt.Errorf("cannot create secrets directory %s: %w", secretsDir, err)
	}

	secretsFile := filepath.Join(secretsDir, "secrets.yaml")

	// Generate secrets if they don't exist
	if _, err := os.Stat(secretsFile); os.IsNotExist(err) {
		output, err := nc.execCommandAudited("talosctl", "gen", "secrets", "-o", secretsFile)
		if err != nil {
			return fmt.Errorf("talosctl gen secrets: %w, output: %s", err, string(output))
		}
		if err := os.Chmod(secretsFile, 0600); err != nil {
			return fmt.Errorf("cannot chmod secrets: %w", err)
		}
	}

	// Generate base configs using the secrets
	additionalSANs := fmt.Sprintf("%s,%s,127.0.0.1",
		nc.cfg.HAProxyIP.String(), nc.cfg.ControlPlaneEndpoint)
	clusterEndpoint := fmt.Sprintf("https://%s:6443", nc.cfg.ControlPlaneEndpoint)

	// Run talosctl gen config in a temp dir, then move the output files
	tmpDir, err := os.MkdirTemp("", "talos-gen-config-*")
	if err != nil {
		return fmt.Errorf("cannot create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	output, err := nc.execCommandAudited("talosctl", "gen", "config",
		"--with-secrets", secretsFile,
		"--kubernetes-version", nc.cfg.KubernetesVersion,
		"--talos-version", nc.cfg.TalosVersion,
		"--install-image", nc.cfg.InstallerImage,
		"--additional-sans", additionalSANs,
		"--output-dir", tmpDir,
		nc.cfg.ClusterName, clusterEndpoint,
	)
	if err != nil {
		return fmt.Errorf("talosctl gen config: %w, output: %s", err, string(output))
	}

	// Move generated files to secrets dir
	moves := map[string]string{
		"controlplane.yaml": filepath.Join(secretsDir, "control-plane.yaml"),
		"worker.yaml":       filepath.Join(secretsDir, "worker.yaml"),
		"talosconfig":       filepath.Join(secretsDir, "talosconfig"),
	}

	for src, dst := range moves {
		srcPath := filepath.Join(tmpDir, src)
		if _, err := os.Stat(srcPath); err != nil {
			continue
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("cannot read %s: %w", srcPath, err)
		}
		if err := os.WriteFile(dst, data, 0600); err != nil {
			return fmt.Errorf("cannot write %s: %w", dst, err)
		}
	}

	return nil
}

// resolvePatchTemplate resolves the role patch template using the override chain:
// 1. --patch-dir flag (highest precedence)
// 2. clusters/<cluster-name>/patches/ (per-cluster overrides)
// 3. Embedded defaults (always present)
// Returns the template content and the source description.
func resolvePatchTemplate(role types.Role, patchDir, clusterDir string) (string, string) {
	var filename string
	switch role {
	case types.RoleControlPlane:
		filename = "control-plane.yaml"
	case types.RoleWorker:
		filename = "worker.yaml"
	}

	// 1. Explicit --patch-dir
	if patchDir != "" {
		path := filepath.Join(patchDir, filename)
		if data, err := os.ReadFile(path); err == nil {
			return string(data), path
		}
	}

	// 2. Per-cluster override
	if clusterDir != "" {
		path := filepath.Join(clusterDir, "patches", filename)
		if data, err := os.ReadFile(path); err == nil {
			return string(data), path
		}
	}

	// 3. Embedded default
	switch role {
	case types.RoleControlPlane:
		return controlPlanePatchTemplate, "embedded:control-plane.yaml"
	default:
		return workerPatchTemplate, "embedded:worker.yaml"
	}
}

// resolveNodePatch finds a per-node patch file.
// Searches --patch-dir then clusters/<cluster>/patches/ for node-<vmid>.yaml.
// Returns empty string if no per-node patch exists.
func resolveNodePatch(vmid types.VMID, patchDir, clusterDir string) string {
	filename := fmt.Sprintf("node-%d.yaml", vmid)

	// 1. Explicit --patch-dir
	if patchDir != "" {
		path := filepath.Join(patchDir, filename)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}

	// 2. Per-cluster override
	if clusterDir != "" {
		path := filepath.Join(clusterDir, "patches", filename)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}

	return ""
}

// baseConfigFileName maps a node role to its base config file in SecretsDir.
func baseConfigFileName(role types.Role) (string, error) {
	switch role {
	case types.RoleControlPlane:
		return "control-plane.yaml", nil
	case types.RoleWorker:
		return "worker.yaml", nil
	default:
		return "", fmt.Errorf("unknown node role: %s", role)
	}
}

// baseConfigVersions is the subset of a talosctl-generated base config that
// carries the version pins Generate needs to compare against cfg. Both
// fields are populated by every role (control-plane and worker), unlike
// cluster.apiServer/controllerManager/proxy/scheduler which talosctl only
// emits uncommented for control planes.
type baseConfigVersions struct {
	Machine struct {
		Kubelet struct {
			Image string `yaml:"image"`
		} `yaml:"kubelet"`
		Install struct {
			Image string `yaml:"image"`
		} `yaml:"install"`
	} `yaml:"machine"`
}

// imageTag returns the tag portion of an image reference (text after the
// last colon), or "" if the reference carries no tag.
func imageTag(image string) string {
	idx := strings.LastIndex(image, ":")
	if idx == -1 {
		return ""
	}
	return image[idx+1:]
}

// baseConfigStale reports whether an existing base config was generated
// against different kubernetes/install-image pins than cfg currently holds.
// talosctl writes the --kubernetes-version and --install-image flags
// verbatim into machine.kubelet.image (as the image tag) and
// machine.install.image, so comparing those against cfg's current pins
// detects drift without re-invoking talosctl.
//
// This does not independently detect a talos_version-only bump: talos_version
// has no comparable verbatim field in the rendered base config, only
// installer_image does, and in this repo's tfvars the two are always bumped
// together (installer_image embeds the talos version as its tag). A
// talos_version bump with installer_image left unchanged would pass this
// check undetected.
func (nc *NodeConfig) baseConfigStale(baseConfig string) (bool, error) {
	data, err := os.ReadFile(baseConfig)
	if err != nil {
		return false, fmt.Errorf("read base config: %w", err)
	}

	var versions baseConfigVersions
	if err := yaml.Unmarshal(data, &versions); err != nil {
		return false, fmt.Errorf("parse base config %s: %w", baseConfig, err)
	}

	// talosctl normalizes an unprefixed version pin (e.g. "1.36.3") to "v1.36.3"
	// in the rendered image tag - compare normalized on both sides so a pin
	// missing the "v" doesn't latch this permanently stale.
	normalizeVersion := func(v string) string { return "v" + strings.TrimPrefix(v, "v") }

	kubeletTag := imageTag(versions.Machine.Kubelet.Image)
	installImage := versions.Machine.Install.Image
	if kubeletTag == "" || installImage == "" {
		// A base config missing either field can't be trusted either way -
		// GenerateBaseConfigs writes non-atomically, so an interrupted run
		// can leave a short file behind that would otherwise read as fresh.
		return true, nil
	}
	if kubeletTag != normalizeVersion(nc.cfg.KubernetesVersion) {
		return true, nil
	}
	if installImage != nc.cfg.InstallerImage {
		return true, nil
	}
	return false, nil
}

// renderRolePatch resolves the role patch template through the override chain
// and renders it with this node's template data.
func (nc *NodeConfig) renderRolePatch(spec *types.NodeSpec) ([]byte, error) {
	data, err := nc.templateData(spec)
	if err != nil {
		return nil, err
	}

	clusterDir := filepath.Join("clusters", nc.cfg.ClusterName)
	tmplStr, _ := resolvePatchTemplate(spec.Role, nc.cfg.PatchDir, clusterDir)

	return executePatch(tmplStr, data)
}

// renderNodePatch renders the per-node patch with the same data as the role
// patch, so it can follow the config schema of the Talos version. It returns nil
// when the node has no patch.
func (nc *NodeConfig) renderNodePatch(spec *types.NodeSpec) ([]byte, error) {
	clusterDir := filepath.Join("clusters", nc.cfg.ClusterName)
	path := resolveNodePatch(spec.VMID, nc.cfg.PatchDir, clusterDir)
	if path == "" {
		return nil, nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read per-node patch: %w", err)
	}
	data, err := nc.templateData(spec)
	if err != nil {
		return nil, err
	}
	rendered, err := executePatch(string(raw), data)
	if err != nil {
		return nil, fmt.Errorf("per-node patch %s: %w", path, err)
	}
	return rendered, nil
}

func (nc *NodeConfig) templateData(spec *types.NodeSpec) (templateData, error) {
	contract, err := versionContract(nc.cfg.TalosVersion)
	if err != nil {
		return templateData{}, err
	}

	return templateData{
		Hostname:                spec.Name,
		DefaultDisk:             nc.cfg.DefaultDisk,
		DefaultNetworkInterface: nc.cfg.DefaultNetworkInterface,
		HAProxyIP:               nc.cfg.HAProxyIP.String(),
		ControlPlaneEndpoint:    nc.cfg.ControlPlaneEndpoint,
		InstallerImage:          nc.cfg.InstallerImage,
		ClusterName:             nc.cfg.ClusterName,
		UnattendedInstall:       contract.UnattendedInstallConfig(),
		MultidocKubernetes:      contract.MultidocKubernetesConfigSupported(),
		MultidocEtcd:            contract.EtcdMultidocConfig(),
		MultidocResolver:        contract.HostDNSMultidocConfig(),
	}, nil
}

func executePatch(tmplStr string, data templateData) ([]byte, error) {
	tmpl, err := template.New("nodePatch").Parse(tmplStr)
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("execute template: %w", err)
	}
	return buf.Bytes(), nil
}

// TemplateHash computes a SHA256 over the inputs that determine a node's
// rendered config: the role patch template rendered with this node's data,
// the optional per-node patch, the base config the patches apply to, and
// cfg's own version pins. The version pins are hashed directly from cfg
// rather than left to show up only once the base config is regenerated -
// a version bump must change this hash on its own, otherwise the reconcile
// gate that calls this (comparing it against the last-recorded hash) sees
// no difference, skips the node, and Generate - along with its base-config
// staleness check - is never invoked at all.
// A change in any input means the node YAML on disk is stale and must be
// regenerated. Missing per-node patch and base config hash as empty sections,
// so the hash stays comparable across those states.
func (nc *NodeConfig) TemplateHash(spec *types.NodeSpec) (string, error) {
	baseName, err := baseConfigFileName(spec.Role)
	if err != nil {
		return "", err
	}

	rendered, err := nc.renderRolePatch(spec)
	if err != nil {
		return "", err
	}

	nodePatch, err := nc.renderNodePatch(spec)
	if err != nil {
		return "", err
	}

	// Base config may not exist yet (fresh checkout before hydration); hash it
	// as empty so the eventual regeneration records the real hash.
	baseConfig, err := os.ReadFile(filepath.Join(nc.cfg.SecretsDir, baseName))
	if err != nil {
		baseConfig = nil
	}

	versionPins := []byte(nc.cfg.KubernetesVersion + "\x00" + nc.cfg.TalosVersion + "\x00" + nc.cfg.InstallerImage)

	h := sha256.New()
	for _, section := range [][]byte{rendered, nodePatch, baseConfig, versionPins} {
		// Length-prefix each section so boundaries stay unambiguous
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(section)))
		h.Write(lenBuf[:])
		h.Write(section)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Generate creates a Talos node config by generating a patch file and applying it
// to the base config using talosctl machineconfig patch. Returns the SHA256 hash.
// Uses the patch override chain: --patch-dir > clusters/<cluster>/patches/ > embedded.
func (nc *NodeConfig) Generate(spec *types.NodeSpec, outputDir string) (string, error) {
	// Checked here as well as in GenerateBaseConfigs: a fresh base config
	// skips regeneration, yet the patch and merge below still run talosctl.
	if err := nc.ensureTalosctlSupportsPin(); err != nil {
		return "", err
	}

	baseConfigName, err := baseConfigFileName(spec.Role)
	if err != nil {
		return "", err
	}

	// Ensure base configs exist and match the current version pins - a base
	// config left over from before a kubernetes/talos version bump would
	// otherwise have every node patch applied on top of its stale kube-*
	// image tags with no error or warning.
	baseConfig := filepath.Join(nc.cfg.SecretsDir, baseConfigName)
	regenerate := false
	if _, err := os.Stat(baseConfig); os.IsNotExist(err) {
		regenerate = true
	} else if err != nil {
		return "", fmt.Errorf("stat base config: %w", err)
	} else if stale, err := nc.baseConfigStale(baseConfig); err != nil {
		return "", fmt.Errorf("check base config version: %w", err)
	} else {
		regenerate = stale
	}
	if regenerate {
		if err := nc.GenerateBaseConfigs(); err != nil {
			return "", fmt.Errorf("cannot generate base configs: %w", err)
		}
	}

	rendered, err := nc.renderRolePatch(spec)
	if err != nil {
		return "", err
	}

	// Write patch to temp file
	patchDir := filepath.Join(outputDir, ".patches")
	if err := os.MkdirAll(patchDir, 0755); err != nil {
		return "", fmt.Errorf("create patch dir: %w", err)
	}

	patchFile := filepath.Join(patchDir, fmt.Sprintf("%s-%d.yaml", spec.Role, spec.VMID))
	if err := os.WriteFile(patchFile, rendered, 0600); err != nil {
		return "", fmt.Errorf("write patch file: %w", err)
	}
	defer func() { _ = os.Remove(patchFile) }()

	// Ensure output directory exists (restricted permissions - contains TLS material)
	if err := os.MkdirAll(outputDir, 0700); err != nil {
		return "", fmt.Errorf("create output directory: %w", err)
	}

	// Build patch args - role template first, then optional per-node patch
	patchArgs := []string{"--patch", "@" + patchFile}

	nodePatch, err := nc.renderNodePatch(spec)
	if err != nil {
		return "", err
	}
	if nodePatch != nil {
		nodePatchFile := filepath.Join(patchDir, fmt.Sprintf("node-%d.yaml", spec.VMID))
		if err := os.WriteFile(nodePatchFile, nodePatch, 0600); err != nil {
			return "", fmt.Errorf("write per-node patch file: %w", err)
		}
		defer func() { _ = os.Remove(nodePatchFile) }()
		patchArgs = append(patchArgs, "--patch", "@"+nodePatchFile)
	}

	// Apply patches using talosctl machineconfig patch
	outputPath := filepath.Join(outputDir, fmt.Sprintf("node-%s-%d.yaml", spec.Role, spec.VMID))
	args := []string{"machineconfig", "patch", baseConfig}
	args = append(args, patchArgs...)
	args = append(args, "--output", outputPath)

	output, err := nc.execCommandAudited("talosctl", args...)
	if err != nil {
		return "", fmt.Errorf("talosctl machineconfig patch: %w, output: %s", err, string(output))
	}

	// Compute SHA256 hash of the generated config
	configBytes, err := os.ReadFile(outputPath)
	if err != nil {
		return "", fmt.Errorf("read generated configs: %w", err)
	}
	hash := sha256.Sum256(configBytes)
	return hex.EncodeToString(hash[:]), nil
}

// HashFile computes the SHA256 hash of an existing config file for drift detection
func HashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}
