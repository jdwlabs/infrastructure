package talos

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

type standInNode struct {
	machine.UnimplementedMachineServiceServer
	applied []*machine.ApplyConfigurationRequest
}

func (s *standInNode) ApplyConfiguration(_ context.Context, in *machine.ApplyConfigurationRequest) (*machine.ApplyConfigurationResponse, error) {
	s.applied = append(s.applied, in)
	return &machine.ApplyConfigurationResponse{Messages: []*machine.ApplyConfiguration{{
		Mode:        machine.ApplyConfigurationRequest_NO_REBOOT,
		ModeDetails: "Dry run summary:\nConfig diff:\n\n--- a\n+++ b\n@@ -1 +1 @@\n-token: s3cretold\n+token: s3cretnew",
	}}}, nil
}

func (s *standInNode) Bootstrap(context.Context, *machine.BootstrapRequest) (*machine.BootstrapResponse, error) {
	return nil, status.Error(codes.AlreadyExists, "etcd data directory is not empty")
}

// serveNode answers the Talos API on a loopback address, which the client can
// only reach on the port Talos uses.
func serveNode(t *testing.T) (*standInNode, *Client, net.IP) {
	t.Helper()
	ip := net.ParseIP("127.0.0.77")
	listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "50000"))
	if err != nil {
		t.Skipf("cannot listen as a node: %v", err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, IPAddresses: []net.IP{ip},
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	node := &standInNode{}
	server := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&pair)))
	machine.RegisterMachineServiceServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	dir := t.TempDir()
	b64 := base64.StdEncoding.EncodeToString
	require.NoError(t, os.WriteFile(filepath.Join(dir, "talosconfig"), fmt.Appendf(nil,
		"context: test\ncontexts:\n  test:\n    endpoints: []\n    ca: %s\n    crt: %s\n    key: %s\n",
		b64(certPEM), b64(certPEM), b64(keyPEM)), 0600))
	cfg := types.TestConfig()
	cfg.SecretsDir = dir
	client := NewClient(cfg)
	require.NoError(t, client.Initialize(context.Background()))
	return node, client, ip
}

func TestApplyRunningConfig_AllowsNoRebootThatWasNotAnnounced(t *testing.T) {
	node, client, ip := serveNode(t)
	path := filepath.Join(t.TempDir(), "node.yaml")
	require.NoError(t, os.WriteFile(path, []byte("config"), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	require.NoError(t, client.ApplyRunningConfig(ctx, ip, path, false))
	require.NoError(t, client.ApplyRunningConfig(ctx, ip, path, true))
	_, diff, err := client.DryRunConfig(ctx, ip, path)
	require.NoError(t, err)

	require.Len(t, node.applied, 3)
	assert.Equal(t, machine.ApplyConfigurationRequest_NO_REBOOT, node.applied[0].Mode)
	assert.Equal(t, machine.ApplyConfigurationRequest_AUTO, node.applied[1].Mode)
	assert.True(t, node.applied[2].DryRun)
	assert.Contains(t, diff, "+token: <hidden>")
	assert.NotContains(t, diff, "s3cret")
}

func TestBootstrapEtcd_SaysThatEtcdWasAlreadyStarted(t *testing.T) {
	_, client, ip := serveNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	require.ErrorIs(t, client.BootstrapEtcd(ctx, ip), ErrEtcdStarted)
}
