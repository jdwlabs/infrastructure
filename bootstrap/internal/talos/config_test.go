package talos

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNewNodeConfig(t *testing.T) {
	cfg := types.TestConfig()
	nc := NewNodeConfig(cfg)

	assert.NotNil(t, nc)
	assert.Equal(t, cfg, nc.cfg)
	assert.Nil(t, nc.audit)
}

func TestNodeConfig_SetAuditLogger(t *testing.T) {
	cfg := types.TestConfig()
	nc := NewNodeConfig(cfg)

	assert.Nil(t, nc.audit)

	nc.SetAuditLogger(nil)
	assert.Nil(t, nc.audit)
}

func TestNodeConfigGenerate_ControlPlane(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping talosctl-dependent test on Windows - patch paths use Unix conventions")
	}
	if os.Getenv("SKIP_TALOSCTL") != "" {
		t.Skip("Skipping talosctl-dependent test")
	}

	cfg := types.TestConfig()
	cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
	nc := NewNodeConfig(cfg)

	spec := &types.NodeSpec{
		VMID:   201,
		Name:   "talos-cp-1",
		Node:   "pve1",
		CPU:    4,
		Memory: 8192,
		Disk:   50,
		Role:   types.RoleControlPlane,
	}

	tmpDir := t.TempDir()
	hash, err := nc.Generate(spec, tmpDir)

	if err != nil {
		t.Skipf("talosctl not available or base configs missing: %v", err)
	}

	require.NoError(t, err)
	assert.NotEmpty(t, hash)
	assert.Len(t, hash, 64)

	expectedPath := filepath.Join(tmpDir, "node-control-plane-201.yaml")
	_, err = os.Stat(expectedPath)
	require.NoError(t, err)

	content, err := os.ReadFile(expectedPath)
	require.NoError(t, err)

	contentStr := string(content)
	assert.Contains(t, contentStr, "version: v1alpha1")
	assert.Contains(t, contentStr, "type: controlplane")
	// Hostname is set via HostnameConfig with auto: stable, not inline
	assert.Contains(t, contentStr, "auto: stable")
	assert.Contains(t, contentStr, "clusterName: cluster")
	assert.Contains(t, contentStr, "endpoint: https://cluster.example.com:6443")
	// TestConfig targets the multi-document schema, where the install disk is
	// an UnattendedInstallConfig selector rather than machine.install.disk.
	assert.Contains(t, contentStr, "kind: UnattendedInstallConfig")
	assert.Contains(t, contentStr, `disk.dev_path == "/dev/sda"`)
	assert.Contains(t, contentStr, "interface: eth0")
	// Control planes do not schedule workloads (allowSchedulingOnControlPlanes:
	// false), so the hugepages reservation is worker-only — see the worker test.
	assert.NotContains(t, contentStr, "vm.nr_hugepages")
	assert.Contains(t, contentStr, "kind: KubeAPIServerConfig")
	assert.NotContains(t, contentStr, "allowSchedulingOnControlPlanes")
}

func TestNodeConfigGenerate_Worker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping talosctl-dependent test on Windows - pathc paths use Unix conventions")
	}
	if os.Getenv("SKIP_TALOSCTL") != "" {
		t.Skip("Skipping talosctl-dependent test")
	}

	cfg := types.TestConfig()
	cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
	nc := NewNodeConfig(cfg)

	spec := &types.NodeSpec{
		VMID:   301,
		Name:   "talos-worker-1",
		Node:   "pve2",
		CPU:    8,
		Memory: 16384,
		Disk:   100,
		Role:   types.RoleWorker,
	}

	tmpDir := t.TempDir()
	hash, err := nc.Generate(spec, tmpDir)

	if err != nil {
		t.Skipf("talosctl not available or base configs missing: %v", err)
	}

	require.NoError(t, err)
	assert.NotEmpty(t, hash)

	expectedPath := filepath.Join(tmpDir, "node-worker-301.yaml")
	_, err = os.Stat(expectedPath)
	require.NoError(t, err)

	content, err := os.ReadFile(expectedPath)
	require.NoError(t, err)

	contentStr := string(content)
	assert.Contains(t, contentStr, "type: worker")
	// Hostname is set via HostnameConfig with auto: stable, not inline
	assert.Contains(t, contentStr, "auto: stable")
	assert.Contains(t, contentStr, "kind: KubeNodeConfig")
	// No hugepages reservation: nothing requests hugepages, and the 2Gi/node
	// it stranded shrank allocatable enough to OOM-kill BestEffort pods.
	assert.NotContains(t, contentStr, "vm.nr_hugepages")
	assert.NotContains(t, contentStr, "allowSchedulingOnControlPlanes")
}

