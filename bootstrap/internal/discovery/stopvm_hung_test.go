package discovery

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestStopVMGivesUpOnAHungCommand(t *testing.T) {
	for name, cancelled := range map[string]bool{"cancelled": true, "time limit": false} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hang := make(chan struct{})
			t.Cleanup(func() { close(hang) })
			client, _ := fakeProxmox(t, func() {
				if cancelled {
					cancel()
				}
				<-hang
			})
			scanner := &Scanner{connPool: map[string]*ssh.Client{"192.0.2.1:22": client}}
			saved := stopTimeout
			if !cancelled {
				stopTimeout = 200 * time.Millisecond
			}
			t.Cleanup(func() { stopTimeout = saved })

			done := make(chan error, 1)
			go func() { done <- scanner.StopVM(ctx, 200, net.ParseIP("192.0.2.1")) }()

			select {
			case err := <-done:
				want := context.DeadlineExceeded
				if cancelled {
					want = context.Canceled
				}
				require.ErrorIs(t, err, want)
				assert.Contains(t, err.Error(), "may still be running")
			case <-time.After(5 * time.Second):
				t.Fatal("StopVM did not return")
			}
		})
	}
}
