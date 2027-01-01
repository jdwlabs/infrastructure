package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDestroyCancelledBeforeTheApplySaysNothingWasDestroyed(t *testing.T) {
	c := newLiveCluster(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	destroyed, err := c.app.destroyInfra(ctx, c.app.Cfg.TerraformDir, destroyOptions{
		graceful:      true,
		targets:       talosNodeTargets,
		beforeDestroy: func(context.Context) error { cancel(); return nil },
	})

	assert.False(t, destroyed)
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "terraform destroyed nothing")
	assert.Equal(t, -1, firstCall(c.calls(t), "terraform apply"))
}
