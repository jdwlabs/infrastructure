package talos

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
)

// ErrIdentity marks a machine that could not be proved to be the VM it stands
// for. Nothing retries or overrides it.
var ErrIdentity = errors.New("cannot prove which machine this is")

// Proof refuses to let a config go to a machine that is not the one meant.
// insecure says the config is about to be sent to a machine in maintenance mode.
type Proof func(ctx context.Context, insecure bool) error

// SystemUUID returns the SMBIOS UUID of the machine at ip. The call is
// authenticated, so only a node holding this cluster's certificates answers.
func (c *Client) SystemUUID(ctx context.Context, ip net.IP) (string, error) {
	return c.systemUUID(ctx, ip, false)
}

// MaintenanceSystemUUID is SystemUUID for a machine in maintenance mode, which
// serves the resource to anyone. Nothing authenticates the answer: it tells one
// machine of ours from another, not from one that lies.
func (c *Client) MaintenanceSystemUUID(ctx context.Context, ip net.IP) (string, error) {
	return c.systemUUID(ctx, ip, true)
}

func (c *Client) systemUUID(ctx context.Context, ip net.IP, insecure bool) (string, error) {
	tc, err := c.getClient(ctx, ip, insecure)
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
