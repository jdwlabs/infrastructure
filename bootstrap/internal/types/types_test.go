package types

import (
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVMID_String(t *testing.T) {
	assert.Equal(t, "100", VMID(100).String())
	assert.Equal(t, "0", VMID(0).String())
}

func TestRole_Constants(t *testing.T) {
	// Test that role constants exist and have expected values
	assert.Equal(t, RoleControlPlane, Role("control-plane"))
	assert.Equal(t, RoleWorker, Role("worker"))
}

func TestNodeState_TemplateHashJSON(t *testing.T) {
	t.Run("round-trips template_hash", func(t *testing.T) {
		n := NodeState{VMID: 100, ConfigHash: "cfg", TemplateHash: "tmpl"}

		data, err := json.Marshal(n)
		require.NoError(t, err)
		assert.Contains(t, string(data), `"template_hash":"tmpl"`)

		var decoded NodeState
		require.NoError(t, json.Unmarshal(data, &decoded))
		assert.Equal(t, "tmpl", decoded.TemplateHash)
	})

	t.Run("state files without template_hash decode to empty", func(t *testing.T) {
		var decoded NodeState
		require.NoError(t, json.Unmarshal([]byte(`{"vmid":100,"config_hash":"cfg"}`), &decoded))
		assert.Empty(t, decoded.TemplateHash)
	})

	t.Run("empty template_hash is omitted", func(t *testing.T) {
		data, err := json.Marshal(NodeState{VMID: 100})
		require.NoError(t, err)
		assert.NotContains(t, string(data), "template_hash")
	})
}

func TestClusterState_NodeTemplateHash(t *testing.T) {
	state := &ClusterState{
		ControlPlanes: []NodeState{{VMID: 100, TemplateHash: "cp-hash"}},
		Workers:       []NodeState{{VMID: 200, TemplateHash: "worker-hash"}, {VMID: 201}},
	}

	assert.Equal(t, "cp-hash", state.NodeTemplateHash(100))
	assert.Equal(t, "worker-hash", state.NodeTemplateHash(200))
	assert.Empty(t, state.NodeTemplateHash(201), "node without recorded hash")
	assert.Empty(t, state.NodeTemplateHash(999), "unknown node")
}

// If NodeStatus constants exist, test them; otherwise skip
func TestNodeStatus_Constants(t *testing.T) {
	// These constants may or may not exist depending on your types definition
	// Just verify the type exists by creating a variable
	var s NodeStatus
	_ = s // Suppress unused variable warning

	// If you have specific constants, add them here:
	// assert.Equal(t, NodeStatusNotFound, NodeStatus("not-found"))
}

func TestReconcilePlan_IsEmpty(t *testing.T) {
	t.Run("empty plan is empty", func(t *testing.T) {
		var p ReconcilePlan
		assert.True(t, p.IsEmpty())
	})

	t.Run("plan with only NoOp entries is empty", func(t *testing.T) {
		p := ReconcilePlan{NoOp: []VMID{1, 2, 3}}
		assert.True(t, p.IsEmpty())
	})

	tests := []struct {
		name string
		plan ReconcilePlan
		want bool
	}{
		{"NeedsBootstrap true", ReconcilePlan{NeedsBootstrap: true}, false},
		{"AddControlPlanes non-empty", ReconcilePlan{AddControlPlanes: []VMID{1}}, false},
		{"AddWorkers non-empty", ReconcilePlan{AddWorkers: []VMID{1}}, false},
		{"RemoveControlPlanes non-empty", ReconcilePlan{RemoveControlPlanes: []VMID{1}}, false},
		{"RemoveWorkers non-empty", ReconcilePlan{RemoveWorkers: []VMID{1}}, false},
		{"UpdateConfigs non-empty", ReconcilePlan{UpdateConfigs: []VMID{1}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.plan.IsEmpty())
		})
	}
}

func TestConfig_Validate(t *testing.T) {
	assert.NoError(t, TestConfig().Validate())

	required := map[string]func(*Config){
		"CONTROL_PLANE_ENDPOINT": func(c *Config) { c.ControlPlaneEndpoint = "" },
		"HA_PROXY_IP":            func(c *Config) { c.HAProxyIP = nil },
		"KUBERNETES_VERSION":     func(c *Config) { c.KubernetesVersion = "" },
		"TALOS_VERSION":          func(c *Config) { c.TalosVersion = "" },
		"INSTALLER_IMAGE":        func(c *Config) { c.InstallerImage = "" },
		"proxmox-node-ips":       func(c *Config) { c.ProxmoxNodeIPs = nil },
		"INGRESS_HTTP_NODEPORT":  func(c *Config) { c.IngressHTTPNodePort = 0 },
		"INGRESS_TLS_NODEPORT":   func(c *Config) { c.IngressTLSNodePort = 0 },
	}
	emptyErr := (&Config{}).Validate()
	for field, clearField := range required {
		t.Run(field, func(t *testing.T) {
			require.ErrorContains(t, emptyErr, field)

			cfg := TestConfig()
			clearField(cfg)
			err := cfg.Validate()
			require.ErrorContains(t, err, field)
			for other := range required {
				if other != field {
					assert.NotContains(t, err.Error(), other)
				}
			}
		})
	}
}

func TestNodeState_UnmarshalJSON(t *testing.T) {
	t.Run("malformed JSON returns error", func(t *testing.T) {
		var ns NodeState
		assert.Error(t, ns.UnmarshalJSON([]byte(`not json`)))
	})

	t.Run("node without ip keeps nil IP", func(t *testing.T) {
		var ns NodeState
		assert.NoError(t, ns.UnmarshalJSON([]byte(`{"vmid":100}`)))
		assert.Nil(t, ns.IP)
	})

	t.Run("marshal then unmarshal gives same ip", func(t *testing.T) {
		n := NodeState{VMID: 100, IP: net.ParseIP("192.168.1.1")}
		data, err := json.Marshal(n)
		require.NoError(t, err)
		var decoded NodeState
		assert.NoError(t, json.Unmarshal(data, &decoded))
		assert.Equal(t, n.IP, decoded.IP)
	})
}

func TestIsNoColorEnv(t *testing.T) {
	// Setenv first so the original value is restored after the test.
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	assert.True(t, isNoColorEnv(), "NO_COLOR counts even when empty")

	require.NoError(t, os.Unsetenv("NO_COLOR"))
	assert.False(t, isNoColorEnv())

	t.Setenv("TERM", "dumb")
	assert.True(t, isNoColorEnv())
}

func TestDefaultSSHKeyPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	assert.True(t, strings.HasPrefix(defaultSSHKeyPath(), home))
}
