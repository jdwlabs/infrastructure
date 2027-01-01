package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoval_DrainLimit(t *testing.T) {
	for limit, want := range map[time.Duration]string{0: "--timeout=5m0s", 12 * time.Minute: "--timeout=12m0s"} {
		t.Run(want, func(t *testing.T) {
			c := newLiveCluster(t)
			c.app.Cfg.DrainTimeout = limit

			require.NoError(t, c.app.RunDown(context.Background(), false, false))

			calls := c.calls(t)
			drain := firstCall(calls, "kubectl --context test drain ")
			require.NotEqual(t, -1, drain)
			assert.Contains(t, calls[drain], want)
		})
	}
}
