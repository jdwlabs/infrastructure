package app

import (
	"context"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Three control planes are listed and one of those that stay is dead, so taking
// a healthy one out would leave one answering member of two.
func TestRemoval_ListedButDeadMemberDoesNotCount(t *testing.T) {
	for name, break_ := range map[string]func(*fakeTalos){
		"refuses": func(f *fakeTalos) { f.silent = []string{"127.0.0.11"} },
		"hangs":   func(f *fakeTalos) { f.hung = "127.0.0.11" },
	} {
		t.Run(name, func(t *testing.T) {
			saved := etcdProbeTimeout
			etcdProbeTimeout = 100 * time.Millisecond
			t.Cleanup(func() { etcdProbeTimeout = saved })
			c := newLiveCluster(t)
			c.planUp(t, cp2Address)
			c.controlPlanes(t, 2)
			break_(c.talos)
			before := c.state(t)

			err := c.app.RunUp(context.Background(), false)

			require.ErrorContains(t, err, "would violate etcd quorum")
			assert.ErrorContains(t, err, "Not answering: VMID 201")
			c.requireNothingRemoved(t)
			assert.Equal(t, before, c.state(t))
		})
	}
}

func TestRemoval_DeadDepartingMemberCanBeRemoved(t *testing.T) {
	c := newLiveCluster(t)
	c.controlPlanes(t, 2)
	c.talos.silent = []string{"127.0.0.12"}

	removal, err := checkControlPlaneRemoval(context.Background(), c.talos,
		c.deployed(t).ControlPlanes, []types.VMID{202})

	require.NoError(t, err)
	assert.Equal(t, "127.0.0.10", removal.endpoint.String())
}