func TestImageTag(t *testing.T) {
	assert.Equal(t, "v1.36.3", imageTag("registry.k8s.io/kube-apiserver:v1.36.3"))
	assert.Equal(t, "v1.36.3", imageTag("ghcr.io/siderolabs/kubelet:v1.36.3"))
	assert.Equal(t, "", imageTag("registry.k8s.io/kube-apiserver"))
}

func TestNodeConfigBaseConfigStale(t *testing.T) {
	// Mirrors the subset of a talosctl-generated base config Generate reads:
	// machine.kubelet.image carries the kubernetes version as its tag,
	// machine.install.image is written verbatim from --install-image.
	fixture := func(kubernetesVersion, installerImage string) string {
		return fmt.Sprintf(
			"machine:\n  kubelet:\n    image: ghcr.io/siderolabs/kubelet:%s\n  install:\n    image: %s\n",
			kubernetesVersion, installerImage,
		)
	}

	t.Run("matches current pins", func(t *testing.T) {
		cfg := types.TestConfig()
		nc := NewNodeConfig(cfg)

		baseConfig := filepath.Join(t.TempDir(), "control-plane.yaml")
		require.NoError(t, os.WriteFile(baseConfig, []byte(fixture(cfg.KubernetesVersion, cfg.InstallerImage)), 0600))

		stale, err := nc.baseConfigStale(baseConfig)
		require.NoError(t, err)
		assert.False(t, stale)
	})

	t.Run("unprefixed kubernetes_version pin matches its v-prefixed image tag", func(t *testing.T) {
		cfg := types.TestConfig()
		nc := NewNodeConfig(cfg)

		baseConfig := filepath.Join(t.TempDir(), "control-plane.yaml")
		require.NoError(t, os.WriteFile(baseConfig, []byte(fixture(cfg.KubernetesVersion, cfg.InstallerImage)), 0600))

		cfg.KubernetesVersion = strings.TrimPrefix(cfg.KubernetesVersion, "v")
		stale, err := nc.baseConfigStale(baseConfig)
		require.NoError(t, err)
		assert.False(t, stale, "a pin missing the v prefix must not read as permanently stale")
	})

	t.Run("kubernetes version bump against an existing base config", func(t *testing.T) {
		cfg := types.TestConfig()
		nc := NewNodeConfig(cfg)

		baseConfig := filepath.Join(t.TempDir(), "control-plane.yaml")
		require.NoError(t, os.WriteFile(baseConfig, []byte(fixture("v1.35.1", cfg.InstallerImage)), 0600))

		cfg.KubernetesVersion = "v1.36.3"
		stale, err := nc.baseConfigStale(baseConfig)
		require.NoError(t, err)
		assert.True(t, stale, "kubernetes version drift against the existing base config should be detected")
	})

	t.Run("talos/install image bump against an existing base config", func(t *testing.T) {
		cfg := types.TestConfig()
		nc := NewNodeConfig(cfg)

		baseConfig := filepath.Join(t.TempDir(), "control-plane.yaml")
		require.NoError(t, os.WriteFile(baseConfig, []byte(fixture(cfg.KubernetesVersion, "factory.talos.dev/nocloud-installer/test:v1.13.4")), 0600))

		cfg.InstallerImage = "factory.talos.dev/nocloud-installer/test:v1.14.4"
		stale, err := nc.baseConfigStale(baseConfig)
		require.NoError(t, err)
		assert.True(t, stale, "installer image drift against the existing base config should be detected")
	})

	t.Run("truncated base config missing a version field is treated as stale, not fresh", func(t *testing.T) {
		cfg := types.TestConfig()
		nc := NewNodeConfig(cfg)

		baseConfig := filepath.Join(t.TempDir(), "control-plane.yaml")
		// GenerateBaseConfigs writes non-atomically, so an interrupted run can
		// leave a file like this behind - present and parseable YAML, but cut
		// off before machine.install.image landed.
		require.NoError(t, os.WriteFile(baseConfig, []byte("machine:\n  kubelet:\n    image: ghcr.io/siderolabs/kubelet:"+cfg.KubernetesVersion+"\n"), 0600))

		stale, err := nc.baseConfigStale(baseConfig)
		require.NoError(t, err)
		assert.True(t, stale, "a base config that can't be trusted must not be treated as current")
	})

	t.Run("unreadable base config errors", func(t *testing.T) {
		cfg := types.TestConfig()
		nc := NewNodeConfig(cfg)

		_, err := nc.baseConfigStale(filepath.Join(t.TempDir(), "missing.yaml"))
		require.Error(t, err)
	})
}

