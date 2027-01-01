package talos

import (
	"context"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtensionsFromState(t *testing.T) {
	type extension struct{ name, version string }
	tests := []struct {
		name       string
		extensions []extension
		want       map[string]string
	}{
		{"factory image", []extension{{"iscsi-tools", "v0.2.0"}, {"schematic", "abc123"}},
			map[string]string{"iscsi-tools": "v0.2.0", SchematicExtension: "abc123"}},
		{"forked image", []extension{{"jdwlabs-installer", "v1.15.0-iscsi.2"}},
			map[string]string{InstallerMarkerExtension: "v1.15.0-iscsi.2"}},
		{"no extensions", nil, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			st := state.WrapCore(namespaced.NewState(func(string) state.CoreState { return inmem.NewState() }))
			for i, ext := range tt.extensions {
				// Talos keys these by position, so the name is only in the metadata.
				res := talosruntime.NewExtensionStatus(talosruntime.NamespaceName, string(rune('0'+i)))
				res.TypedSpec().Metadata.Name = ext.name
				res.TypedSpec().Metadata.Version = ext.version
				require.NoError(t, st.Create(ctx, res))
			}

			got, err := extensionsFromState(ctx, st)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
