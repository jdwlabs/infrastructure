package discovery

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// answeringProxmox is a local SSH server that answers each command with the
// output of the first of answers it starts with, and fails any other.
func answeringProxmox(t *testing.T, answers map[string]string) *ssh.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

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
				_ = req.Reply(true, nil)
				status := uint32(1)
				for prefix, answer := range answers {
					if strings.HasPrefix(exec.Command, prefix) {
						_, _ = channel.Write([]byte(answer))
						status = 0
					}
				}
				_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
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
	return client
}

func TestVMUUIDOfAVMOnADownHost(t *testing.T) {
	members := func(online, quorate string) string {
		return `{"nodename":"pve1","cluster":{"quorate":` + quorate + `},"nodelist":{"pve1":{"online":1},"pve2":{"online":` + online + `}}}`
	}
	conf := "cores: 4\nsmbios1: uuid=right,base64=1\n\n[before]\nsmbios1: uuid=old\n"
	for name, tt := range map[string]struct {
		members, conf string
		uuid, down    string
		want          string
	}{
		"down":                     {members: members("0", "1"), conf: conf, uuid: "right", down: "pve2"},
		"down without quorum":      {members: members("0", "0"), conf: conf, want: "no quorum"},
		"up, so the failure is it": {members: members("1", "1"), conf: conf, want: "pvesh get /nodes/pve2"},
		"no uuid outside a snapshot": {members: members("0", "1"), conf: "cores: 4\n[before]\nsmbios1: uuid=old\n",
			want: "Proxmox host pve2 is down"},
	} {
		t.Run(name, func(t *testing.T) {
			client := answeringProxmox(t, map[string]string{
				"pvesh get /cluster/resources":                 `[{"vmid":300,"node":"pve2"}]`,
				"cat /etc/pve/.members":                        tt.members,
				"cat /etc/pve/nodes/pve2/qemu-server/300.conf": tt.conf,
			})
			scanner := &Scanner{
				nodeIPs:  map[string]net.IP{"pve1": net.ParseIP("192.0.2.1")},
				connPool: map[string]*ssh.Client{"192.0.2.1:22": client},
			}

			uuid, exists, down, err := scanner.VMUUID(context.Background(), 300)

			assert.True(t, exists)
			assert.Equal(t, tt.uuid, uuid)
			assert.Equal(t, tt.down, down)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}
