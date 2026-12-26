package haproxy

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

func TestConfig_Generate(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		wantErr bool
		errMsg  string
		checks  func(t *testing.T, config string)
	}{
		{
			name: "valid config with single control plane",
			config: Config{
				HAProxyIP:     net.ParseIP("192.168.1.237"),
				StatsUser:     "admin",
				StatsPassword: "secret123",
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
			},
			wantErr: false,
			checks: func(t *testing.T, config string) {
				// Check global section
				if !strings.Contains(config, "global") {
					t.Error("config missing global section")
				}
				// Check stats binding
				if !strings.Contains(config, "bind 192.168.1.237:9000") {
					t.Error("config missing stats bind directive")
				}
				// Check k8s frontend
				if !strings.Contains(config, "bind 192.168.1.237:6443") {
					t.Error("config missing k8s apiserver bind")
				}
				// Check talos frontend
				if !strings.Contains(config, "bind 192.168.1.237:50000") {
					t.Error("config missing talos apiserver bind")
				}
				// Check backend server with VMID
				if !strings.Contains(config, "server talos-cp-201 192.168.1.201:6443 check") {
					t.Error("config missing k8s backend server with correct VMID naming")
				}
				if !strings.Contains(config, "server talos-cp-201 192.168.1.201:50000 check") {
					t.Error("config missing talos backend server with correct VMID naming")
				}
				// Check stats auth
				if !strings.Contains(config, "stats auth admin:secret123") {
					t.Error("config missing stats auth")
				}
				// No ingress sections without IngressNodes
				if strings.Contains(config, "frontend http-ingress") {
					t.Error("config should not have HTTP ingress without IngressNodes")
				}
			},
		},
		{
			name: "valid config with ingress nodes",
			config: Config{
				HAProxyIP:     net.ParseIP("192.168.1.237"),
				StatsUser:     "admin",
				StatsPassword: "secret123",
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressNodes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
					{VMID: 301, IP: net.ParseIP("192.168.1.211")},
				},
				IngressHTTPPort: 30180,
				IngressTLSPort:  30543,
			},
			wantErr: false,
			checks: func(t *testing.T, config string) {
				// Check HTTP ingress frontend
				if !strings.Contains(config, "frontend http-ingress") {
					t.Error("config missing HTTP ingress frontend")
				}
				if !strings.Contains(config, "bind 192.168.1.237:80") {
					t.Error("config missing HTTP bind directive")
				}
				// Check HTTPS ingress frontend
				if !strings.Contains(config, "frontend https-ingress") {
					t.Error("config missing HTTPS ingress frontend")
				}
				if !strings.Contains(config, "bind 192.168.1.237:443") {
					t.Error("config missing HTTPS bind directive")
				}
				// Check ingress backends on the NGF NodePorts
				if !strings.Contains(config, "server ingress-201 192.168.1.201:30180 check") {
					t.Error("config missing HTTP ingress backend for CP node")
				}
				if !strings.Contains(config, "server ingress-301 192.168.1.211:30180 check") {
					t.Error("config missing HTTP ingress backend for worker node")
				}
				if !strings.Contains(config, "server ingress-201 192.168.1.201:30543 check") {
					t.Error("config missing HTTPS ingress backend for CP node")
				}
				if !strings.Contains(config, "server ingress-301 192.168.1.211:30543 check") {
					t.Error("config missing HTTPS ingress backend for worker node")
				}
				if !strings.Contains(config, "tcp-check connect port 30180") {
					t.Error("HTTP ingress tcp-check missing port 30180 health check")
				}
				if !strings.Contains(config, "tcp-check connect port 30543") {
					t.Error("HTTPS ingress tcp-check missing port 30543 health check")
				}
				if strings.Contains(config, "tcp-check connect port 30543 ssl") {
					t.Error("HTTPS ingress tcp-check should not use ssl")
				}
			},
		},
		{
			name: "ingress nodes require HTTP port",
			config: Config{
				HAProxyIP: net.ParseIP("192.168.1.237"),
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressNodes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressTLSPort: 30543,
			},
			wantErr: true,
			errMsg:  "ingress HTTP port is required",
		},
		{
			name: "ingress nodes require TLS port",
			config: Config{
				HAProxyIP: net.ParseIP("192.168.1.237"),
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressNodes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressHTTPPort: 30180,
			},
			wantErr: true,
			errMsg:  "ingress TLS port is required",
		},
		{
			name: "custom ingress nodeports render verbatim",
			config: Config{
				HAProxyIP: net.ParseIP("192.168.1.237"),
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressNodes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
				IngressHTTPPort: 31080,
				IngressTLSPort:  31443,
			},
			wantErr: false,
			checks: func(t *testing.T, config string) {
				if !strings.Contains(config, "tcp-check connect port 31080") {
					t.Error("custom HTTP ingress port not rendered")
				}
				if !strings.Contains(config, "tcp-check connect port 31443") {
					t.Error("custom TLS ingress port not rendered")
				}
				if !strings.Contains(config, "192.168.1.201:31080 check") {
					t.Error("custom HTTP ingress backend not rendered")
				}
				if !strings.Contains(config, "192.168.1.201:31443 check") {
					t.Error("custom TLS ingress backend not rendered")
				}
			},
		},
		{
			name: "valid config with multiple control planes",
			config: Config{
				HAProxyIP:     net.ParseIP("10.0.0.1"),
				StatsUser:     "",
				StatsPassword: "",
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("10.0.0.201")},
					{VMID: 202, IP: net.ParseIP("10.0.0.202")},
					{VMID: 203, IP: net.ParseIP("10.0.0.203")},
				},
			},
			wantErr: false,
			checks: func(t *testing.T, config string) {
				// Check all three servers are present
				for _, vmid := range []types.VMID{201, 202, 203} {
					expected := fmt.Sprintf("server talos-cp-%d", vmid)
					if !strings.Contains(config, expected) {
						t.Errorf("config missing backend server for VMID %d", vmid)
					}
				}
				// Verify no stats auth when credentials not provided
				if strings.Contains(config, "stats auth") {
					t.Error("config should not have stats auth when credentials empty")
				}
			},
		},
		{
			name: "missing haproxy ip",
			config: Config{
				HAProxyIP: nil,
				ControlPlanes: []Backend{
					{VMID: 201, IP: net.ParseIP("192.168.1.201")},
				},
			},
			wantErr: true,
			errMsg:  "HAProxy IP is required",
		},
		{
			name: "no control planes",
			config: Config{
				HAProxyIP:     net.ParseIP("192.168.1.237"),
				ControlPlanes: []Backend{},
			},
			wantErr: true,
			errMsg:  "at least one control plane backend is required",
		},
		{
			name: "nil control planes slice",
			config: Config{
				HAProxyIP:     net.ParseIP("192.168.1.237"),
				ControlPlanes: nil,
			},
			wantErr: true,
			errMsg:  "at least one control plane backend is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.config.Generate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Generate() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errMsg != "" {
				if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("Generate() error message = %v, want containing %v", err.Error(), tt.errMsg)
				}
			}
			if tt.checks != nil && !tt.wantErr {
				tt.checks(t, got)
			}
		})
	}
}

