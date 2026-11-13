package conn_test

import (
	"net/url"
	"testing"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/conn"
)

func TestPlainCredential(t *testing.T) {
	basic := pconfig.HTTPClientConfig{BasicAuth: &pconfig.BasicAuth{Username: "detective", PasswordFile: "pw"}}
	for _, tc := range []struct {
		url  string
		hc   pconfig.HTTPClientConfig
		want bool
	}{
		{"http://metrics.example.com/prometheus", basic, true},
		{"http://203.0.113.10:9009", basic, true},
		{"https://metrics.example.com/prometheus", basic, false},
		{"http://metrics.example.com/prometheus", pconfig.HTTPClientConfig{}, false},
		{"http://127.0.0.1:9090", basic, false},
		{"http://localhost:9090", basic, false},
		{"http://10.0.0.5:3100", basic, false},
		{"http://loki:3100", basic, false},
		{"http://grafana.example.com", pconfig.HTTPClientConfig{Authorization: &pconfig.Authorization{CredentialsFile: "token"}}, true},
	} {
		u, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		if got := conn.PlainCredential(u, tc.hc); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.url, got, tc.want)
		}
	}
}
