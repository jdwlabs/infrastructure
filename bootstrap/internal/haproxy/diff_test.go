package haproxy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiffIsEmptyForIdenticalConfigs(t *testing.T) {
	cfg := "global\n    maxconn 32000\n"
	assert.Empty(t, Diff(cfg, cfg))
}

// The config is written from Go and read back through a shell. A line-ending or
// trailing-newline difference introduced by that round-trip is not drift, and
// reporting it as drift would make every plan propose a pointless push.
func TestDiffIgnoresLineEndingAndTrailingNewlineNoise(t *testing.T) {
	deployed := "global\r\n    maxconn 32000\r\n\r\n"
	rendered := "global\n    maxconn 32000\n"
	assert.Empty(t, Diff(deployed, rendered))
}

func TestDiffMarksChangedBackendLines(t *testing.T) {
	deployed := strings.Join([]string{
		"backend k8s-controlplane",
		"    balance leastconn",
		"    server talos-cp-201 192.168.1.21:6443 check",
		"    server talos-cp-202 192.168.1.22:6443 check",
	}, "\n")
	rendered := strings.Join([]string{
		"backend k8s-controlplane",
		"    balance leastconn",
		"    server talos-cp-201 192.168.1.21:6443 check",
		"    server talos-cp-202 192.168.1.99:6443 check",
	}, "\n")

	diff := Diff(deployed, rendered)
	require.NotEmpty(t, diff)
	assert.Contains(t, diff, "-    server talos-cp-202 192.168.1.22:6443 check")
	assert.Contains(t, diff, "+    server talos-cp-202 192.168.1.99:6443 check")
	assert.Contains(t, diff, "@@ ")
	assert.Contains(t, diff, "--- deployed "+ConfigPath)
}

func TestDiffReportsAdditionsAndRemovals(t *testing.T) {
	deployed := "a\nb\nc\n"
	rendered := "a\nc\nd\n"

	diff := Diff(deployed, rendered)
	assert.Contains(t, diff, "-b")
	assert.Contains(t, diff, "+d")
	assert.NotContains(t, diff, "-a", "unchanged lines are context, not edits")
}

func TestDiffAgainstAnEmptyDeployedConfig(t *testing.T) {
	diff := Diff("", "global\n    daemon\n")
	assert.Contains(t, diff, "+global")
	assert.Contains(t, diff, "+    daemon")
}

// A far-apart pair of edits belongs in two hunks; one hunk would drag every
// unchanged line between them into the output.
func TestDiffSplitsDistantEditsIntoSeparateHunks(t *testing.T) {
	var deployed, rendered []string
	for i := range 40 {
		deployed = append(deployed, string(rune('a'+i%26))+"-line")
		rendered = append(rendered, string(rune('a'+i%26))+"-line")
	}
	deployed[1] = "changed-near-top"
	rendered[38] = "changed-near-bottom"

	diff := Diff(strings.Join(deployed, "\n"), strings.Join(rendered, "\n"))
	assert.Equal(t, 2, strings.Count(diff, "@@ -"))
}

func TestTruncateCutsOnALineBoundary(t *testing.T) {
	diff := "line one\nline two\nline three\n"
	out, truncated := Truncate(diff, 12)

	assert.True(t, truncated)
	assert.Equal(t, "line one\n", out, "half a diff line reads as a different change")
}

func TestTruncateLeavesShortDiffsAlone(t *testing.T) {
	diff := "line one\n"
	out, truncated := Truncate(diff, 100)

	assert.False(t, truncated)
	assert.Equal(t, diff, out)
}

func TestHashIsStableAcrossLineEndingRoundTrips(t *testing.T) {
	assert.Equal(t, Hash("global\n    daemon\n"), Hash("global\r\n    daemon\r\n\r\n"))
	assert.NotEqual(t, Hash("global\n"), Hash("defaults\n"))
}

func TestSplitLines(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty input", in: "", want: nil},
		{name: "single line without trailing newline", in: "global", want: []string{"global"}},
		{name: "no trailing newline", in: "a\nb", want: []string{"a", "b"}},
		{name: "trailing newline", in: "a\nb\n", want: []string{"a", "b"}},
		{name: "crlf line endings", in: "a\r\nb\r\n", want: []string{"a", "b"}},
		{name: "blank line in the middle", in: "a\n\nb\n", want: []string{"a", "", "b"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, splitLines(tc.in))
		})
	}
}