func TestConfig_Generate_ContainsExpectedSections(t *testing.T) {
	config := Config{
		HAProxyIP:     net.ParseIP("192.168.1.237"),
		StatsUser:     "admin",
		StatsPassword: "admin123",
		ControlPlanes: []Backend{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
			{VMID: 202, IP: net.ParseIP("192.168.1.202")},
		},
		IngressNodes: []Backend{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
			{VMID: 202, IP: net.ParseIP("192.168.1.202")},
			{VMID: 301, IP: net.ParseIP("192.168.1.211")},
		},
		IngressHTTPPort: 30180,
		IngressTLSPort:  30543,
	}

	got, err := config.Generate()
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}

	// Verify all major sections are present
	requiredSections := []string{
		"global",
		"defaults",
		"listen stats",
		"frontend k8s-apiserver",
		"backend k8s-controlplane",
		"frontend talos-apiserver",
		"backend talos-controlplane",
		"frontend http-ingress",
		"backend ingress-http",
		"frontend https-ingress",
		"backend ingress-https",
	}

	for _, section := range requiredSections {
		if !strings.Contains(got, section) {
			t.Errorf("generated config missing section: %s", section)
		}
	}
}

func TestConfig_Generate_BackendServerFormat(t *testing.T) {
	config := Config{
		HAProxyIP: net.ParseIP("192.168.1.237"),
		ControlPlanes: []Backend{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
		},
	}

	got, err := config.Generate()
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}

	// Verify server line format: server talos-cp-{VMID} {IP}:6443 check
	lines := strings.Split(got, "\n")
	for _, line := range lines {
		if strings.Contains(line, "server talos-cp-") {
			// Should match pattern: server talos-cp-201 192.168.1.201:6443 check
			if !strings.HasPrefix(strings.TrimSpace(line), "server talos-cp-") {
				t.Errorf("backend server line has wrong format: %s", line)
			}
			if !strings.Contains(line, "check") {
				t.Errorf("backend server missing health check: %s", line)
			}
		}
	}
}

