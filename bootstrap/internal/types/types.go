package types

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// VMID is a typed integer to prevent mixing up VM IDs with other ints
type VMID int

func (v VMID) String() string {
	return fmt.Sprintf("%d", v)
}

// Role distinguishes control plane from worker
type Role string

const (
	RoleControlPlane Role = "control-plane"
	RoleWorker       Role = "worker"
)

// NodeSpec represents what Terraform wants (your DESIRED_*_VMIDS)
type NodeSpec struct {
	VMID   VMID   `json:"vmid" hcl:"vmid"`
	Name   string `json:"name" hcl:"vm_name"`
	Node   string `json:"node" hcl:"node_name"` // Proxmox node name (pve1, pve2, etc.)
	CPU    int    `json:"cpu" hcl:"cpu_cores"`
	Memory int    `json:"memory" hcl:"memory"`  // MB
	Disk   int    `json:"disk" hcl:"disk_size"` // GB
	Role   Role   `json:"role"`
}

// NodeState represents what we know is deployed (your DEPLOYED_*_IPS)
type NodeState struct {
	VMID       VMID   `json:"vmid"`
	IP         net.IP `json:"ip,omitempty"`
	ConfigHash string `json:"config_hash,omitempty"`
	// TemplateHash covers the config-generation inputs (rendered role patch,
	// per-node patch, base config) at last apply. Empty on state files written
	// before tracking existed — treated as unknown, never as a match.
	TemplateHash string     `json:"template_hash,omitempty"`
	MAC          string     `json:"mac,omitempty"` // For IP rediscovery
	LastSeen     time.Time  `json:"last_seen"`
	Role         Role       `json:"role,omitempty"`       // Stored for audit trail (self-describing history entries)
	RemovedAt    *time.Time `json:"removed_at,omitempty"` // Set when node is removed from cluster
	// LeftCluster marks a removal that talops carried out itself. Entries that
	// only record a lost or torn down cluster don't have it: their nodes may
	// still be running.
	LeftCluster bool `json:"left_cluster,omitempty"`
}

// MarshalJSON customizes JSON serialization for NodeState
func (n NodeState) MarshalJSON() ([]byte, error) {
	type Alias NodeState
	var ipStr string
	if n.IP != nil {
		ipStr = n.IP.String()
	}
	return json.Marshal(&struct {
		IP string `json:"ip,omitempty"`
		*Alias
	}{
		IP:    ipStr,
		Alias: (*Alias)(&n),
	})
}