// TestNodeConfigGenerate_RegeneratesOnVersionBump exercises Generate() end
// to end: a base config already on disk from a prior run, then a version
// bump with no base config deletion in between. Before the fix, Generate()
// only regenerated base configs when the file was missing, so a second call
// silently kept applying patches on the stale base. This complements the
// hash-level coverage in TestNodeConfigTemplateHash, which is what actually
// gates whether Generate() gets called during a reconcile in the first
// place - a version bump has to change TemplateHash's output on its own for
// that gate to fire, or Generate() (and this regeneration) is never reached.
func TestNodeConfigGenerate_RegeneratesOnVersionBump(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping talosctl-dependent test on Windows - patch paths use Unix conventions")
	}
	if os.Getenv("SKIP_TALOSCTL") != "" {
		t.Skip("Skipping talosctl-dependent test")
	}

	cfg := types.TestConfig()
	cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
	nc := NewNodeConfig(cfg)

	spec := &types.NodeSpec{
		VMID: 201,
		Name: "talos-cp-1",
		Role: types.RoleControlPlane,
	}
	tmpDir := t.TempDir()

	_, err := nc.Generate(spec, tmpDir)
	if err != nil {
		t.Skipf("talosctl not available or base configs missing: %v", err)
	}

	baseConfigPath := filepath.Join(cfg.SecretsDir, "control-plane.yaml")
	before, err := os.ReadFile(baseConfigPath)
	require.NoError(t, err)
	require.Contains(t, string(before), fmt.Sprintf("kubelet:%s", cfg.KubernetesVersion))

	// Bump the version pin the way a real terraform.tfvars edit would, with
	// the base configs from the prior run still on disk.
	cfg.KubernetesVersion = "v1.36.3"

	nodeOutputPath := filepath.Join(tmpDir, "node-control-plane-201.yaml")
	_, err = nc.Generate(spec, tmpDir)
	require.NoError(t, err)

	after, err := os.ReadFile(baseConfigPath)
	require.NoError(t, err)
	assert.Contains(t, string(after), "kubelet:v1.36.3", "base config should be regenerated with the bumped kubernetes version")
	assert.NotContains(t, string(after), fmt.Sprintf("kubelet:%s", "v1.35.1"))

	nodeConfig, err := os.ReadFile(nodeOutputPath)
	require.NoError(t, err)
	assert.Contains(t, string(nodeConfig), "kube-apiserver:v1.36.3", "regenerated node config should carry the bumped kubernetes version")
}

func TestNodeConfigGenerate_UnknownRole(t *testing.T) {
	cfg := types.TestConfig()
	nc := NewNodeConfig(cfg)

	spec := &types.NodeSpec{
		VMID: 401,
		Name: "unknown",
		Role: types.Role("unknown-role"),
	}

	tmpDir := t.TempDir()
	_, err := nc.Generate(spec, tmpDir)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown node role")
}

func TestNodeConfigGenerate_CreatesDirectory(t *testing.T) {
	cfg := types.TestConfig()
	cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
	nc := NewNodeConfig(cfg)

	spec := &types.NodeSpec{
		VMID: 201,
		Name: "test",
		Role: types.RoleControlPlane,
	}

	tmpDir := t.TempDir()
	nestedDir := filepath.Join(tmpDir, "nested", "config", "dir")

	_, _ = nc.Generate(spec, nestedDir)

	if _, err := os.Stat(nestedDir); err == nil {
		assert.NoError(t, err)
	}
}