func TestConfigFromClusterState(t *testing.T) {
	cfg := &types.Config{
		HAProxyIP:            net.ParseIP("192.168.1.237"),
		HAProxyStatsUser:     "haproxy",
		HAProxyStatsPassword: "securepass",
		IngressHTTPNodePort:  30180,
		IngressTLSNodePort:   30543,
	}

	state := &types.ClusterState{
		ControlPlanes: []types.NodeState{
			{
				VMID: 201,
				IP:   net.ParseIP("192.168.1.201"),
			},
			{
				VMID: 202,
				IP:   net.ParseIP("192.168.1.202"),
			},
		},
		Workers: []types.NodeState{
			{
				VMID: 301,
				IP:   net.ParseIP("192.168.1.211"),
			},
		},
	}

	got := ConfigFromClusterState(cfg, state)

	// Verify HAProxy config fields
	if !got.HAProxyIP.Equal(cfg.HAProxyIP) {
		t.Errorf("HAProxyIP = %v, want %v", got.HAProxyIP, cfg.HAProxyIP)
	}
	if got.StatsUser != cfg.HAProxyStatsUser {
		t.Errorf("StatsUser = %v, want %v", got.StatsUser, cfg.HAProxyStatsUser)
	}
	if got.StatsPassword != cfg.HAProxyStatsPassword {
		t.Errorf("StatsPassword = %v, want %v", got.StatsPassword, cfg.HAProxyStatsPassword)
	}
	if got.IngressHTTPPort != cfg.IngressHTTPNodePort {
		t.Errorf("IngressHTTPPort = %v, want %v", got.IngressHTTPPort, cfg.IngressHTTPNodePort)
	}
	if got.IngressTLSPort != cfg.IngressTLSNodePort {
		t.Errorf("IngressTLSPort = %v, want %v", got.IngressTLSPort, cfg.IngressTLSNodePort)
	}

	// Verify only control planes are in ControlPlanes
	if len(got.ControlPlanes) != 2 {
		t.Errorf("ControlPlanes length = %v, want 2", len(got.ControlPlanes))
	}

	// Verify control plane details
	expectedBackends := map[types.VMID]string{
		201: "192.168.1.201",
		202: "192.168.1.202",
	}

	for _, backend := range got.ControlPlanes {
		expectedIP, ok := expectedBackends[backend.VMID]
		if !ok {
			t.Errorf("unexpected backend VMID: %d", backend.VMID)
			continue
		}
		if backend.IP.String() != expectedIP {
			t.Errorf("VMID %d: IP = %v, want %v", backend.VMID, backend.IP, expectedIP)
		}
		delete(expectedBackends, backend.VMID)
	}

	if len(expectedBackends) > 0 {
		t.Errorf("missing backends for VMIDs: %v", expectedBackends)
	}

	// Verify IngressNodes contains only workers (CPs don't run nginx-gateway DaemonSet)
	if len(got.IngressNodes) != 1 {
		t.Errorf("IngressNodes length = %v, want 1 (workers only)", len(got.IngressNodes))
	}

	expectedIngress := map[types.VMID]string{
		301: "192.168.1.211",
	}

	for _, backend := range got.IngressNodes {
		expectedIP, ok := expectedIngress[backend.VMID]
		if !ok {
			t.Errorf("unexpected ingress node VMID: %d (CPs must not appear in IngressNodes)", backend.VMID)
			continue
		}
		if backend.IP.String() != expectedIP {
			t.Errorf("IngressNode VMID %d: IP = %v, want %v", backend.VMID, backend.IP, expectedIP)
		}
		delete(expectedIngress, backend.VMID)
	}

	if len(expectedIngress) > 0 {
		t.Errorf("missing ingress nodes for VMIDs: %v", expectedIngress)
	}
}

func TestConfigFromClusterState_AdminAllowedCIDRs(t *testing.T) {
	cfg := &types.Config{
		HAProxyIP:         net.ParseIP("192.168.1.237"),
		AdminAllowedCIDRs: []string{"192.168.1.0/24"},
	}
	state := &types.ClusterState{
		ControlPlanes: []types.NodeState{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
		},
	}

	got := ConfigFromClusterState(cfg, state)

	if len(got.AllowedAdminCIDRs) != 1 || got.AllowedAdminCIDRs[0] != "192.168.1.0/24" {
		t.Errorf("AllowedAdminCIDRs = %v, want [192.168.1.0/24]", got.AllowedAdminCIDRs)
	}
}

