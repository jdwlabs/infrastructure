package haproxy

import (
	"bytes"
	"fmt"
	"net"
	"text/template"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
)

// Backend represents a control plane backend server in HAProxy
type Backend struct {
	VMID types.VMID
	IP   net.IP
}

// Config holds all data needed to generate an HAProxy configuration
type Config struct {
	HAProxyIP         net.IP
	StatsUser         string
	StatsPassword     string
	ControlPlanes     []Backend
	IngressNodes      []Backend // All nodes exposing ingress NodePort (CPs + workers)
	IngressHTTPPort   int       // NodePort for HTTP ingress traffic
	IngressTLSPort    int       // NodePort for HTTPS/TLS ingress traffic
	AllowedAdminCIDRs []string  // If set, restricts k8s/talos apiserver frontends to these source CIDRs

	// InternalIngressPort is the NodePort of a second, internal gateway. Zero
	// leaves the :8443 frontend out. It is never rendered without a source list.
	InternalIngressPort  int
	InternalAllowedCIDRs []string
}

const haproxyTemplate = `# ======= GLOBAL =======
global
    log /dev/log local0 info
    log /dev/log local1 notice
    chroot /var/lib/haproxy
    stats socket /run/haproxy/admin.sock mode 660 level admin
    stats timeout 30s
    user haproxy
    group haproxy
    maxconn 32000
    ulimit-n 65535
    nbthread 4
    cpu-map auto:1/1-4 0-3
    tune.ssl.default-dh-param 2048
    daemon

# ======= DEFAULTS =======
defaults
    mode tcp
    log global
    option tcplog
    option tcp-check
    option dontlognull
    option tcp-smart-connect
    option redispatch
    retries 3
    timeout connect 5s
    timeout client 30s
    timeout server 30s
    timeout check 5s
    maxconn 32000

# ======= STATS =======
listen stats
    mode http
    bind {{ .HAProxyIP }}:9000
    stats enable
    stats uri /
    stats refresh 5s
    stats show-legends
    stats admin if TRUE
{{- if and .StatsUser .StatsPassword }}
    stats auth {{ .StatsUser }}:{{ .StatsPassword }}
{{- end }}

# ======= KUBERNETES API =======
frontend k8s-apiserver
    mode tcp
    bind {{ .HAProxyIP }}:6443
    option tcplog
{{- if .AllowedAdminCIDRs }}
    tcp-request connection reject unless { src {{ range .AllowedAdminCIDRs }}{{ . }} {{ end }}}
{{- end }}
    tcp-request inspect-delay 5s
    tcp-request content accept if { req_ssl_hello_type 1 }
    default_backend k8s-controlplane

backend k8s-controlplane
    mode tcp
    balance leastconn
    option tcp-check
    tcp-check connect port 6443
    default-server inter 5s fall 3 rise 2
{{- range .ControlPlanes }}
    server talos-cp-{{ .VMID }} {{ .IP }}:6443 check
{{- end }}

# ======= TALOS API =======
frontend talos-apiserver
    mode tcp
    bind {{ .HAProxyIP }}:50000
    option tcplog
{{- if .AllowedAdminCIDRs }}
    tcp-request connection reject unless { src {{ range .AllowedAdminCIDRs }}{{ . }} {{ end }}}
{{- end }}
    tcp-request inspect-delay 5s
    tcp-request content accept if { req_ssl_hello_type 1 }
    default_backend talos-controlplane

backend talos-controlplane
    mode tcp
    balance leastconn
    option tcp-check
    tcp-check connect port 50000
    default-server inter 5s fall 3 rise 2
    timeout connect 10s
    timeout server 60s
{{- range .ControlPlanes }}
    server talos-cp-{{ .VMID }} {{ .IP }}:50000 check
{{- end }}
{{- if .IngressNodes }}

# ======= HTTP INGRESS =======
frontend http-ingress
    mode tcp
    bind {{ .HAProxyIP }}:80
    option tcplog
    default_backend ingress-http

backend ingress-http
    mode tcp
    balance roundrobin
    option tcp-check
    tcp-check connect port {{ .IngressHTTPPort }}
    default-server inter 5s fall 3 rise 2
{{- range .IngressNodes }}
    server ingress-{{ .VMID }} {{ .IP }}:{{ $.IngressHTTPPort }} check
{{- end }}

# ======= HTTPS INGRESS =======
frontend https-ingress
    mode tcp
    bind {{ .HAProxyIP }}:443
    option tcplog
    tcp-request inspect-delay 5s
    tcp-request content accept if { req_ssl_hello_type 1 }
    default_backend ingress-https

backend ingress-https
    mode tcp
    balance roundrobin
    option tcp-check
    tcp-check connect port {{ .IngressTLSPort }}
    default-server inter 5s fall 3 rise 2
{{- range .IngressNodes }}
    server ingress-{{ .VMID }} {{ .IP }}:{{ $.IngressTLSPort }} check
{{- end }}
{{- if .InternalIngressPort }}

# ======= INTERNAL INGRESS (LAN only) =======
frontend internal-ingress
    mode tcp
    bind {{ .HAProxyIP }}:8443
    option tcplog
    tcp-request connection reject unless { src {{ range .InternalAllowedCIDRs }}{{ . }} {{ end }}}
    tcp-request inspect-delay 5s
    tcp-request content accept if { req_ssl_hello_type 1 }
    default_backend ingress-internal

backend ingress-internal
    mode tcp
    balance roundrobin
    option tcp-check
    tcp-check connect port {{ .InternalIngressPort }}
    default-server inter 5s fall 3 rise 2
{{- range .IngressNodes }}
    server ingress-{{ .VMID }} {{ .IP }}:{{ $.InternalIngressPort }} check
{{- end }}
{{- end }}
{{- end }}
`