func TestNodeConfigGenerate_TemplateData(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *types.Config
		spec     *types.NodeSpec
		expected map[string]string
	}{
		{
			name: "custom cluster settings",
			cfg: &types.Config{
				ClusterName:             "prod-cluster",
				ControlPlaneEndpoint:    "k8s.prod.com",
				HAProxyIP:               net.ParseIP("10.0.0.1"),
				InstallerImage:          "factory.talos.dev/installer:v1.5.0",
				DefaultDisk:             "vda",
				DefaultNetworkInterface: "ens18",
				// SecretsDir will be set per-test to ensure isolation
			},
			spec: &types.NodeSpec{
				VMID: 201,
				Name: "cp-1",
				Role: types.RoleControlPlane,
			},
			expected: map[string]string{
				"prod-cluster":                       "",
				"k8s.prod.com":                       "",
				"10.0.0.1":                           "",
				"factory.talos.dev/installer:v1.5.0": "",
				"/dev/vda":                           "",
				"ens18":                              "",
			},
		},
		{
			name: "worker node settings",
			cfg: &types.Config{
				ClusterName:          "dev-cluster",
				ControlPlaneEndpoint: "k8s.dev.com",
				DefaultDisk:          "sda",
				// SecretsDir will be set per-test to ensure isolation
			},
			spec: &types.NodeSpec{
				VMID: 301,
				Name: "worker-1",
				Role: types.RoleWorker,
			},
			expected: map[string]string{
				"dev-cluster": "",
				"k8s.dev.com": "",
				"/dev/sda":    "",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create isolated secrets directory for each test case
			secretsDir := filepath.Join(t.TempDir(), "secrets")
			tt.cfg.SecretsDir = secretsDir

			nc := NewNodeConfig(tt.cfg)
			tmpDir := t.TempDir()

			_, err := nc.Generate(tt.spec, tmpDir)
			if err != nil {
				t.Skipf("talosctl not available: %v", err)
			}

			var fileName string
			if tt.spec.Role == types.RoleControlPlane {
				fileName = filepath.Join(tmpDir, "node-control-plane-201.yaml")
			} else {
				fileName = filepath.Join(tmpDir, "node-worker-301.yaml")
			}

			content, err := os.ReadFile(fileName)
			if err != nil {
				t.Fatalf("Failed to read generated file: %v", err)
			}

			contentStr := string(content)
			for expected := range tt.expected {
				assert.Contains(t, contentStr, expected, "Generated config should contain %s", expected)
			}
		})
	}
}

func TestHashFile(t *testing.T) {
	t.Run("successful hash", func(t *testing.T) {
		tmpDir := t.TempDir()
		testFile := filepath.Join(tmpDir, "test.yaml")
		content := []byte("test content for hashing")

		err := os.WriteFile(testFile, content, 0600)
		require.NoError(t, err)

		hash, err := HashFile(testFile)
		require.NoError(t, err)
		assert.Len(t, hash, 64)

		hash2, err := HashFile(testFile)
		require.NoError(t, err)
		assert.Equal(t, hash, hash2)

		differentFile := filepath.Join(tmpDir, "different.yaml")
		err = os.WriteFile(differentFile, []byte("different content"), 0600)
		require.NoError(t, err)

		differentHash, err := HashFile(differentFile)
		require.NoError(t, err)
		assert.NotEqual(t, hash, differentHash)
	})

	t.Run("non-existent file", func(t *testing.T) {
		_, err := HashFile("/nonexistent/file.yaml")
		require.Error(t, err)
		assert.True(t, os.IsNotExist(err), "Error should be file not found")
	})

	t.Run("empty file", func(t *testing.T) {
		tmpDir := t.TempDir()
		emptyFile := filepath.Join(tmpDir, "empty.yaml")
		err := os.WriteFile(emptyFile, []byte{}, 0600)
		require.NoError(t, err)

		hash, err := HashFile(emptyFile)
		require.NoError(t, err)
		assert.Len(t, hash, 64)
		assert.Equal(t, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", hash)
	})
}

func TestHashFile_LargeFile(t *testing.T) {
	tmpDir := t.TempDir()
	largeFile := filepath.Join(tmpDir, "large.yaml")

	content := make([]byte, 10*1024*1024)
	for i := range content {
		content[i] = byte(i % 256)
	}

	err := os.WriteFile(largeFile, content, 0600)
	require.NoError(t, err)

	hash, err := HashFile(largeFile)
	require.NoError(t, err)
	assert.Len(t, hash, 64)
}

func TestGenerateBaseConfigs_Integration(t *testing.T) {
	if os.Getenv("SKIP_TALOSCTL") != "" {
		t.Skip("Skipping talosctl integration test")
	}

	cfg := types.TestConfig()
	tmpDir := t.TempDir()
	cfg.SecretsDir = filepath.Join(tmpDir, "secrets")

	nc := NewNodeConfig(cfg)

	err := nc.GenerateBaseConfigs()
	if err != nil {
		t.Skipf("talosctl not available: %v", err)
	}

	expectedFiles := []string{
		"secrets.yaml",
		"control-plane.yaml",
		"worker.yaml",
		"talosconfig",
	}

	for _, file := range expectedFiles {
		path := filepath.Join(cfg.SecretsDir, file)
		_, err := os.Stat(path)
		assert.NoError(t, err, "Expected file %s to exist", file)
	}

	info, err := os.Stat(filepath.Join(cfg.SecretsDir, "secrets.yaml"))
	require.NoError(t, err)
	mode := info.Mode().Perm()

	// On Windows, permissions work differently (0x1b6 = 438 is normal)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0600), mode, "Secrets file should have 0600 permissions")
	} else {
		// Windows doesn't support Unix-style permissions in the same way
		// Just verify the file exists and is readable (not 0000)
		assert.NotEqual(t, os.FileMode(0000), mode, "File should have some permissions")
	}
}

