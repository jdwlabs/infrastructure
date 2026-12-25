package talos

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// renderedMaxPods returns the kubelet maxPods a rendered config sets in either
// schema, or 0 when the node keeps the kubelet default.
func renderedMaxPods(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	type kubeletDoc struct {
		Config  map[string]any `yaml:"config"`
		Machine struct {
			Kubelet struct {
				ExtraConfig map[string]any `yaml:"extraConfig"`
			} `yaml:"kubelet"`
		} `yaml:"machine"`
	}

	maxPods := 0
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc kubeletDoc
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return maxPods
		} else {
			require.NoError(t, err)
		}
		for _, cfg := range []map[string]any{doc.Config, doc.Machine.Kubelet.ExtraConfig} {
			if v, ok := cfg["maxPods"].(int); ok {
				maxPods = v
			}
		}
	}
}

// renderedResolver returns the nameservers a rendered config declares in either
// schema, and whether it leaves the host DNS cache enabled.
func renderedResolver(t *testing.T, path string) (nameservers []string, hostDNS bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	type hostDNSConfig struct {
		Enabled bool `yaml:"enabled"`
	}
	type resolverDoc struct {
		HostDNS     hostDNSConfig `yaml:"hostDNS"`
		Nameservers []struct {
			Address string `yaml:"address"`
		} `yaml:"nameservers"`
		Machine struct {
			Network struct {
				Nameservers []string `yaml:"nameservers"`
			} `yaml:"network"`
			Features struct {
				HostDNS hostDNSConfig `yaml:"hostDNS"`
			} `yaml:"features"`
		} `yaml:"machine"`
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc resolverDoc
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return nameservers, hostDNS
		} else {
			require.NoError(t, err)
		}
		nameservers = append(nameservers, doc.Machine.Network.Nameservers...)
		hostDNS = hostDNS || doc.Machine.Features.HostDNS.Enabled
		hostDNS = hostDNS || doc.HostDNS.Enabled
		for _, ns := range doc.Nameservers {
			nameservers = append(nameservers, ns.Address)
		}
	}
}

// Per-node patches sit on top of a role patch whose schema follows the Talos
// version, so every committed node patch has to render and validate under each
// version on the upgrade path.
func TestClusterNodePatchesUnderBothSchemas(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping talosctl-dependent test on Windows - patch paths use Unix conventions")
	}
	talosctl, err := exec.LookPath("talosctl")
	if err != nil {
		t.Skipf("talosctl not on PATH: %v", err)
	}
	client := talosctlContract(t, talosctl)

	raised := map[types.VMID]int{300: 200, 304: 200}
	// Control planes pin DNS along with their static address; workers take
	// theirs from DHCP.
	resolvers := map[types.VMID][]string{
		200: {"192.168.1.254"},
		201: {"192.168.1.254"},
		202: {"192.168.1.254"},
	}

	for _, version := range []string{"v1.13.4", "v1.14.9", targetPin(t, "talos_version")} {
		contract, err := versionContract(version)
		require.NoError(t, err)
		if contract.Greater(client) {
			t.Logf("talosctl %s cannot generate the %s schema; skipping", client, version)
			continue
		}

		cfg := types.TestConfig()
		cfg.KubernetesVersion = targetPin(t, "kubernetes_version")
		cfg.TalosVersion = version
		cfg.InstallerImage = "ghcr.io/siderolabs/installer:" + version
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		cfg.PatchDir = filepath.Join("..", "..", "..", "clusters", "core", "patches")
		nc := NewNodeConfig(cfg)

		for _, vmid := range []types.VMID{200, 201, 202, 300, 301, 302, 303, 304} {
			role := types.RoleWorker
			if vmid < 300 {
				role = types.RoleControlPlane
			}
			t.Run(fmt.Sprintf("%s/%d", version, vmid), func(t *testing.T) {
				outputDir := t.TempDir()
				_, err := nc.Generate(&types.NodeSpec{VMID: vmid, Name: "n", Role: role}, outputDir)
				require.NoError(t, err)

				rendered := filepath.Join(outputDir, fmt.Sprintf("node-%s-%d.yaml", role, vmid))
				out, err := exec.Command(talosctl, "validate", "--mode", "metal", "--config", rendered).CombinedOutput()
				require.NoErrorf(t, err, "talosctl validate:\n%s", out)
				assert.Equal(t, raised[vmid], renderedMaxPods(t, rendered))
				nameservers, hostDNS := renderedResolver(t, rendered)
				assert.Equal(t, resolvers[vmid], nameservers)
				assert.True(t, hostDNS, "host DNS cache must stay enabled")
			})
		}
	}
}