func TestDiffOps(t *testing.T) {
	tests := []struct {
		name string
		from []string
		to   []string
		want []diffOp
	}{
		{
			name: "empty inputs",
			from: nil,
			to:   nil,
			want: nil,
		},
		{
			name: "identical inputs",
			from: []string{"a", "b"},
			to:   []string{"a", "b"},
			want: []diffOp{{opEqual, "a"}, {opEqual, "b"}},
		},
		{
			name: "only additions",
			from: nil,
			to:   []string{"a", "b"},
			want: []diffOp{{opInsert, "a"}, {opInsert, "b"}},
		},
		{
			name: "only removals",
			from: []string{"a", "b"},
			to:   nil,
			want: []diffOp{{opDelete, "a"}, {opDelete, "b"}},
		},
		{
			name: "change in the middle",
			from: []string{"a", "b", "c"},
			to:   []string{"a", "x", "c"},
			want: []diffOp{{opEqual, "a"}, {opDelete, "b"}, {opInsert, "x"}, {opEqual, "c"}},
		},
		{
			name: "change on the first line",
			from: []string{"a", "b", "c"},
			to:   []string{"x", "b", "c"},
			want: []diffOp{{opDelete, "a"}, {opInsert, "x"}, {opEqual, "b"}, {opEqual, "c"}},
		},
		{
			name: "change on the last line",
			from: []string{"a", "b", "c"},
			to:   []string{"a", "b", "y"},
			want: []diffOp{{opEqual, "a"}, {opEqual, "b"}, {opDelete, "c"}, {opInsert, "y"}},
		},
		{
			name: "insertion in the middle",
			from: []string{"a", "c"},
			to:   []string{"a", "b", "c"},
			want: []diffOp{{opEqual, "a"}, {opInsert, "b"}, {opEqual, "c"}},
		},
		{
			name: "removal in the middle",
			from: []string{"a", "b", "c"},
			to:   []string{"a", "c"},
			want: []diffOp{{opEqual, "a"}, {opDelete, "b"}, {opEqual, "c"}},
		},
		{
			name: "every line replaced",
			from: []string{"a", "b"},
			to:   []string{"x", "y"},
			want: []diffOp{{opDelete, "a"}, {opDelete, "b"}, {opInsert, "x"}, {opInsert, "y"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, diffOps(tc.from, tc.to))
		})
	}
}

func TestBuildHunk(t *testing.T) {
	tests := []struct {
		name  string
		ops   []diffOp
		start int
		end   int
		want  diffHunk
	}{
		{
			name:  "whole script",
			ops:   []diffOp{{opEqual, "a"}, {opDelete, "b"}, {opInsert, "x"}, {opEqual, "c"}},
			start: 0,
			end:   4,
			want: diffHunk{
				fromStart: 1, fromCount: 3,
				toStart: 1, toCount: 3,
				ops: []diffOp{{opEqual, "a"}, {opDelete, "b"}, {opInsert, "x"}, {opEqual, "c"}},
			},
		},
		{
			name:  "slice starting inside the script",
			ops:   []diffOp{{opEqual, "a"}, {opDelete, "b"}, {opInsert, "x"}, {opEqual, "c"}},
			start: 1,
			end:   4,
			want: diffHunk{
				fromStart: 2, fromCount: 2,
				toStart: 2, toCount: 2,
				ops: []diffOp{{opDelete, "b"}, {opInsert, "x"}, {opEqual, "c"}},
			},
		},
		{
			name:  "prefix deletion advances only the from line",
			ops:   []diffOp{{opDelete, "old"}, {opInsert, "new"}},
			start: 1,
			end:   2,
			want: diffHunk{
				fromStart: 2, fromCount: 0,
				toStart: 1, toCount: 1,
				ops: []diffOp{{opInsert, "new"}},
			},
		},
		{
			name:  "prefix insertion advances only the to line",
			ops:   []diffOp{{opInsert, "new"}, {opDelete, "old"}},
			start: 1,
			end:   2,
			want: diffHunk{
				fromStart: 1, fromCount: 1,
				toStart: 2, toCount: 0,
				ops: []diffOp{{opDelete, "old"}},
			},
		},
		{
			name:  "only removals",
			ops:   []diffOp{{opDelete, "a"}, {opDelete, "b"}},
			start: 0,
			end:   2,
			want: diffHunk{
				fromStart: 1, fromCount: 2,
				toStart: 1, toCount: 0,
				ops: []diffOp{{opDelete, "a"}, {opDelete, "b"}},
			},
		},
		{
			name:  "only additions",
			ops:   []diffOp{{opInsert, "a"}, {opInsert, "b"}},
			start: 0,
			end:   2,
			want: diffHunk{
				fromStart: 1, fromCount: 0,
				toStart: 1, toCount: 2,
				ops: []diffOp{{opInsert, "a"}, {opInsert, "b"}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, buildHunk(tc.ops, tc.start, tc.end))
		})
	}
}
