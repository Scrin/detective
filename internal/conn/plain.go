package conn

import (
	"net"
	"net/url"
	"strings"

	pconfig "github.com/prometheus/common/config"
)

// PlainCredential reports whether hc sends a credential to u over plain HTTP, to a host that may be beyond a private
// network: anything but a loopback, private or link-local address, or a name without dots, such as a container's on
// a Docker network.
func PlainCredential(u *url.URL, hc pconfig.HTTPClientConfig) bool {
	if u == nil || u.Scheme != "http" {
		return false
	}
	if hc.BasicAuth == nil && hc.Authorization == nil && hc.OAuth2 == nil && hc.BearerToken == "" && hc.BearerTokenFile == "" {
		return false
	}
	return BeyondPrivateNetwork(u.Hostname())
}

// BeyondPrivateNetwork reports whether host may be beyond a private network: anything but a loopback, private or
// link-local address, a name without dots, such as a container's on a Docker network, or a Unix socket's path.
func BeyondPrivateNetwork(host string) bool {
	if strings.HasPrefix(host, "/") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast()
	}
	return host != "localhost" && strings.Contains(host, ".")
}

// All returns every endpoint that was built, Grafana's annotations credential included when it's its own.
func (e *Endpoints) All() []*Endpoint {
	var out []*Endpoint
	for _, ep := range []*Endpoint{e.Loki, e.Prometheus, e.Tempo, e.Grafana} {
		if ep != nil {
			out = append(out, ep)
		}
	}
	if e.GrafanaAnnotations != nil && e.GrafanaAnnotations != e.Grafana {
		out = append(out, e.GrafanaAnnotations)
	}
	return append(out, e.Alertmanagers...)
}
