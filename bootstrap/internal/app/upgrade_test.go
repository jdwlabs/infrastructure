package app

import (
	"context"
	"errors"
	"net"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/talos"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

// testLogger returns a test-scoped zap logger that writes to the test output buffer.
func testLogger(t *testing.T) *zap.Logger {
	return zaptest.NewLogger(t)
}

var errUpgradeFailed = errors.New("upgrade failed on node")

// TestBuildUpgradePlan_OrderingAndFiltering verifies that the upgrade plan puts
// control planes before workers, sorts each group by VMID, and respects the
// --nodes IP filter.
func TestBuildUpgradePlan_OrderingAndFiltering(t *testing.T) {
	deployed := &types.ClusterState{
		ControlPlanes: []types.NodeState{
			{VMID: 202, IP: net.ParseIP("192.168.1.22")},
			{VMID: 201, IP: net.ParseIP("192.168.1.21")},
		},
		Workers: []types.NodeState{
			{VMID: 302, IP: net.ParseIP("192.168.1.42")},
			{VMID: 301, IP: net.ParseIP("192.168.1.41")},
		},
	}

	t.Run("all nodes, no filter — CPs first, sorted by VMID", func(t *testing.T) {
		plan := buildUpgradePlan(deployed, nil)

		require.Len(t, plan, 4)
		assert.Equal(t, types.VMID(201), plan[0].VMID)
		assert.Equal(t, types.VMID(202), plan[1].VMID)
		assert.Equal(t, types.VMID(301), plan[2].VMID)
		assert.Equal(t, types.VMID(302), plan[3].VMID)

		assert.Equal(t, types.RoleControlPlane, plan[0].Role)
		assert.Equal(t, types.RoleControlPlane, plan[1].Role)
		assert.Equal(t, types.RoleWorker, plan[2].Role)
		assert.Equal(t, types.RoleWorker, plan[3].Role)
	})

	t.Run("IP filter restricts to matching nodes only", func(t *testing.T) {
		filter := []net.IP{net.ParseIP("192.168.1.21"), net.ParseIP("192.168.1.41")}
		plan := buildUpgradePlan(deployed, filter)

		require.Len(t, plan, 2)
		assert.Equal(t, types.VMID(201), plan[0].VMID)
		assert.Equal(t, types.VMID(301), plan[1].VMID)
	})

	t.Run("filter with no matching IPs returns empty plan", func(t *testing.T) {
		filter := []net.IP{net.ParseIP("10.0.0.1")}
		plan := buildUpgradePlan(deployed, filter)
		assert.Empty(t, plan)
	})

	t.Run("empty deployed state returns empty plan", func(t *testing.T) {
		plan := buildUpgradePlan(&types.ClusterState{}, nil)
		assert.Empty(t, plan)
	})
}

// TestBuildUpgradePlan_OnlyCPs verifies a cluster with only control planes works.
func TestBuildUpgradePlan_OnlyCPs(t *testing.T) {
	deployed := &types.ClusterState{
		ControlPlanes: []types.NodeState{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
		},
	}
	plan := buildUpgradePlan(deployed, nil)

	require.Len(t, plan, 1)
	assert.Equal(t, types.RoleControlPlane, plan[0].Role)
}

// TestBuildUpgradePlan_SortingStability verifies that the sort is stable and
// deterministic even when VMIDs are not pre-sorted.
func TestBuildUpgradePlan_SortingStability(t *testing.T) {
	deployed := &types.ClusterState{
		ControlPlanes: []types.NodeState{
			{VMID: 205, IP: net.ParseIP("192.168.1.25")},
			{VMID: 201, IP: net.ParseIP("192.168.1.21")},
			{VMID: 203, IP: net.ParseIP("192.168.1.23")},
		},
		Workers: []types.NodeState{
			{VMID: 305, IP: net.ParseIP("192.168.1.45")},
			{VMID: 301, IP: net.ParseIP("192.168.1.41")},
		},
	}

	plan := buildUpgradePlan(deployed, nil)

	require.Len(t, plan, 5)

	// Verify CPs are sorted
	assert.True(t, sort.SliceIsSorted(plan[:3], func(i, j int) bool {
		return plan[i].VMID < plan[j].VMID
	}))

	// Verify workers are sorted
	assert.True(t, sort.SliceIsSorted(plan[3:], func(i, j int) bool {
		return plan[i].VMID < plan[j].VMID
	}))
}

// TestParseNodeIPs_ValidAndInvalid verifies IP list parsing from CLI flags.
func TestParseNodeIPs_ValidAndInvalid(t *testing.T) {
	t.Run("valid comma-separated IPs", func(t *testing.T) {
		ips, err := parseNodeIPs("192.168.1.201,192.168.1.202")
		require.NoError(t, err)
		assert.Len(t, ips, 2)
	})

	t.Run("empty string returns nil", func(t *testing.T) {
		ips, err := parseNodeIPs("")
		require.NoError(t, err)
		assert.Nil(t, ips)
	})

	t.Run("invalid IP returns error", func(t *testing.T) {
		_, err := parseNodeIPs("not-an-ip")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid IP")
	})

	t.Run("mix of valid and invalid returns error", func(t *testing.T) {
		_, err := parseNodeIPs("192.168.1.201,bad")
		require.Error(t, err)
	})
}

const (
	testSchematic      = "b553b4a25d76e938fd7a9aaa7f887c06ea4ef75275e64f4630e6f8f739cf07df"
	otherSchematic     = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
	testInstallerRepo  = "factory.talos.dev/nocloud-installer/" + testSchematic
	testTargetImage    = testInstallerRepo + ":v1.13.4"
	testForkRepository = "ghcr.io/jdwlabs/talos-installer"
)

func TestUpgradeTargetMatches(t *testing.T) {
	tests := []struct {
		name      string
		image     string
		version   string
		schematic string
		want      bool
	}{
		{"same release and schematic", testTargetImage, "v1.13.4", testSchematic, true},
		{"older release", testTargetImage, "v1.12.3", testSchematic, false},
		{"other patch with shared prefix", testInstallerRepo + ":v1.13.40", "v1.13.4", testSchematic, false},
		{"other schematic", testTargetImage, "v1.13.4", otherSchematic, false},
		{"no schematic", testTargetImage, "v1.13.4", "", false},
		{"no version", testTargetImage, "", testSchematic, false},
		{"prerelease node is not the release", testTargetImage, "v1.13.4-rc.1", testSchematic, false},
		{"release node is not the prerelease", testTargetImage + "-rc.1", "v1.13.4", testSchematic, false},
		{"prerelease target", testTargetImage + "-beta.0", "v1.13.4-beta.0", testSchematic, true},
		{"digest", testTargetImage + "@sha256:" + strings.Repeat("a", 64), "v1.13.4", testSchematic, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, err := parseUpgradeTarget(tt.image)
			require.NoError(t, err)
			assert.Equal(t, tt.want, target.matches(nodeInstall{version: tt.version, schematic: tt.schematic}))
		})
	}
}