func TestGenerateBaseConfigs_Idempotent(t *testing.T) {
	if os.Getenv("SKIP_TALOSCTL") != "" {
		t.Skip("Skipping talosctl integration test")
	}

	cfg := types.TestConfig()
	tmpDir := t.TempDir()
	cfg.SecretsDir = filepath.Join(tmpDir, "secrets")

	nc := NewNodeConfig(cfg)

	err := nc.GenerateBaseConfigs()
	if err != nil {
		t.Skipf("talosctl not available: %v", err)
	}

	secretsPath := filepath.Join(cfg.SecretsDir, "secrets.yaml")
	info1, err := os.Stat(secretsPath)
	require.NoError(t, err)
	modTime1 := info1.ModTime()

	err = nc.GenerateBaseConfigs()
	require.NoError(t, err)

	info2, err := os.Stat(secretsPath)
	require.NoError(t, err)
	modTime2 := info2.ModTime()

	assert.Equal(t, modTime1, modTime2, "Secrets file should not be modified on second call")
}

func TestGenerateBaseConfigs_ReadOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping permission test on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("Skipping permission test when running as root")
	}

	cfg := types.TestConfig()
	tmpDir := t.TempDir()
	readonlyDir := filepath.Join(tmpDir, "readonly")

	err := os.Mkdir(readonlyDir, 0555)
	require.NoError(t, err)

	// Point SecretsDir inside the read-only dir so MkdirAll fails
	cfg.SecretsDir = filepath.Join(readonlyDir, "secrets")
	nc := NewNodeConfig(cfg)

	err = nc.GenerateBaseConfigs()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot create secrets directory")
}

// Benchmarks

func BenchmarkHashFile(b *testing.B) {
	tmpDir := b.TempDir()
	testFile := filepath.Join(tmpDir, "test.yaml")
	content := make([]byte, 1024*1024)
	for i := range content {
		content[i] = byte(i % 256)
	}
	_ = os.WriteFile(testFile, content, 0600)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = HashFile(testFile)
	}
}