func TestConfigFromClusterState_EmptyControlPlanes(t *testing.T) {
	cfg := &types.Config{
		HAProxyIP:            net.ParseIP("192.168.1.237"),
		HAProxyStatsUser:     "admin",
		HAProxyStatsPassword: "pass",
	}

	state := &types.ClusterState{
		ControlPlanes: []types.NodeState{},
		Workers: []types.NodeState{
			{VMID: 301, IP: net.ParseIP("192.168.1.211")},
		},
	}

	got := ConfigFromClusterState(cfg, state)

	if len(got.ControlPlanes) != 0 {
		t.Errorf("ControlPlanes should be empty, got %d", len(got.ControlPlanes))
	}

	// Workers should still populate IngressNodes
	if len(got.IngressNodes) != 1 {
		t.Errorf("IngressNodes should have 1 worker, got %d", len(got.IngressNodes))
	}

	// Should still be able to generate (will error due to empty backends)
	_, err := got.Generate()
	if err == nil {
		t.Error("expected error when generating config with no control planes")
	}
}

func TestConfigFromClusterState_NilState(t *testing.T) {
	cfg := &types.Config{
		HAProxyIP:            net.ParseIP("192.168.1.237"),
		HAProxyStatsUser:     "admin",
		HAProxyStatsPassword: "pass",
	}

	// This should handle nil state gracefully (though may panic depending on design)
	// Testing that it doesn't crash with empty control planes
	state := &types.ClusterState{
		ControlPlanes: nil,
	}

	got := ConfigFromClusterState(cfg, state)

	if got.ControlPlanes == nil {
		// nil slice is acceptable, but let's verify other fields
		if !got.HAProxyIP.Equal(cfg.HAProxyIP) {
			t.Error("HAProxyIP not set correctly")
		}
	}
}

func TestBackend_Struct(t *testing.T) {
	// Test that Backend struct can be created and fields accessed
	ip := net.ParseIP("192.168.1.201")
	backend := Backend{
		VMID: 201,
		IP:   ip,
	}

	if backend.VMID != 201 {
		t.Errorf("VMID = %d, want 201", backend.VMID)
	}
	if !backend.IP.Equal(ip) {
		t.Errorf("IP = %v, want %v", backend.IP, ip)
	}
}

func TestConfig_Generate_AdminAllowlist(t *testing.T) {
	config := Config{
		HAProxyIP: net.ParseIP("192.168.1.237"),
		ControlPlanes: []Backend{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
		},
		AllowedAdminCIDRs: []string{"192.168.1.0/24", "203.0.113.5/32"},
	}

	got, err := config.Generate()
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}

	wantACL := "tcp-request connection reject unless { src 192.168.1.0/24 203.0.113.5/32 }"
	if strings.Count(got, wantACL) != 2 {
		t.Errorf("expected admin allowlist ACL on both k8s and talos frontends, got config:\n%s", got)
	}
}

func TestConfig_Generate_NoAdminAllowlist(t *testing.T) {
	config := Config{
		HAProxyIP: net.ParseIP("192.168.1.237"),
		ControlPlanes: []Backend{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
		},
	}

	got, err := config.Generate()
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}

	if strings.Contains(got, "tcp-request connection reject") {
		t.Errorf("expected no admin allowlist ACL when AllowedAdminCIDRs is empty, got config:\n%s", got)
	}
}

func TestConfig_Generate_InvalidAdminCIDR(t *testing.T) {
	config := Config{
		HAProxyIP: net.ParseIP("192.168.1.237"),
		ControlPlanes: []Backend{
			{VMID: 201, IP: net.ParseIP("192.168.1.201")},
		},
		AllowedAdminCIDRs: []string{"not-a-cidr"},
	}

	_, err := config.Generate()
	if err == nil {
		t.Fatal("expected error for invalid CIDR, got nil")
	}
	if !strings.Contains(err.Error(), "invalid admin CIDR") {
		t.Errorf("error = %v, want containing 'invalid admin CIDR'", err)
	}
}