// TestRunUpgrade_RefusesUnverifiableImages verifies an image whose boot cannot
// be proven is refused before any node is contacted.
func TestRunUpgrade_RefusesUnverifiableImages(t *testing.T) {
	for _, image := range []string{
		testForkRepository + ":v1.15.0",
		"ghcr.io/siderolabs/installer:v1.13.4",
		"registry.lan:5000/nocloud-installer/" + testSchematic + ":v1.13.4",
		"factory.talos.dev/installer:v1.13.4",
		"factory.talos.dev/installer/" + testSchematic[:63] + ":v1.13.4",
		"factory.talos.dev/installer/" + testSchematic + ":v1.13.4",
		"factory.talos.dev/metal-installer/" + testSchematic + ":v1.13.4",
		"factory.talos.dev/nocloud-installer-secureboot/" + testSchematic + ":v1.13.4",
		testInstallerRepo,
		testInstallerRepo + ":",
		testInstallerRepo + "@sha256:abc123",
		testInstallerRepo + ":latest",
		testTargetImage + "@sha256:abc123",
		testTargetImage + "@sha256:" + strings.Repeat("a", 65),
		testInstallerRepo + ":1.13.4",
		testInstallerRepo + ":v1.13.4-iscsi.1",
	} {
		t.Run(image, func(t *testing.T) {
			deps := &mockUpgradeDeps{}
			err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, image, deps)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot be verified")
			assert.Zero(t, deps.upgradeCount)
			assert.Zero(t, deps.cordonCount)
			assert.Empty(t, deps.versionPolls, "no node may be contacted")
		})
	}
}

func TestUpgradeTargetMatches_Fork(t *testing.T) {
	const image = testForkRepository + ":v1.13.4-iscsi.2"
	const tag = "v1.13.4-iscsi.2"
	tests := []struct {
		name  string
		image string
		node  nodeInstall
		want  bool
	}{
		{"marker and release", image, nodeInstall{version: "v1.13.4", marker: tag}, true},
		{"digest", image + "@sha256:" + strings.Repeat("a", 64), nodeInstall{version: "v1.13.4", marker: tag}, true},
		{"two digit revision", testForkRepository + ":v1.13.4-iscsi.12",
			nodeInstall{version: "v1.13.4", marker: "v1.13.4-iscsi.12"}, true},
		{"prerelease", testForkRepository + ":v1.13.4-rc.1-iscsi.2",
			nodeInstall{version: "v1.13.4-rc.1", marker: "v1.13.4-rc.1-iscsi.2"}, true},
		{"stock image", image, nodeInstall{version: "v1.13.4", schematic: testSchematic}, false},
		{"no marker", image, nodeInstall{version: "v1.13.4"}, false},
		{"older revision", image, nodeInstall{version: "v1.13.4", marker: "v1.13.4-iscsi.1"}, false},
		{"newer revision", image, nodeInstall{version: "v1.13.4", marker: "v1.13.4-iscsi.3"}, false},
		{"revision with shared prefix", image, nodeInstall{version: "v1.13.4", marker: "v1.13.4-iscsi.20"}, false},
		{"wrong Talos version", image, nodeInstall{version: "v1.13.3", marker: tag}, false},
		{"marker of another Talos version", image, nodeInstall{version: "v1.13.4", marker: "v1.13.3-iscsi.2"}, false},
		{"release node is not the prerelease", testForkRepository + ":v1.13.4-rc.1-iscsi.2",
			nodeInstall{version: "v1.13.4", marker: "v1.13.4-rc.1-iscsi.2"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, err := parseUpgradeTarget(tt.image)
			require.NoError(t, err)
			assert.Equal(t, tt.want, target.matches(tt.node))
		})
	}
}

