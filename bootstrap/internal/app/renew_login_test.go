package app

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenewLogin_AsksOnlyAProvenControlPlaneAndGoesOnToTheNext(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 3)
	recorded := c.deployed(t).ControlPlanes
	// Another machine holds the first address, and the second gives no login.
	c.talos.machines = map[string]string{"127.0.0.10": "uuid-devbox"}
	var asked []string
	fetch := func(_ context.Context, ip net.IP) error {
		asked = append(asked, ip.String())
		if ip.String() == "127.0.0.11" {
			return errors.New("kubernetes API not reachable")
		}
		return nil
	}

	require.NoError(t, c.app.renewLogin(context.Background(), c.talos, recorded, fetch))

	assert.Equal(t, []string{"127.0.0.11", "127.0.0.12"}, asked)
}

func TestRenewLogin_FailsWithoutAProvenControlPlane(t *testing.T) {
	c := newLiveCluster(t)
	c.app.proxmox = &fakeProxmox{err: errors.New("no route")}
	fetch := func(context.Context, net.IP) error { t.Fatal("asked an unproven machine"); return nil }

	err := c.app.renewLogin(context.Background(), c.talos,
		[]types.NodeState{{VMID: 200, IP: net.ParseIP("127.0.0.10")}}, fetch)

	require.ErrorContains(t, err, "cannot prove which machine this is")
}
