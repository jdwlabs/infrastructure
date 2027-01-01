package discovery

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// fakeProxmox is a local SSH server that records the commands it is sent and
// calls onExec for each.
func fakeProxmox(t *testing.T, onExec func()) (*ssh.Client, func() []string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var mu sync.Mutex
	var commands []string
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, channels, requests, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(requests)
		for newChannel := range channels {
			channel, sessionRequests, err := newChannel.Accept()
			if err != nil {
				return
			}
			for req := range sessionRequests {
				var exec struct{ Command string }
				if req.Type != "exec" || ssh.Unmarshal(req.Payload, &exec) != nil {
					_ = req.Reply(false, nil)
					continue
				}
				mu.Lock()
				commands = append(commands, exec.Command)
				mu.Unlock()
				onExec()
				_ = req.Reply(true, nil)
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{}))
				break
			}
			_ = channel.Close()
		}
	}()

	client, err := ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), commands...)
	}
}

func TestStopVMStopsNothingAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, commands := fakeProxmox(t, cancel)
	ip := net.ParseIP("192.0.2.1")
	scanner := &Scanner{connPool: map[string]*ssh.Client{"192.0.2.1:22": client}}

	_ = scanner.StopVM(ctx, 200, ip)
	require.ErrorIs(t, scanner.StopVM(ctx, 300, ip), context.Canceled)
	require.ErrorIs(t, scanner.StopVM(ctx, 301, ip), context.Canceled)

	assert.Equal(t, []string{"qm stop 200"}, commands())
}