func TestRunUpgrade_RefusesOtherForkTags(t *testing.T) {
	for tag, want := range map[string]string{
		"v1.15.0-iscsi.1":       "no installer marker",
		"v1.15.0-iscsi":         "-iscsi.<n>",
		"v1.15.0-iscsi.0":       "-iscsi.<n>",
		"v1.15.0-iscsi.02":      "-iscsi.<n>",
		"v1.15.0-iscsi.x":       "-iscsi.<n>",
		"v1.15.0-iscsi.2-dirty": "-iscsi.<n>",
		"v1.15.0-custom.2":      "-iscsi.<n>",
		"1.15.0-iscsi.2":        "-iscsi.<n>",
		"latest":                "-iscsi.<n>",
	} {
		t.Run(tag, func(t *testing.T) {
			deps := &mockUpgradeDeps{}
			err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil,
				testForkRepository+":"+tag, deps)
			require.Error(t, err)
			assert.Contains(t, err.Error(), want)
			assert.Zero(t, deps.upgradeCount)
			assert.Empty(t, deps.versionPolls, "no node may be contacted")
		})
	}
}

func TestRunUpgrade_ForkTarget(t *testing.T) {
	const image = testForkRepository + ":v1.13.4-iscsi.3"
	tests := []struct {
		name     string
		version  string
		schem    string
		marker   string
		upgrades int
	}{
		{"already on it", "v1.13.4", "", "v1.13.4-iscsi.3", 0},
		{"stock image at the same release", "v1.13.4", testSchematic, "", 1},
		{"older revision at the same release", "v1.13.4", "", "v1.13.4-iscsi.2", 1},
		{"older release", "v1.12.3", testSchematic, "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := &mockUpgradeDeps{
				nodeVersions:   map[string]string{"192.168.1.41": tt.version},
				nodeSchematics: map[string]string{"192.168.1.41": tt.schem},
				nodeMarkers:    map[string]string{"192.168.1.41": tt.marker},
				oldPolls:       3,
			}
			err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, image, deps)
			require.NoError(t, err)
			assert.Equal(t, tt.upgrades, deps.upgradeCount)
			if tt.upgrades > 0 {
				assert.GreaterOrEqual(t, deps.versionPolls["192.168.1.41"], 5, "must wait for the marker")
			}
		})
	}
}

// TestRunUpgrade_ForkImageWithoutMarkerAborts covers a node that boots the
// target release but never shows the marker.
func TestRunUpgrade_ForkImageWithoutMarkerAborts(t *testing.T) {
	saved := upgradeNodeTimeout
	upgradeNodeTimeout = 50 * time.Millisecond
	defer func() { upgradeNodeTimeout = saved }()

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3"},
		noMarker:     true,
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil,
		testForkRepository+":v1.13.4-iscsi.2", deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not report the target release")
	assert.Equal(t, 1, deps.upgradeCount, "second control plane must not be upgraded")
}

func TestRunUpgrade_ForkTargetStopsOnUnidentifiedNode(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions:   map[string]string{"192.168.1.41": "v1.13.4"},
		nodeSchematics: map[string]string{"192.168.1.41": ""},
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil,
		testForkRepository+":v1.13.4-iscsi.2", deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "talosctl get extensions")
	assert.Zero(t, deps.upgradeCount)
	assert.Zero(t, deps.cordonCount)
}

func TestRunUpgrade_MovesForkNodeToFactoryImage(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions:   map[string]string{"192.168.1.41": "v1.13.4"},
		nodeSchematics: map[string]string{"192.168.1.41": ""},
		nodeMarkers:    map[string]string{"192.168.1.41": "v1.13.4-iscsi.2"},
		oldPolls:       3,
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 1, deps.upgradeCount)
}

func TestRunUpgrade_UpgradesOtherSchematicAtSameVersion(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions:   map[string]string{"192.168.1.41": "v1.13.4"},
		nodeSchematics: map[string]string{"192.168.1.41": otherSchematic},
		oldPolls:       3,
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 1, deps.upgradeCount)
	assert.GreaterOrEqual(t, deps.versionPolls["192.168.1.41"], 5,
		"the version already matches, so only the schematic proves the reboot")
}

func TestRunUpgrade_NoSchematicAtTargetReleaseStopsUntouched(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions:   map[string]string{"192.168.1.41": "v1.13.4"},
		nodeSchematics: map[string]string{"192.168.1.41": ""},
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "talosctl get extensions")
	assert.Zero(t, deps.upgradeCount)
	assert.Zero(t, deps.cordonCount)
}

// TestRunUpgrade_LateSchematicStopsUntouched covers an extensions list that is
// not populated yet: upgrading on that reading would let the wait pass as soon
// as the schematic appeared, before any reboot.
func TestRunUpgrade_LateSchematicStopsUntouched(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.41": "v1.13.4"},
		// the run reads once for the plan and once before acting
		emptySchematicReads: 2,
		stuck:               true,
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	assert.Zero(t, deps.upgradeCount, "no upgrade may be requested")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "talosctl get extensions")
	assert.Zero(t, deps.cordonCount)
	assert.Zero(t, deps.uncordonCount)
}