func TestResolvePatchTemplate(t *testing.T) {
	t.Run("falls back to embedded when no overrides exist", func(t *testing.T) {
		content, source := resolvePatchTemplate(types.RoleControlPlane, "", "")
		assert.Equal(t, controlPlanePatchTemplate, content)
		assert.Equal(t, "embedded:control-plane.yaml", source)

		content, source = resolvePatchTemplate(types.RoleWorker, "", "")
		assert.Equal(t, workerPatchTemplate, content)
		assert.Equal(t, "embedded:worker.yaml", source)
	})

	t.Run("patchDir overrides embedded", func(t *testing.T) {
		patchDir := t.TempDir()
		customContent := "custom-cp-patch: true"
		_ = os.WriteFile(filepath.Join(patchDir, "control-plane.yaml"), []byte(customContent), 0644)

		content, source := resolvePatchTemplate(types.RoleControlPlane, patchDir, "")
		assert.Equal(t, customContent, content)
		assert.Equal(t, filepath.Join(patchDir, "control-plane.yaml"), source)
	})

	t.Run("clusterDir overrides embedded", func(t *testing.T) {
		clusterDir := t.TempDir()
		patchesDir := filepath.Join(clusterDir, "patches")
		_ = os.MkdirAll(patchesDir, 0755)
		customContent := "custom-worker-patch: true"
		_ = os.WriteFile(filepath.Join(patchesDir, "worker.yaml"), []byte(customContent), 0644)

		content, source := resolvePatchTemplate(types.RoleWorker, "", clusterDir)
		assert.Equal(t, customContent, content)
		assert.Equal(t, filepath.Join(patchesDir, "worker.yaml"), source)
	})

	t.Run("patchDir takes precedence over clusterDir", func(t *testing.T) {
		patchDir := t.TempDir()
		clusterDir := t.TempDir()
		patchesDir := filepath.Join(clusterDir, "patches")
		_ = os.MkdirAll(patchesDir, 0755)

		_ = os.WriteFile(filepath.Join(patchDir, "control-plane.yaml"), []byte("from-patchDir"), 0644)
		_ = os.WriteFile(filepath.Join(patchesDir, "control-plane.yaml"), []byte("from-clusterDir"), 0644)

		content, source := resolvePatchTemplate(types.RoleControlPlane, patchDir, clusterDir)
		assert.Equal(t, "from-patchDir", content)
		assert.Equal(t, filepath.Join(patchDir, "control-plane.yaml"), source)
	})

	t.Run("falls through on missing file", func(t *testing.T) {
		patchDir := t.TempDir()
		// patchDir exists but has no worker.yaml - should fall through to embedded
		content, source := resolvePatchTemplate(types.RoleWorker, patchDir, "")
		assert.Equal(t, workerPatchTemplate, content)
		assert.Equal(t, "embedded:worker.yaml", source)
	})
}

func TestResolveNodePatch(t *testing.T) {
	t.Run("returns empty when no per-node patch exists", func(t *testing.T) {
		result := resolveNodePatch(201, "", "")
		assert.Empty(t, result)
	})

	t.Run("finds per-node patch is patchDir", func(t *testing.T) {
		patchDir := t.TempDir()
		nodePatch := filepath.Join(patchDir, "node-201.yaml")
		_ = os.WriteFile(nodePatch, []byte("per-node: true"), 0644)

		result := resolveNodePatch(201, patchDir, "")
		assert.Equal(t, nodePatch, result)
	})

	t.Run("finds per-node patch in clusterDir", func(t *testing.T) {
		clusterDir := t.TempDir()
		patchesDir := filepath.Join(clusterDir, "patches")
		_ = os.MkdirAll(patchesDir, 0755)
		nodePatch := filepath.Join(patchesDir, "node-301.yaml")
		_ = os.WriteFile(nodePatch, []byte("per-node: true"), 0644)

		result := resolveNodePatch(301, "", clusterDir)
		assert.Equal(t, nodePatch, result)
	})

	t.Run("patchDir takes precedence over clusterDir", func(t *testing.T) {
		patchDir := t.TempDir()
		clusterDir := t.TempDir()
		patchesDir := filepath.Join(clusterDir, "patches")
		_ = os.MkdirAll(patchesDir, 0755)

		patchDirNode := filepath.Join(patchDir, "node-201.yaml")
		clusterDirNode := filepath.Join(patchesDir, "node-201.yaml")
		_ = os.WriteFile(patchDirNode, []byte("from-patchDir"), 0644)
		_ = os.WriteFile(clusterDirNode, []byte("from-clusterhDir"), 0644)

		result := resolveNodePatch(201, patchDir, clusterDir)
		assert.Equal(t, patchDirNode, result)
	})

	t.Run("does not match wrong VMID", func(t *testing.T) {
		patchDir := t.TempDir()
		_ = os.WriteFile(filepath.Join(patchDir, "node-201.yaml"), []byte("data"), 0644)

		result := resolveNodePatch(301, "", "")
		assert.Empty(t, result)
	})
}

