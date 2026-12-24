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

// Per-node patches sit on top of a role patch whose schema follows the Talos
// version, so every committed worker patch has to render and validate under
// both. Control planes are left out: their static-address patches set
// nameservers, which the 1.14 base config rejects as already declared.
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

	for _, version := range []string{"v1.13.4", targetPin(t, "talos_version")} {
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

		for _, vmid := range []types.VMID{300, 301, 302, 303, 304} {
			t.Run(fmt.Sprintf("%s/%d", version, vmid), func(t *testing.T) {
				outputDir := t.TempDir()
				_, err := nc.Generate(&types.NodeSpec{VMID: vmid, Name: "n", Role: types.RoleWorker}, outputDir)
				require.NoError(t, err)

				rendered := filepath.Join(outputDir, fmt.Sprintf("node-worker-%d.yaml", vmid))
				out, err := exec.Command(talosctl, "validate", "--mode", "metal", "--config", rendered).CombinedOutput()
				require.NoErrorf(t, err, "talosctl validate:\n%s", out)
				assert.Equal(t, raised[vmid], renderedMaxPods(t, rendered))
			})
		}
	}
}