// TestRunUpgrade_KeepsPollingOnEmptySchematic verifies an empty reading after
// the reboot is waited out.
func TestRunUpgrade_KeepsPollingOnEmptySchematic(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions:        map[string]string{"192.168.1.41": "v1.12.3"},
		blankSchematicPolls: 3,
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 1, deps.upgradeCount)
	assert.GreaterOrEqual(t, deps.versionPolls["192.168.1.41"], 5)
}

// TestRunUpgrade_AbortsWhenSchematicNeverArrives covers a node that comes back
// on its previous installation at the same Talos version.
func TestRunUpgrade_AbortsWhenSchematicNeverArrives(t *testing.T) {
	saved := upgradeNodeTimeout
	upgradeNodeTimeout = 50 * time.Millisecond
	defer func() { upgradeNodeTimeout = saved }()

	deps := &mockUpgradeDeps{
		nodeVersions:   map[string]string{"192.168.1.21": "v1.13.4", "192.168.1.22": "v1.13.4"},
		nodeSchematics: map[string]string{"192.168.1.21": otherSchematic, "192.168.1.22": otherSchematic},
		stuck:          true,
	}
	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil, testTargetImage, deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), otherSchematic)
	assert.Equal(t, 1, deps.upgradeCount, "second control plane must not be upgraded")
}

func TestRunUpgrade_UnreadableNodeStopsUntouched(t *testing.T) {
	for name, mutate := range map[string]func(*mockUpgradeDeps){
		"version":   func(m *mockUpgradeDeps) { m.versionErr = errors.New("unreachable") },
		"schematic": func(m *mockUpgradeDeps) { m.schematicErr = errors.New("permission denied") },
	} {
		t.Run(name, func(t *testing.T) {
			deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.41": "v1.13.4"}}
			mutate(deps)
			err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "left untouched")
			assert.Zero(t, deps.upgradeCount)
			assert.Zero(t, deps.cordonCount)
			assert.Zero(t, deps.uncordonCount)
		})
	}
}

func TestRunUpgrade_EmptyVersionStopsUntouched(t *testing.T) {
	deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.41": ""}}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "left untouched")
	assert.Contains(t, err.Error(), "empty version")
	assert.Zero(t, deps.upgradeCount)
	assert.Zero(t, deps.cordonCount)
	assert.Zero(t, deps.uncordonCount)
}

func TestRunUpgrade_KeepsPollingOnEmptyVersion(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.41": "v1.12.3"},
		blankPolls:   3,
	}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 1, deps.upgradeCount)
	assert.GreaterOrEqual(t, deps.versionPolls["192.168.1.41"], 5)
}

// TestPrintUpgradePlan_UsesSchematic verifies --plan applies the same rule as a run.
func TestPrintUpgradePlan_UsesSchematic(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	a := &App{Cfg: types.TestConfig(), Logger: zap.New(core), proxmox: upgradeProxmox{}}
	a.Cfg.PlanMode = true
	deps := &mockUpgradeDeps{
		nodeVersions:   map[string]string{"192.168.1.21": "v1.13.4", "192.168.1.22": "v1.13.4", "192.168.1.23": "v1.13.4"},
		nodeSchematics: map[string]string{"192.168.1.22": otherSchematic, "192.168.1.23": ""},
	}

	state := twoCPState()
	state.ControlPlanes = append(state.ControlPlanes, types.NodeState{VMID: 203, IP: net.ParseIP("192.168.1.23")})
	require.NoError(t, a.runUpgradeWithState(context.Background(), state, nil, testTargetImage, deps))

	var actions []any
	for _, entry := range logs.FilterMessage("node").All() {
		actions = append(actions, entry.ContextMap()["action"])
	}
	assert.Equal(t, []any{"skip (already at target)", "upgrade", "none (no schematic or installer marker at the target release; a run stops here)"}, actions)
	assert.Zero(t, deps.upgradeCount)
}

// TestRunUpgrade_DryRunExitsEarly verifies that dry-run mode prints the plan
// and returns nil without making any API calls.
func TestRunUpgrade_DryRunExitsEarly(t *testing.T) {
	cfg := types.TestConfig()
	cfg.DryRun = true

	a := &App{
		proxmox: upgradeProxmox{},
		Cfg:     cfg,
		Logger:  testLogger(t),
	}

	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes: []types.NodeState{
			{VMID: 201, IP: net.ParseIP("192.168.1.21")},
		},
		Workers: []types.NodeState{
			{VMID: 301, IP: net.ParseIP("192.168.1.41")},
		},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage,
		&mockUpgradeDeps{})
	require.NoError(t, err)
}

// TestRunUpgrade_PlanModeExitsEarly verifies that plan mode is also a no-op.
func TestRunUpgrade_PlanModeExitsEarly(t *testing.T) {
	cfg := types.TestConfig()
	cfg.PlanMode = true
	cfg.DryRun = true

	a := &App{
		proxmox: upgradeProxmox{},
		Cfg:     cfg,
		Logger:  testLogger(t),
	}

	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes:      []types.NodeState{{VMID: 201, IP: net.ParseIP("192.168.1.21")}},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage,
		&mockUpgradeDeps{})
	require.NoError(t, err)
}