// UnmarshalJSON customizes JSON deserialization for NodeState
func (n *NodeState) UnmarshalJSON(data []byte) error {
	type Alias NodeState
	aux := &struct {
		IP string `json:"ip,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(n),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.IP != "" {
		n.IP = net.ParseIP(aux.IP)
	}
	return nil
}

// LiveNode represents current reality from Proxmox/Talos (your LIVE_NODE_*)
type LiveNode struct {
	VMID         VMID       `json:"vmid"`
	IP           net.IP     `json:"ip"`
	MAC          string     `json:"mac"`
	Status       NodeStatus `json:"status"`
	TalosVersion string     `json:"talos_version,omitempty"`
	K8sVersion   string     `json:"k8s_version,omitempty"`
	DiscoveredAt time.Time  `json:"discovered_at"`
}

type NodeStatus string

const (
	StatusDiscovered NodeStatus = "discovered"
	StatusJoined     NodeStatus = "joined" // In Talos cluster
	StatusReady      NodeStatus = "ready"  // Kubernetes ready
	StatusNotFound   NodeStatus = "not_found"
	StatusRebooting  NodeStatus = "rebooting" // Transient state
)

// HAProxyVM is a load-balancer VM declared in the haproxy_vms tfvars list.
// IP is the bare address; the CIDR suffix Terraform requires is stripped so it
// compares directly against the address the config push targets.
type HAProxyVM struct {
	Name string `json:"vm_name"`
	Node string `json:"node_name"`
	VMID int    `json:"vmid"`
	IP   string `json:"ip"`
}

// ClusterState is your bootstrap-state.json as a typed struct
type ClusterState struct {
	Timestamp          time.Time   `json:"timestamp"`
	TerraformHash      string      `json:"terraform_hash"`
	ClusterName        string      `json:"cluster_name"`
	BootstrapCompleted bool        `json:"bootstrap_completed"`
	FirstControlPlane  VMID        `json:"first_control_plane_vmid,omitempty"`
	ControlPlanes      []NodeState `json:"control_planes"`
	Workers            []NodeState `json:"workers"`
	RemovedNodes       []NodeState `json:"removed_nodes,omitempty"` // Audit trail of previously removed nodes
	HAProxyIP          net.IP      `json:"haproxy_ip"`
	// Fingerprint of the config last pushed to HAProxy. A hint only — the
	// authoritative answer is the file on the host, and this record cannot know
	// about a change made outside talops.
	HAProxyConfigHash    string `json:"haproxy_config_hash,omitempty"`
	ControlPlaneEndpoint string `json:"control_plane_endpoint"`
	KubernetesVersion    string `json:"kubernetes_version"`
	TalosVersion         string `json:"talos_version"`
}

// NodeTemplateHash returns the recorded template hash for a deployed node,
// or "" when the node is unknown or predates template-hash tracking.
func (s *ClusterState) NodeTemplateHash(vmid VMID) string {
	for i := range s.ControlPlanes {
		if s.ControlPlanes[i].VMID == vmid {
			return s.ControlPlanes[i].TemplateHash
		}
	}
	for i := range s.Workers {
		if s.Workers[i].VMID == vmid {
			return s.Workers[i].TemplateHash
		}
	}
	return ""
}

// ReconcilePlan replaces your PLAN_* arrays
type ReconcilePlan struct {
	NeedsBootstrap      bool   `json:"needs_bootstrap"`
	AddControlPlanes    []VMID `json:"add_control_planes"`
	AddWorkers          []VMID `json:"add_workers"`
	RemoveControlPlanes []VMID `json:"remove_control_planes"`
	RemoveWorkers       []VMID `json:"remove_workers"`
	UpdateConfigs       []VMID `json:"update_configs"`
	NoOp                []VMID `json:"noop"`
	// Reboots says which of UpdateConfigs reboot for their new config, by their
	// own account. Nil if they were not asked.
	Reboots map[VMID]bool `json:"reboots,omitempty"`
	// Diffs is what each node said its new config changes.
	Diffs map[VMID]string `json:"diffs,omitempty"`
}

// IsEmpty returns true if no operations are planned
func (p *ReconcilePlan) IsEmpty() bool {
	return !p.NeedsBootstrap &&
		len(p.AddControlPlanes) == 0 &&
		len(p.AddWorkers) == 0 &&
		len(p.RemoveControlPlanes) == 0 &&
		len(p.RemoveWorkers) == 0 &&
		len(p.UpdateConfigs) == 0
}

// Config represents your terraform.tfvars + environment variables
type Config struct {
	// ReconcileNodes limits which nodes reconcile gives new configs, as a
	// comma-separated list of addresses. Empty means all.
	ReconcileNodes       string
	ClusterName          string `json:"cluster_name"`
	TerraformTFVars      string `json:"terraform_tfvars"`
	ControlPlaneEndpoint string `json:"control_plane_endpoint"`
	HAProxyIP            net.IP `json:"haproxy_ip"`
	HAProxyLoginUser     string `json:"haproxy_login_username"`
	HAProxySSHKeyPath    string `json:"haproxy_ssh_key_path"`
	HAProxyStatsUser     string `json:"haproxy_stats_username"`
	HAProxyStatsPassword string `json:"haproxy_stats_password"`
	// Load-balancer VMs declared in terraform.tfvars. Empty means no load
	// balancer is under Terraform management, which is how the push target is
	// told apart from a host built by hand outside this repo.
	HAProxyVMs []HAProxyVM `json:"haproxy_vms,omitempty"`

	// GPU VM (vLLM host). IP may be declared with a CIDR suffix in tfvars,
	// like haproxy_vms' ip; the login user defaults to "vllm" when tfvars
	// leaves it unset, and the key path falls back to ProxmoxSSHKeyPath.
	GPUVMIP         net.IP `json:"gpu_vm_ip"`
	GPUVMUser       string `json:"gpu_vm_user"`
	GPUVMSSHKeyPath string `json:"gpu_vm_ssh_key_path"`

	AdminAllowedCIDRs       []string `json:"admin_allowed_cidrs"`
	KubernetesVersion       string   `json:"kubernetes_version"`
	TalosVersion            string   `json:"talos_version"`
	InstallerImage          string   `json:"installer_image"`
	DefaultNetworkInterface string   `json:"default_network_interface"`
	DefaultDisk             string   `json:"default_disk"`
	SecretsDir              string   `json:"secrets_dir"`

	// Ingress NodePorts for the cluster's edge gateway (e.g. NGINX Gateway Fabric).
	// HAProxy forwards :80/:443 to these NodePorts on every node.
	IngressHTTPNodePort int `json:"ingress_http_node_port"`
	IngressTLSNodePort  int `json:"ingress_tls_node_port"`

	// NodePort of the internal gateway, forwarded from HAProxy :8443 to the
	// listed sources only. Zero means no such frontend.
	InternalIngressNodePort     int      `json:"internal_ingress_node_port,omitempty"`
	InternalIngressAllowedCIDRs []string `json:"internal_ingress_allowed_cidrs,omitempty"`

	// Proxmox connection
	ProxmoxSSHUser     string            `json:"proxmox_ssh_user"`
	ProxmoxSSHHost     string            `json:"proxmox_ssh_host"`
	ProxmoxSSHKeyPath  string            `json:"proxmox_ssh_key_path"`
	ProxmoxNodeIPs     map[string]net.IP `json:"proxmox_node_ips"` // pve1 -> 192.168.1.200
	ProxmoxTokenID     string            `json:"proxmox_token_id,omitempty"`
	ProxmoxTokenSecret string            `json:"proxmox_token_secret,omitempty"`

	// Runtime flags
	InsecureSSH      bool   `json:"insecure_ssh"` // Skip SSH host key verification
	AutoApprove      bool   `json:"auto_approve"`
	DryRun           bool   `json:"dry_run"`
	PlanMode         bool   `json:"plan_mode"`
	SkipPreflight    bool   `json:"skip_preflight"`
	AllowPartial     bool   `json:"allow_partial_discovery"` // Proceed when discovery finds fewer nodes than desired
	ForceReconfigure bool   `json:"force_reconfigure"`
	GenerateOnly     bool   `json:"generate_only"` // Regenerate node YAMLs without contacting nodes
	LogLevel         string `json:"log_level"`
	LogDir           string `json:"log_dir"`
	NoColor          bool   `json:"no_color"`

	// DestroyUnrecordedVMs lets `down`, `up` and `infra deploy` destroy VMs the bootstrap record does not list.
	DestroyUnrecordedVMs bool
	// AllowFailedDrain lets a node be removed or destroyed although its drain failed.
	AllowFailedDrain bool
	// DrainTimeout limits each drain. Zero means the default.
	DrainTimeout time.Duration
	// ClearRecord makes `down` only clear the record of a cluster whose VMs are gone.
	ClearRecord bool

	// Infra management
	TerraformDir string `json:"terraform_dir,omitempty"` // Directory containing .tf files
	SkipBackup   bool   `json:"skip_backup,omitempty"`

	// Patch overrides
	PatchDir string `json:"patch_dir,omitempty"` // Directory for patch template overrides

	// Internal
	TerraformHash string `json:"-"` // Computed, not serialized
}

// InfraDeployState tracks infrastructure deployment metadata
type InfraDeployState struct {
	Timestamp        string `json:"timestamp"`
	TerraformVersion string `json:"terraform_version"`
	AutoApproved     bool   `json:"auto_approved"`
	LastDeployment   string `json:"last_deployment"`
}

// DefaultClusterName is the placeholder cluster name used until the real
// name arrives from --cluster, CLUSTER_NAME, or terraform.tfvars. Paths
// derived while the name is still this placeholder point at a cluster
// directory that should never exist on disk.
const DefaultClusterName = "cluster"

// DefaultConfig returns a config with sensible defaults.
// Infrastructure-specific values (IPs, endpoints, credentials) are left
// empty and must be provided via flags, environment variables, or tfvars.
func DefaultConfig() *Config {
	cfg := &Config{
		ClusterName:             DefaultClusterName,
		TerraformTFVars:         "terraform.tfvars",
		DefaultNetworkInterface: "eth0",
		DefaultDisk:             "sda",
		ProxmoxSSHUser:          "root",
		ProxmoxSSHKeyPath:       defaultSSHKeyPath(),
		ProxmoxNodeIPs:          map[string]net.IP{},
		LogLevel:                "info",
		LogDir:                  "logs",
		NoColor:                 isNoColorEnv(),
	}
	cfg.SecretsDir = filepath.Join("clusters", cfg.ClusterName, "secrets")
	return cfg
}

// Validate checks that required configuration fields are set.
// Called after all config sources (flag, env vars, tfvars) have been merged.
func (c *Config) Validate() error {
	var missing []string
	if c.ControlPlaneEndpoint == "" {
		missing = append(missing, "control-plane-endpoint (CONTROL_PLANE_ENDPOINT)")
	}
	if c.HAProxyIP == nil {
		missing = append(missing, "haproxy-ip (HA_PROXY_IP)")
	}
	if c.KubernetesVersion == "" {
		missing = append(missing, "kubernetes-version (KUBERNETES_VERSION)")
	}
	if c.TalosVersion == "" {
		missing = append(missing, "talos-version (TALOS_VERSION)")
	}
	if c.InstallerImage == "" {
		missing = append(missing, "installer-image (INSTALLER_IMAGE)")
	}
	if len(c.ProxmoxNodeIPs) == 0 {
		missing = append(missing, "proxmox-node-ips (configure via tfvars or flags)")
	}
	if c.IngressHTTPNodePort <= 0 {
		missing = append(missing, "ingress-http-nodeport (INGRESS_HTTP_NODEPORT)")
	}
	if c.IngressTLSNodePort <= 0 {
		missing = append(missing, "ingress-tls-nodeport (INGRESS_TLS_NODEPORT)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("required configuration missing: %s", strings.Join(missing, ", "))
	}
	return nil
}

// TestConfig returns a Config pre-populated with test/example values.
// Use in tests instead of DefaultConfig to avoid validation faliures.
func TestConfig() *Config {
	cfg := DefaultConfig()
	cfg.ControlPlaneEndpoint = "cluster.example.com"
	cfg.HAProxyIP = net.ParseIP("192.168.1.199")
	cfg.HAProxyLoginUser = "root"
	cfg.HAProxyStatsUser = "admin"
	cfg.HAProxyStatsPassword = "not-a-real-password"
	cfg.KubernetesVersion = "v1.37.1"
	cfg.TalosVersion = "v1.14.4"
	cfg.InstallerImage = "factory.talos.dev/nocloud-installer/test:v1.14.4"
	cfg.ProxmoxNodeIPs = map[string]net.IP{
		"pve1": net.ParseIP("192.168.1.200"),
		"pve2": net.ParseIP("192.168.1.201"),
	}
	cfg.IngressHTTPNodePort = 30180
	cfg.IngressTLSNodePort = 30543
	return cfg
}

// isNoColorEnv checks environment variables for color suppression.
// Respects the NO_COLOR standard (https://no-color.org/) and TERM=dumb.
func isNoColorEnv() bool {
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return true
	}
	if os.Getenv("TERM") == "dumb" {
		return true
	}
	return false
}

func defaultSSHKeyPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		// Fallback: use home dir from environment
		if h := os.Getenv("HOME"); h != "" {
			return filepath.Join(h, ".ssh", "id_rsa")
		}
		if h := os.Getenv("USERPROFILE"); h != "" {
			return filepath.Join(h, ".ssh", "id_rsa")
		}
		return filepath.Join(string(filepath.Separator), "root", ".ssh", "id_rsa")
	}
	return filepath.Join(home, ".ssh", "id_rsa")
}