// privateBlocks are the RFC 1918 ranges and the shared range tailnets use.
var privateBlocks = []net.IPNet{
	{IP: net.IPv4(10, 0, 0, 0), Mask: net.CIDRMask(8, 32)},
	{IP: net.IPv4(172, 16, 0, 0), Mask: net.CIDRMask(12, 32)},
	{IP: net.IPv4(192, 168, 0, 0), Mask: net.CIDRMask(16, 32)},
	{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)},
}

func isPrivateBlock(block *net.IPNet) bool {
	ones, bits := block.Mask.Size()
	for _, private := range privateBlocks {
		outer, _ := private.Mask.Size()
		if bits == 32 && ones >= outer && private.Contains(block.IP) {
			return true
		}
	}
	return false
}

// Generate renders the HAProxy configuration from the template
func (c *Config) Generate() (string, error) {
	if c.HAProxyIP == nil {
		return "", fmt.Errorf("HAProxy IP is required")
	}
	if len(c.ControlPlanes) == 0 {
		return "", fmt.Errorf("at least one control plane backend is required")
	}
	if len(c.IngressNodes) > 0 {
		if c.IngressHTTPPort == 0 {
			return "", fmt.Errorf("ingress HTTP port is required when ingress nodes are configured")
		}
		if c.IngressTLSPort == 0 {
			return "", fmt.Errorf("ingress TLS port is required when ingress nodes are configured")
		}
	}
	for _, cidr := range c.AllowedAdminCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return "", fmt.Errorf("invalid admin CIDR %q: %w", cidr, err)
		}
	}

	if c.InternalIngressPort != 0 && len(c.InternalAllowedCIDRs) == 0 {
		return "", fmt.Errorf("internal ingress needs a source allow-list")
	}
	// Outside the NodePort range, or on a public gateway's NodePort, the second
	// port would forward to something that was never meant to be behind it.
	if p := c.InternalIngressPort; p != 0 && (p < 30000 || p > 32767 || p == c.IngressHTTPPort || p == c.IngressTLSPort) {
		return "", fmt.Errorf("internal ingress port %d must be its own NodePort in 30000-32767", p)
	}
	for _, cidr := range c.InternalAllowedCIDRs {
		_, block, err := net.ParseCIDR(cidr)
		if err != nil {
			return "", fmt.Errorf("invalid internal ingress CIDR %q: %w", cidr, err)
		}
		if !isPrivateBlock(block) {
			return "", fmt.Errorf("internal ingress CIDR %q is not wholly inside a private or tailnet range", cidr)
		}
	}

	tmpl, err := template.New("haproxy").Parse(haproxyTemplate)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, c); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}

	return buf.String(), nil
}

// ConfigFromClusterState builds an HAProxy Config from the current cluster state
func ConfigFromClusterState(cfg *types.Config, state *types.ClusterState) *Config {
	haConfig := &Config{
		HAProxyIP:         cfg.HAProxyIP,
		StatsUser:         cfg.HAProxyStatsUser,
		StatsPassword:     cfg.HAProxyStatsPassword,
		IngressHTTPPort:   cfg.IngressHTTPNodePort,
		IngressTLSPort:    cfg.IngressTLSNodePort,
		AllowedAdminCIDRs: cfg.AdminAllowedCIDRs,

		InternalIngressPort:  cfg.InternalIngressNodePort,
		InternalAllowedCIDRs: cfg.InternalIngressAllowedCIDRs,
	}

	for _, cp := range state.ControlPlanes {
		if cp.IP == nil {
			continue
		}
		haConfig.ControlPlanes = append(haConfig.ControlPlanes, Backend{
			VMID: cp.VMID,
			IP:   cp.IP,
		})
	}

	for _, w := range state.Workers {
		if w.IP == nil {
			continue
		}
		haConfig.IngressNodes = append(haConfig.IngressNodes, Backend{
			VMID: w.VMID,
			IP:   w.IP,
		})
	}

	return haConfig
}