// TestRunUpgrade_SkipsNodeAlreadyAtVersion verifies that a node already at
// the target version is skipped without triggering an upgrade call.
func TestRunUpgrade_SkipsNodeAlreadyAtVersion(t *testing.T) {
	cfg := types.TestConfig()
	cfg.AutoApprove = true

	a := &App{
		proxmox: upgradeProxmox{},
		Cfg:     cfg,
		Logger:  testLogger(t),
	}

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{
			"192.168.1.21": "v1.13.4", // already at target
		},
	}

	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes:      []types.NodeState{{VMID: 201, IP: net.ParseIP("192.168.1.21")}},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 0, deps.upgradeCount, "node already at target version should not trigger upgrade")
}

// TestRunUpgrade_RerunRechecksNodeAlreadyAtTarget verifies that a worker which
// is already at the target still passes the post-upgrade gates, so a failed
// gate cannot be skipped by simply rerunning.
func TestRunUpgrade_RerunRechecksNodeAlreadyAtTarget(t *testing.T) {
	cfg := types.TestConfig()
	cfg.AutoApprove = true
	a := &App{Cfg: cfg, Logger: testLogger(t), proxmox: upgradeProxmox{}}

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.41": "v1.13.4"},
	}
	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		Workers:            []types.NodeState{{VMID: 301, IP: net.ParseIP("192.168.1.41")}},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 0, deps.upgradeCount)
	assert.Equal(t, 0, deps.cordonCount)
	assert.Equal(t, 1, deps.uncordonCount, "a skipped worker must still be uncordoned")

	deps.longhornErr = errors.New("degraded")
	err = a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)
	require.Error(t, err, "the Longhorn gate must hold across reruns")
}

// TestRunUpgrade_UpgradesNodeNotAtVersion verifies that a node behind the target
// version gets an upgrade call followed by the wait sequence.
func TestRunUpgrade_UpgradesNodeNotAtVersion(t *testing.T) {
	cfg := types.TestConfig()
	cfg.AutoApprove = true

	a := &App{
		proxmox: upgradeProxmox{},
		Cfg:     cfg,
		Logger:  testLogger(t),
	}

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{
			"192.168.1.21": "v1.12.3", // behind target
		},
	}

	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes:      []types.NodeState{{VMID: 201, IP: net.ParseIP("192.168.1.21")}},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 1, deps.upgradeCount, "node behind target should trigger exactly one upgrade call")
}

// TestRunUpgrade_WorkerCordonsAndUncordons verifies that worker upgrade calls
// cordon before and uncordon after the upgrade.
func TestRunUpgrade_WorkerCordonsAndUncordons(t *testing.T) {
	cfg := types.TestConfig()
	cfg.AutoApprove = true

	a := &App{
		proxmox: upgradeProxmox{},
		Cfg:     cfg,
		Logger:  testLogger(t),
	}

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{
			"192.168.1.41": "v1.12.3", // worker, behind target
		},
	}

	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		Workers:            []types.NodeState{{VMID: 301, IP: net.ParseIP("192.168.1.41")}},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 1, deps.cordonCount, "worker should be cordoned before upgrade")
	assert.Equal(t, 1, deps.uncordonCount, "worker should be uncordoned after upgrade")
}

// TestRunUpgrade_AbortOnFirstNodeFailure verifies that a failing upgrade on the
// first node aborts the entire run and returns an error.
func TestRunUpgrade_AbortOnFirstNodeFailure(t *testing.T) {
	cfg := types.TestConfig()
	cfg.AutoApprove = true

	a := &App{
		proxmox: upgradeProxmox{},
		Cfg:     cfg,
		Logger:  testLogger(t),
	}

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{
			"192.168.1.21": "v1.12.3",
			"192.168.1.22": "v1.12.3",
		},
		upgradeError: map[string]bool{
			"192.168.1.21": true, // first CP fails
		},
	}

	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes: []types.NodeState{
			{VMID: 201, IP: net.ParseIP("192.168.1.21")},
			{VMID: 202, IP: net.ParseIP("192.168.1.22")},
		},
	}

	err := a.runUpgradeWithState(context.Background(), deployed, nil, testTargetImage, deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rollback")
	// Second node should NOT have been upgraded
	assert.Equal(t, 1, deps.upgradeCount, "upgrade should abort after first failure")
}

// TestMain shortens the post-upgrade poll so tests do not sleep.
func TestMain(m *testing.M) {
	upgradePollInterval = time.Millisecond
	os.Exit(m.Run())
}

func singleWorkerState() *types.ClusterState {
	return &types.ClusterState{
		BootstrapCompleted: true,
		Workers:            []types.NodeState{{VMID: 301, IP: net.ParseIP("192.168.1.41")}},
	}
}

func twoCPState() *types.ClusterState {
	return &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes: []types.NodeState{
			{VMID: 201, IP: net.ParseIP("192.168.1.21")},
			{VMID: 202, IP: net.ParseIP("192.168.1.22")},
		},
	}
}

func autoApproveApp(t *testing.T) *App {
	cfg := types.TestConfig()
	cfg.AutoApprove = true
	return &App{Cfg: cfg, Logger: testLogger(t), proxmox: upgradeProxmox{}}
}

// TestRunUpgrade_WaitsForRebootIntoTarget verifies the run does not move on
// while the node still reports the old version, which is what it does between
// accepting the upgrade and rebooting.
func TestRunUpgrade_WaitsForRebootIntoTarget(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3"},
		oldPolls:     3,
	}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, 2, deps.upgradeCount)
	assert.GreaterOrEqual(t, deps.versionPolls["192.168.1.21"], 4,
		"must keep polling until the node reports the target release")
}

