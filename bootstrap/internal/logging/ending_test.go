package logging

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClose_SaysHowTheRunEndedAtEveryLogLevel(t *testing.T) {
	for want, exitErr := range map[string]error{
		"Run ended: success": nil,
		"Run ended: failed: cancelled before the destroy: context canceled": fmt.Errorf("cancelled before the destroy: %w", context.Canceled),
	} {
		for _, level := range []string{"debug", "error"} {
			t.Run(level+" "+want, func(t *testing.T) {
				session, err := NewRunSession(&types.Config{LogDir: t.TempDir(), LogLevel: level})
				require.NoError(t, err)

				session.Close(exitErr)

				logged, err := os.ReadFile(filepath.Join(session.RunDir, "console.log"))
				require.NoError(t, err)
				assert.Contains(t, string(logged), want)
			})
		}
	}
}
