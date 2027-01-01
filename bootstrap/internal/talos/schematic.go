package talos

import (
	"context"
	"fmt"
	"net"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// Extensions that identify the installer a node booted.
const (
	// SchematicExtension is the virtual extension Image Factory adds to its
	// images; its version is the schematic ID.
	SchematicExtension = constants.ImageFactorySchematicExtensionName
	// InstallerMarkerExtension is carried by our own installer; its version is
	// the installer's full image tag.
	InstallerMarkerExtension = "jdwlabs-installer"
)

// NodeExtensions returns the extensions of the system the node booted, as
// versions keyed by name.
func (c *Client) NodeExtensions(ctx context.Context, ip net.IP) (map[string]string, error) {
	tc, err := c.getClient(ctx, ip, false)
	if err != nil {
		return nil, fmt.Errorf("create talos client: %w", err)
	}
	defer func() { _ = tc.Close() }()

	extensions, err := extensionsFromState(ctx, tc.State())
	if err != nil {
		return nil, fmt.Errorf("list extensions on %s: %w", ip, err)
	}
	return extensions, nil
}

func extensionsFromState(ctx context.Context, st state.CoreStateReader) (map[string]string, error) {
	list, err := safe.StateListAll[*talosruntime.ExtensionStatus](ctx, st)
	if err != nil {
		return nil, err
	}
	extensions := map[string]string{}
	for ext := range list.All() {
		meta := ext.TypedSpec().Metadata
		extensions[meta.Name] = meta.Version
	}
	return extensions, nil
}