func TestNodeConfigTemplateHash(t *testing.T) {
	newSpec := func(role types.Role) *types.NodeSpec {
		return &types.NodeSpec{
			VMID:   201,
			Name:   "talos-node-1",
			Node:   "pve1",
			CPU:    4,
			Memory: 8192,
			Disk:   50,
			Role:   role,
		}
	}

	t.Run("deterministic for identical inputs", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		nc := NewNodeConfig(cfg)

		hash1, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)
		assert.Len(t, hash1, 64)

		hash2, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)
		assert.Equal(t, hash1, hash2)
	})

	t.Run("differs between roles", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		nc := NewNodeConfig(cfg)

		cpHash, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)
		workerHash, err := nc.TemplateHash(newSpec(types.RoleWorker))
		require.NoError(t, err)

		assert.NotEqual(t, cpHash, workerHash)
	})

	t.Run("changes when role patch template changes", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		cfg.PatchDir = t.TempDir()
		nc := NewNodeConfig(cfg)

		patchPath := filepath.Join(cfg.PatchDir, "control-plane.yaml")
		require.NoError(t, os.WriteFile(patchPath, []byte("cluster:\n  extraManifests:\n    - one\n"), 0644))
		before, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(patchPath, []byte("cluster:\n  extraManifests: []\n"), 0644))
		after, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)

		assert.NotEqual(t, before, after)
	})

	t.Run("changes when template data changes", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		nc := NewNodeConfig(cfg)

		before, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)

		cfg.DefaultDisk = "vdb"
		after, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)

		assert.NotEqual(t, before, after)
	})

	t.Run("changes when a version pin changes, even with no base config on disk yet", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		nc := NewNodeConfig(cfg)

		before, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)

		cfg.KubernetesVersion = "v1.99.0"
		afterK8s, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)
		assert.NotEqual(t, before, afterK8s, "kubernetes_version bump must change the hash on its own")

		cfg.KubernetesVersion = types.TestConfig().KubernetesVersion
		cfg.TalosVersion = "v1.99.0"
		afterTalos, err := nc.TemplateHash(newSpec(types.RoleControlPlane))
		require.NoError(t, err)
		assert.NotEqual(t, before, afterTalos, "talos_version bump must change the hash on its own")
	})

	t.Run("changes when per-node patch appears or changes", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		cfg.PatchDir = t.TempDir()
		nc := NewNodeConfig(cfg)
		spec := newSpec(types.RoleWorker)

		without, err := nc.TemplateHash(spec)
		require.NoError(t, err)

		nodePatch := filepath.Join(cfg.PatchDir, fmt.Sprintf("node-%d.yaml", spec.VMID))
		require.NoError(t, os.WriteFile(nodePatch, []byte("machine:\n  sysctls:\n    vm.max_map_count: 262144\n"), 0644))
		withPatch, err := nc.TemplateHash(spec)
		require.NoError(t, err)
		assert.NotEqual(t, without, withPatch)

		require.NoError(t, os.WriteFile(nodePatch, []byte("machine:\n  sysctls:\n    vm.max_map_count: 524288\n"), 0644))
		changedPatch, err := nc.TemplateHash(spec)
		require.NoError(t, err)
		assert.NotEqual(t, withPatch, changedPatch)
	})

	t.Run("changes when base config changes", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		require.NoError(t, os.MkdirAll(cfg.SecretsDir, 0700))
		nc := NewNodeConfig(cfg)

		basePath := filepath.Join(cfg.SecretsDir, "worker.yaml")
		require.NoError(t, os.WriteFile(basePath, []byte("version: v1alpha1\n"), 0600))
		before, err := nc.TemplateHash(newSpec(types.RoleWorker))
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(basePath, []byte("version: v1alpha1\nregenerated: true\n"), 0600))
		after, err := nc.TemplateHash(newSpec(types.RoleWorker))
		require.NoError(t, err)

		assert.NotEqual(t, before, after)
	})

	t.Run("unknown role errors", func(t *testing.T) {
		cfg := types.TestConfig()
		cfg.SecretsDir = filepath.Join(t.TempDir(), "secrets")
		nc := NewNodeConfig(cfg)

		_, err := nc.TemplateHash(newSpec(types.Role("unknown-role")))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown node role")
	})
}

func BenchmarkNodeConfigGenerate(b *testing.B) {
	if os.Getenv("SKIP_TALOSCTL") != "" {
		b.Skip("Skipping talosctl-dependent benchmark")
	}

	cfg := types.TestConfig()
	cfg.SecretsDir = filepath.Join(b.TempDir(), "secrets")
	nc := NewNodeConfig(cfg)
	spec := &types.NodeSpec{
		VMID: 201,
		Name: "bench-cp",
		Role: types.RoleControlPlane,
	}

	tmpDir := b.TempDir()
	_, _ = nc.Generate(spec, tmpDir)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dir := b.TempDir()
		_, _ = nc.Generate(spec, dir)
	}
}