// TestRunUpgrade_AbortsWhenNodeNeverReportsTarget verifies a node that never
// reboots into the target fails the run instead of letting the next node go.
func TestRunUpgrade_AbortsWhenNodeNeverReportsTarget(t *testing.T) {
	saved := upgradeNodeTimeout
	upgradeNodeTimeout = 50 * time.Millisecond
	defer func() { upgradeNodeTimeout = saved }()

	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3"},
		stuck:        true,
	}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil, testTargetImage, deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not report the target release")
	assert.Equal(t, 1, deps.upgradeCount, "second control plane must not be upgraded")
}

// TestRunUpgrade_GateFailuresAbort verifies every post-upgrade gate is fatal:
// moving on to the next node after a failed gate is how quorum or the last
// good Longhorn replica is lost.
func TestRunUpgrade_GateFailuresAbort(t *testing.T) {
	tests := []struct {
		name     string
		state    *types.ClusterState
		mutate   func(*mockUpgradeDeps)
		wantErr  string
		upgrades int
	}{
		{"node name unresolvable aborts before upgrading", twoCPState(),
			func(m *mockUpgradeDeps) { m.nodeNameErr = errors.New("kubectl down") }, "resolve kubernetes node name", 0},
		{"etcd not healthy", twoCPState(),
			func(m *mockUpgradeDeps) { m.etcdErr = errors.New("timeout") }, "etcd not healthy", 1},
		{"node not Ready", twoCPState(),
			func(m *mockUpgradeDeps) { m.readyErr = errors.New("timeout") }, "not Ready", 1},
		{"uncordon fails", singleWorkerState(),
			func(m *mockUpgradeDeps) { m.uncordonErr = errors.New("forbidden") }, "uncordon worker", 1},
		{"longhorn degraded", singleWorkerState(),
			func(m *mockUpgradeDeps) { m.longhornErr = errors.New("2 degraded") }, "longhorn volumes degraded", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := &mockUpgradeDeps{nodeVersions: map[string]string{
				"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3", "192.168.1.41": "v1.12.3",
			}}
			tt.mutate(deps)

			err := autoApproveApp(t).runUpgradeWithState(context.Background(), tt.state, nil, testTargetImage, deps)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.upgrades, deps.upgradeCount)
		})
	}
}

// TestRunUpgrade_EtcdGateQueriesUpgradedNode verifies etcd is checked through
// the upgraded member, expecting every control plane, not through a peer that
// would answer while that member is still down.
func TestRunUpgrade_EtcdGateQueriesUpgradedNode(t *testing.T) {
	deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3"}}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil, testTargetImage, deps)
	require.NoError(t, err)
	assert.Equal(t, []string{"192.168.1.21", "192.168.1.22"}, deps.etcdIPs)
	assert.Equal(t, 2, deps.etcdExpected)
}

// TestRunUpgrade_RollbackAdvice verifies a rollback is suggested only when an
// upgrade was requested, so a healthy node is not rolled back.
func TestRunUpgrade_RollbackAdvice(t *testing.T) {
	saved := upgradeNodeTimeout
	upgradeNodeTimeout = 50 * time.Millisecond
	defer func() { upgradeNodeTimeout = saved }()

	const suggest = "use `talosctl rollback` on that node if needed"
	tests := []struct {
		name    string
		version string
		mutate  func(*mockUpgradeDeps)
		want    string
	}{
		{"unreadable node", "v1.12.3", func(m *mockUpgradeDeps) { m.schematicErr = errors.New("denied") },
			"nothing was changed on the node"},
		{"node name unresolvable", "v1.12.3", func(m *mockUpgradeDeps) { m.nodeNameErr = errors.New("down") },
			"nothing was changed on the node"},
		{"upgrade request fails", "v1.12.3",
			func(m *mockUpgradeDeps) { m.upgradeError = map[string]bool{"192.168.1.41": true} },
			"may not have reached the node: check it, and use `talosctl rollback` only if " +
				"its version, schematic or installer marker changed from version v1.12.3, schematic " + testSchematic},
		{"node never reports the target", "v1.12.3", func(m *mockUpgradeDeps) { m.stuck = true },
			"has not reported the target: check it, and use `talosctl rollback` only if " +
				"its version, schematic or installer marker changed from version v1.12.3, schematic " + testSchematic},
		{"node without a schematic never reports the target", "v1.12.3",
			func(m *mockUpgradeDeps) {
				m.stuck = true
				m.nodeSchematics = map[string]string{"192.168.1.41": ""}
			},
			"changed from version v1.12.3, schematic none"},
		{"gate fails after upgrading", "v1.12.3", func(m *mockUpgradeDeps) { m.readyErr = errors.New("timeout") }, suggest},
		{"gate fails on a node already at target", "v1.13.4",
			func(m *mockUpgradeDeps) { m.longhornErr = errors.New("degraded") }, "this run did not upgrade the node"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.41": tt.version}}
			tt.mutate(deps)

			err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			if tt.want != suggest {
				assert.NotContains(t, err.Error(), suggest)
			}
		})
	}
}

