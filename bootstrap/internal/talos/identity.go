package talos

import (
	"context"
	"fmt"
	"net"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
)

// SystemUUID returns the SMBIOS UUID of the machine at ip. The call is
// authenticated, so only a node holding this cluster's certificates answers.
func (c *Client) SystemUUID(ctx context.Context, ip net.IP) (string, error) {
	tc, err := c.getClient(ctx, ip, false)
	if err != nil {
		return "", fmt.Errorf("create talos client: %w", err)
	}
	defer func() { _ = tc.Close() }()

	info, err := safe.StateGetByID[*hardware.SystemInformation](ctx, tc.State(), hardware.SystemInformationID)
	if err != nil {
		return "", fmt.Errorf("read the system information of %s: %w", ip, err)
	}
	return info.TypedSpec().UUID, nil
}
