package app

import (
	"net"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeploy_ChecksQuorumBeforeDestroyingAnUnrecordedControlPlane(t *testing.T) {
	for name, deploy := range deploys {
		for _, tt := range []struct {
			name    string
			dead    string
			refused bool
		}{
			{name: "another is dead", dead: "127.0.0.11", refused: true},
			{name: "the recorded ones answer"},
		} {
			t.Run(name+", "+tt.name, func(t *testing.T) {
				c := newLiveCluster(t)
				recorded := c.deployed(t)
				recorded.ControlPlanes = []types.NodeState{
					{VMID: 200, IP: net.ParseIP("127.0.0.10")},
					{VMID: 201, IP: net.ParseIP("127.0.0.11")},
				}
				recorded.Workers = recorded.Workers[:1]
				c.record(t, recorded)
				c.controlPlanesWanted(t, 2)
				c.talos.dead = tt.dead
				c.app.Cfg.DestroyUnrecordedVMs = true
				c.planUp(t, cp2Address)

				err := deploy(c)

				applied := firstCall(c.calls(t), "terraform apply")
				if tt.refused {
					require.ErrorContains(t, err, "would violate etcd quorum")
					assert.Equal(t, -1, applied)
				} else {
					assert.NotEqual(t, -1, applied, "%v", err)
				}
			})
		}
	}
}