// mockUpgradeDeps is a test double for the Talos+kubectl API calls made during
// upgrade. A successful Upgrade makes the node report the target release and
// schematic after oldPolls further version polls, unless stuck is set. A node
// absent from nodeSchematics starts on testSchematic.
type mockUpgradeDeps struct {
	// cordoned is the address of a node that takes no pods, and listErr fails
	// listing the nodes.
	cordoned      string
	listErr       error
	nodeVersions  map[string]string
	upgradeError  map[string]bool
	upgradeCount  int
	cordonCount   int
	uncordonCount int

	oldPolls     int
	blankPolls   int
	stuck        bool
	versionPolls map[string]int
	upgraded     map[string]int

	nodeSchematics      map[string]string
	emptySchematicReads int
	schematicReads      int
	blankSchematicPolls int
	versionErr          error
	schematicErr        error

	nodeMarkers map[string]string
	noMarker    bool
	images      map[string]string

	nodeNameErr error
	etcdErr     error
	readyErr    error
	uncordonErr error
	longhornErr error

	etcdIPs      []string
	etcdExpected int

	// moved and renamed say when another machine answers at an address, or holds
	// the node name found there.
	moved, renamed func(address string) bool
}

func (m *mockUpgradeDeps) NodeVersion(_ context.Context, ip net.IP) (string, error) {
	key := ip.String()
	if m.versionPolls == nil {
		m.versionPolls = map[string]int{}
	}
	m.versionPolls[key]++
	if m.versionErr != nil {
		return "", m.versionErr
	}
	if start, ok := m.upgraded[key]; ok && m.versionPolls[key]-start <= m.blankPolls {
		return "", nil
	}
	if m.rebooted(key) {
		return "v1.13.4", nil
	}
	if v, ok := m.nodeVersions[key]; ok {
		return v, nil
	}
	return "", nil
}

func (m *mockUpgradeDeps) rebooted(key string) bool {
	start, ok := m.upgraded[key]
	return ok && !m.stuck && m.versionPolls[key]-start > m.oldPolls
}

func (m *mockUpgradeDeps) NodeExtensions(_ context.Context, ip net.IP) (map[string]string, error) {
	if m.schematicErr != nil {
		return nil, m.schematicErr
	}
	m.schematicReads++
	if m.schematicReads <= m.emptySchematicReads {
		return nil, nil
	}
	key := ip.String()
	if start, ok := m.upgraded[key]; ok && m.versionPolls[key]-start <= m.blankSchematicPolls {
		return nil, nil
	}
	schematic, marker := testSchematic, m.nodeMarkers[key]
	if current, ok := m.nodeSchematics[key]; ok {
		schematic = current
	}
	if m.rebooted(key) {
		schematic, marker = testSchematic, ""
		if tag, fork := strings.CutPrefix(m.images[key], testForkRepository+":"); fork {
			schematic, marker = "", tag
			if m.noMarker {
				marker = ""
			}
		}
	}
	extensions := map[string]string{"iscsi-tools": "v0.2.0"}
	if schematic != "" {
		extensions[talos.SchematicExtension] = schematic
	}
	if marker != "" {
		extensions[talos.InstallerMarkerExtension] = marker
	}
	return extensions, nil
}

func (m *mockUpgradeDeps) Upgrade(_ context.Context, ip net.IP, image string) error {
	m.upgradeCount++
	if m.upgradeError != nil && m.upgradeError[ip.String()] {
		return errUpgradeFailed
	}
	if m.upgraded == nil {
		m.upgraded = map[string]int{}
		m.images = map[string]string{}
	}
	if m.versionPolls == nil {
		m.versionPolls = map[string]int{}
	}
	m.upgraded[ip.String()] = m.versionPolls[ip.String()]
	m.images[ip.String()] = image
	return nil
}

func (m *mockUpgradeDeps) WaitForEtcdMembers(_ context.Context, ip net.IP, expected int, _ time.Duration) error {
	m.etcdIPs = append(m.etcdIPs, ip.String())
	m.etcdExpected = expected
	return m.etcdErr
}

// upgradeProxmox holds the VMs of the upgrade tests, each with the system UUID
// the machine at its usual address reports.
type upgradeProxmox struct{}

func (upgradeProxmox) VMUUID(_ context.Context, vmid int) (string, bool, string, error) {
	addresses := map[int]string{201: "192.168.1.21", 202: "192.168.1.22", 203: "192.168.1.23",
		301: "192.168.1.41", 302: "192.168.1.42"}
	return "uuid-" + addresses[vmid], addresses[vmid] != "", "", nil
}

// machine is the system UUID answering at an address.
func (m *mockUpgradeDeps) machine(key string) string {
	if m.moved != nil && m.moved(key) {
		return "uuid-another"
	}
	return "uuid-" + key
}

func (m *mockUpgradeDeps) SystemUUID(_ context.Context, ip net.IP) (string, error) {
	return m.machine(ip.String()), nil
}

func (m *mockUpgradeDeps) GetParsedNodes(context.Context) ([]kubectl.KubeNode, error) {
	if m.cordoned == "" {
		return nil, m.listErr
	}
	return []kubectl.KubeNode{{Name: "node-" + m.cordoned, IP: m.cordoned, Status: "Ready,SchedulingDisabled"}}, nil
}

