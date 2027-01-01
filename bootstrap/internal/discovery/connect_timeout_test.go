package discovery

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestConnectingGivesUpOnAHostThatNeverSpeaks(t *testing.T) {
	// It accepts the connection and then says nothing.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	saved := connectTimeout
	connectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { connectTimeout = saved })
	savedDial := dialSSH
	t.Cleanup(func() { dialSSH = savedDial })
	dialSSH = func(ctx context.Context, _ string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
		return dialContext(ctx, listener.Addr().String(), cfg)
	}
	scanner := NewScanner("test", nil, true)

	done := make(chan error, 1)
	go func() {
		_, err := scanner.getConn(net.ParseIP("192.0.2.1"))
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the handshake had no time limit")
	}
}

func TestAHangingHostDoesNotBlockTheOthers(t *testing.T) {
	dialing, release := make(chan struct{}), make(chan struct{})
	savedDial := dialSSH
	t.Cleanup(func() { dialSSH = savedDial })
	dialSSH = func(_ context.Context, addr string, _ *ssh.ClientConfig) (*ssh.Client, error) {
		if addr == "192.0.2.1:22" {
			close(dialing)
			<-release
		}
		return nil, errors.New("connection refused")
	}
	scanner := NewScanner("test", nil, true)
	hung := make(chan struct{})
	go func() {
		defer close(hung)
		_, _ = scanner.getConn(net.ParseIP("192.0.2.1"))
	}()
	t.Cleanup(func() { close(release); <-hung })
	<-dialing

	done := make(chan error, 1)
	go func() {
		_, err := scanner.getConn(net.ParseIP("192.0.2.2"))
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorContains(t, err, "connection refused")
	case <-time.After(5 * time.Second):
		t.Fatal("one hanging host blocked another")
	}
}