func TestConfig_Generate_InternalIngress(t *testing.T) {
	base := Config{
		HAProxyIP:       net.ParseIP("192.168.1.237"),
		ControlPlanes:   []Backend{{VMID: 201, IP: net.ParseIP("192.168.1.201")}},
		IngressNodes:    []Backend{{VMID: 301, IP: net.ParseIP("192.168.1.211")}},
		IngressHTTPPort: 30180,
		IngressTLSPort:  30543,
	}
	off, err := base.Generate()
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}
	if strings.Contains(off, "8443") || strings.Contains(off, "internal") {
		t.Error("internal ingress rendered without being asked for")
	}

	// A source list alone must not open anything.
	listOnly := base
	listOnly.InternalAllowedCIDRs = []string{"192.168.1.0/24"}
	if got, err := listOnly.Generate(); err != nil || got != off {
		t.Errorf("source list without a port changed the config (err %v)", err)
	}

	on := listOnly
	on.InternalIngressPort = 30643
	on.InternalAllowedCIDRs = []string{"192.168.1.0/24", "100.64.0.0/10"}
	got, err := on.Generate()
	if err != nil {
		t.Fatalf("Generate() unexpected error: %v", err)
	}
	// Appending only is what keeps every existing frontend as it was.
	if !strings.HasPrefix(got, strings.TrimRight(off, "\n")) {
		t.Error("enabling internal ingress changed the existing sections")
	}
	for _, want := range []string{
		"bind 192.168.1.237:8443",
		"tcp-request connection reject unless { src 192.168.1.0/24 100.64.0.0/10 }",
		"tcp-check connect port 30643",
		"server ingress-301 192.168.1.211:30643 check",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config missing %q", want)
		}
	}

	for name, cidrs := range map[string][]string{"no list": nil, "bad entry": {"192.168.1.0"}} {
		bad := on
		bad.InternalAllowedCIDRs = cidrs
		if _, err := bad.Generate(); err == nil {
			t.Errorf("%s: Generate() succeeded, want an error", name)
		}
	}
}

func TestConfigFromClusterState_InternalIngress(t *testing.T) {
	cfg := &types.Config{
		HAProxyIP:                   net.ParseIP("192.168.1.237"),
		InternalIngressNodePort:     30643,
		InternalIngressAllowedCIDRs: []string{"192.168.1.0/24"},
	}
	got := ConfigFromClusterState(cfg, &types.ClusterState{})
	if got.InternalIngressPort != 30643 || len(got.InternalAllowedCIDRs) != 1 {
		t.Errorf("internal ingress settings not carried over: %d %v", got.InternalIngressPort, got.InternalAllowedCIDRs)
	}
}

func TestConfig_Generate_InternalIngressLimits(t *testing.T) {
	config := func(port int, cidrs ...string) *Config {
		return &Config{
			HAProxyIP:            net.ParseIP("192.168.1.237"),
			ControlPlanes:        []Backend{{VMID: 201, IP: net.ParseIP("192.168.1.201")}},
			IngressNodes:         []Backend{{VMID: 301, IP: net.ParseIP("192.168.1.211")}},
			IngressHTTPPort:      30180,
			IngressTLSPort:       30543,
			InternalIngressPort:  port,
			InternalAllowedCIDRs: cidrs,
		}
	}

	for _, cidr := range []string{
		"10.0.0.0/8", "10.1.2.3/32", "172.16.0.0/12", "172.31.255.0/24",
		"192.168.0.0/16", "192.168.1.0/24", "100.64.0.0/10", "100.127.255.255/32",
	} {
		if _, err := config(30643, cidr).Generate(); err != nil {
			t.Errorf("private range %s refused: %v", cidr, err)
		}
	}
	for _, cidrs := range [][]string{
		{"0.0.0.0/0"}, {"::/0"}, {"0.0.0.0/1", "128.0.0.0/1"}, {"203.0.113.0/24"}, {"8.8.8.8/32"},
		{"10.0.0.0/7"}, {"172.16.0.0/11"}, {"172.32.0.0/16"}, {"192.168.0.0/15"}, {"100.0.0.0/8"},
		{"100.128.0.0/16"}, {"fd00::/8"}, {"::ffff:192.168.1.0/120"}, {"192.168.1.0/24", "0.0.0.0/0"},
	} {
		if _, err := config(30643, cidrs...).Generate(); err == nil {
			t.Errorf("%v: expected an error", cidrs)
		}
	}

	for _, port := range []int{30000, 32767} {
		if _, err := config(port, "192.168.1.0/24").Generate(); err != nil {
			t.Errorf("port %d refused: %v", port, err)
		}
	}
	for _, port := range []int{-1, 443, 8443, 29999, 32768, 30180, 30543} {
		if _, err := config(port, "192.168.1.0/24").Generate(); err == nil {
			t.Errorf("port %d: expected an error", port)
		}
	}
}