func (m *mockUpgradeDeps) NodeSystemUUIDs(context.Context) (map[string]string, error) {
	uuids := map[string]string{}
	for _, address := range []string{"192.168.1.21", "192.168.1.22", "192.168.1.23", "192.168.1.41", "192.168.1.42"} {
		uuids["node-"+address] = "uuid-" + address
		if m.renamed != nil && m.renamed(address) {
			uuids["node-"+address] = "uuid-another"
		}
	}
	return uuids, nil
}

func (m *mockUpgradeDeps) GetNodeNameByIP(_ context.Context, ip net.IP) (string, error) {
	if m.nodeNameErr != nil {
		return "", m.nodeNameErr
	}
	return "node-" + ip.String(), nil
}

func (m *mockUpgradeDeps) WaitForNodeReady(_ context.Context, _ string, _ time.Duration) error {
	return m.readyErr
}

func (m *mockUpgradeDeps) CordonNode(_ context.Context, _ string) error {
	m.cordonCount++
	return nil
}

func (m *mockUpgradeDeps) UncordonNode(_ context.Context, _ string) error {
	m.uncordonCount++
	return m.uncordonErr
}

func (m *mockUpgradeDeps) WaitForLonghornVolumesHealthy(_ context.Context, _ time.Duration) error {
	return m.longhornErr
}

func TestRunUpgrade_RejectsUnknownNodeIP(t *testing.T) {
	a := &App{Cfg: types.TestConfig(), Logger: testLogger(t), proxmox: upgradeProxmox{}}
	deployed := &types.ClusterState{
		BootstrapCompleted: true,
		ControlPlanes:      []types.NodeState{{VMID: 201, IP: net.ParseIP("192.168.1.21")}},
	}

	for name, filter := range map[string][]net.IP{
		"all mistyped": {net.ParseIP("192.168.1.99")},
		"one mistyped": {net.ParseIP("192.168.1.21"), net.ParseIP("192.168.1.99")},
	} {
		t.Run(name, func(t *testing.T) {
			err := a.runUpgradeWithState(context.Background(), deployed, filter,
				testTargetImage, &mockUpgradeDeps{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "192.168.1.99")
		})
	}
}

func TestRunUpgrade_ActsOnlyOnTheProvenMachine(t *testing.T) {
	always := func(string) bool { return true }
	for name, tt := range map[string]struct {
		arrange                      func(*mockUpgradeDeps)
		upgrades, cordons, uncordons int
		want                         string
	}{
		"another machine from the start": {
			arrange: func(m *mockUpgradeDeps) { m.moved = always },
			want:    "No node was changed",
		},
		"the node name is another machine": {
			arrange: func(m *mockUpgradeDeps) { m.renamed = always },
			want:    "nothing was changed on the node",
		},
		"the address changes hands while cordoning": {
			arrange: func(m *mockUpgradeDeps) { m.moved = func(string) bool { return m.cordonCount > 0 } },
			cordons: 1,
			want:    "still cordoned",
		},
		"the address changes hands in the reboot": {
			arrange:  func(m *mockUpgradeDeps) { m.moved = func(string) bool { return m.upgradeCount > 0 } },
			upgrades: 1,
			cordons:  1,
			want:     "talops upgrade --image",
		},
	} {
		t.Run(name, func(t *testing.T) {
			deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.41": "v1.12.3"}}
			tt.arrange(deps)

			err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)

			require.ErrorContains(t, err, "cannot prove which machine this is")
			assert.ErrorContains(t, err, tt.want)
			assert.Equal(t, tt.upgrades, deps.upgradeCount, "upgrades")
			assert.Equal(t, tt.cordons, deps.cordonCount, "cordons")
			assert.Equal(t, tt.uncordons, deps.uncordonCount, "uncordons")
		})
	}
}

func TestRunUpgrade_VetsEveryNodeBeforeTheFirst(t *testing.T) {
	deps := &mockUpgradeDeps{
		nodeVersions: map[string]string{"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3"},
		moved:        func(address string) bool { return address == "192.168.1.22" },
	}

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil, testTargetImage, deps)

	require.ErrorContains(t, err, "VMID 202")
	assert.Zero(t, deps.upgradeCount)
}

func TestRunUpgrade_AfterTheRebootSaysWhatNotToDoToAnUnprovenAddress(t *testing.T) {
	deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.41": "v1.12.3"}}
	deps.moved = func(string) bool { return deps.upgradeCount > 0 }

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), singleWorkerState(), nil, testTargetImage, deps)

	require.ErrorContains(t, err, "do not roll back or reset by that address")
	assert.ErrorContains(t, err, "is still cordoned")
	assert.NotContains(t, err.Error(), "use `talosctl rollback`")
}

func TestRunUpgrade_ProvesAControlPlaneBeforeItsHealthChecks(t *testing.T) {
	deps := &mockUpgradeDeps{nodeVersions: map[string]string{"192.168.1.21": "v1.12.3", "192.168.1.22": "v1.12.3"}}
	deps.moved = func(string) bool { return deps.upgradeCount > 0 }

	err := autoApproveApp(t).runUpgradeWithState(context.Background(), twoCPState(), nil, testTargetImage, deps)

	require.ErrorContains(t, err, "cannot prove which machine this is")
	assert.Empty(t, deps.etcdIPs, "the health checks ran against an unproven machine")
}