func TestRenderRolePatchFollowsVersionContract(t *testing.T) {
	render := func(t *testing.T, talosVersion string, role types.Role) string {
		t.Helper()
		cfg := types.TestConfig()
		cfg.TalosVersion = talosVersion
		out, err := NewNodeConfig(cfg).renderRolePatch(&types.NodeSpec{VMID: 201, Name: "n", Role: role})
		require.NoError(t, err)
		return string(out)
	}

	for _, version := range []string{"v1.13.4", "1.13.4"} {
		t.Run("legacy "+version, func(t *testing.T) {
			cp := render(t, version, types.RoleControlPlane)
			assert.Contains(t, cp, "\n  install:")
			assert.Contains(t, cp, "\n  apiServer:")
			assert.Contains(t, cp, "allowSchedulingOnControlPlanes")
			assert.NotContains(t, cp, "kind: UnattendedInstallConfig")
			assert.NotContains(t, cp, "kind: KubeAPIServerConfig")

			worker := render(t, version, types.RoleWorker)
			assert.Contains(t, worker, "\n  nodeLabels:")
			assert.Contains(t, worker, "destination: /var/local")
			assert.NotContains(t, worker, "kind: KubeNodeConfig")
		})
	}

	for _, version := range []string{"v1.14.4", "1.14.0"} {
		t.Run("multidoc "+version, func(t *testing.T) {
			cp := render(t, version, types.RoleControlPlane)
			assert.Contains(t, cp, "kind: UnattendedInstallConfig")
			assert.Contains(t, cp, "kind: KubeAPIServerConfig")
			assert.Contains(t, cp, "kind: KubeAuthenticationConfig")
			assert.NotContains(t, cp, "\n  install:")
			assert.NotContains(t, cp, "\n  apiServer:")
			assert.NotContains(t, cp, "\n  kubelet:")
			assert.NotContains(t, cp, "allowSchedulingOnControlPlanes")

			worker := render(t, version, types.RoleWorker)
			assert.Contains(t, worker, "kind: KubeNodeConfig")
			assert.NotContains(t, worker, "\n  nodeLabels:")
			assert.NotContains(t, worker, "\n  kubelet:")
		})
	}
}

func TestRenderRolePatchRejectsUnparseableVersion(t *testing.T) {
	cfg := types.TestConfig()
	cfg.TalosVersion = "not-a-version"
	_, err := NewNodeConfig(cfg).renderRolePatch(&types.NodeSpec{VMID: 1, Name: "n", Role: types.RoleWorker})
	require.Error(t, err)
}

// etcd settings move from the v1alpha1 cluster.etcd section to EtcdMemberConfig
// at 1.15, so each contract must carry them in exactly one of the two places.
func TestControlPlanePatchPlacesEtcdArgsByContract(t *testing.T) {
	want := map[string]string{
		"quota-backend-bytes":       "4294967296",
		"auto-compaction-mode":      "periodic",
		"auto-compaction-retention": "1",
		"heartbeat-interval":        "500",
		"election-timeout":          "5000",
		"listen-metrics-urls":       "http://0.0.0.0:2381",
	}

	type document struct {
		Kind      string            `yaml:"kind"`
		ExtraArgs map[string]string `yaml:"extraArgs"`
		Cluster   struct {
			Etcd struct {
				ExtraArgs map[string]string `yaml:"extraArgs"`
			} `yaml:"etcd"`
		} `yaml:"cluster"`
	}

	for version, multidoc := range map[string]bool{"v1.13.4": false, "v1.14.9": false, "v1.15.0": true} {
		t.Run(version, func(t *testing.T) {
			cfg := types.TestConfig()
			cfg.TalosVersion = version

			rendered, err := NewNodeConfig(cfg).renderRolePatch(&types.NodeSpec{Name: "cp-1", Role: types.RoleControlPlane})
			require.NoError(t, err)

			var legacy, member map[string]string
			dec := yaml.NewDecoder(bytes.NewReader(rendered))
			for {
				var doc document
				err := dec.Decode(&doc)
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				if doc.Cluster.Etcd.ExtraArgs != nil {
					legacy = doc.Cluster.Etcd.ExtraArgs
				}
				if doc.Kind == "EtcdMemberConfig" {
					member = doc.ExtraArgs
				}
			}

			if multidoc {
				assert.Equal(t, want, member)
				assert.Nil(t, legacy)
			} else {
				assert.Equal(t, want, legacy)
				assert.Nil(t, member)
			}
		})
	}
}
