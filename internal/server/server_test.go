package server_test

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/testutil"
)

type fakeAPI struct{ feedback []string }

func (*fakeAPI) Findings(context.Context, time.Duration) ([]finding.Finding, error) {
	return []finding.Finding{{ID: "c@1"}}, nil
}

func (*fakeAPI) Finding(_ context.Context, id string) (finding.Finding, any, error) {
	if id != "c@1" {
		return finding.Finding{}, nil, server.ErrNotFound
	}
	return finding.Finding{ID: id}, map[string]int{"tool_calls": 1}, nil
}

func (f *fakeAPI) Feedback(_ context.Context, id, fb, _ string) error {
	if id != "c@1" {
		return server.ErrNotFound
	}
	f.feedback = append(f.feedback, fb)
	return nil
}

func start(t *testing.T, cfg config.Server, api server.API) string {
	t.Helper()
	cfg.Listen = "127.0.0.1:0"
	s, err := server.New(cfg, prometheus.NewRegistry(), func() error { return nil }, func() any { return map[string]string{"phase": "running"} }, api)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	scheme := "http"
	if cfg.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + s.Addr()
}

func status(t *testing.T, c *http.Client, method, url, token, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestBearerAuthAndAPI(t *testing.T) {
	dir := t.TempDir()
	token := testutil.WriteFile(t, dir, "token", []byte("s3cret\n"))
	api := &fakeAPI{}
	base := start(t, config.Server{Auth: &config.ServerAuth{BearerTokenFile: token}}, api)
	c := http.DefaultClient
	for _, tc := range []struct {
		method, path, token, body string
		want                      int
	}{
		{"GET", "/healthz", "", "", 200},
		{"GET", "/status", "", "", 401},
		{"GET", "/status", "wrong", "", 401},
		{"GET", "/status", "s3cret", "", 200},
		{"GET", "/metrics", "", "", 401},
		{"GET", "/api/findings", "s3cret", "", 200},
		{"GET", "/api/findings/c@1", "s3cret", "", 200},
		{"GET", "/api/findings/nope", "s3cret", "", 404},
		{"POST", "/api/findings/c@1/feedback", "s3cret", `{"feedback": "maybe"}`, 400},
		{"POST", "/api/findings/c@1/feedback", "s3cret", `{"feedback": "noise", "note": "nightly job"}`, 204},
		{"POST", "/api/findings/nope/feedback", "s3cret", `{"feedback": "noise"}`, 404},
	} {
		if got := status(t, c, tc.method, base+tc.path, tc.token, tc.body); got != tc.want {
			t.Errorf("%s %s with %q: %d, want %d", tc.method, tc.path, tc.token, got, tc.want)
		}
	}
	if len(api.feedback) != 1 || api.feedback[0] != "noise" {
		t.Errorf("feedback = %v", api.feedback)
	}
	open := false
	base = start(t, config.Server{Auth: &config.ServerAuth{BearerTokenFile: token}, MetricsAuth: &open}, nil)
	if got := status(t, c, "GET", base+"/metrics", "", ""); got != 200 {
		t.Errorf("/metrics with metrics_auth false: %d", got)
	}
}

func TestClientCertificates(t *testing.T) {
	ca := testutil.NewCA(t, "detective")
	dir := t.TempDir()
	certFile, keyFile := ca.Server(t).WriteFiles(t, dir, "server")
	caFile := testutil.WriteFile(t, dir, "ca.pem", ca.PEM)
	base := start(t, config.Server{TLS: &config.ServerTLS{CertFile: certFile, KeyFile: keyFile, ClientCAFile: caFile}}, nil)
	anon := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS12}}}
	withCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: ca.Pool(), Certificates: []tls.Certificate{ca.Client(t, "ops", testutil.ECDSAP256, time.Hour).TLS}, MinVersion: tls.VersionTLS12,
	}}}
	if got := status(t, anon, "GET", base+"/healthz", "", ""); got != 200 {
		t.Errorf("/healthz without a client certificate: %d, want 200 for container health checks", got)
	}
	if got := status(t, anon, "GET", base+"/status", "", ""); got != 401 {
		t.Errorf("/status without a client certificate: %d, want 401", got)
	}
	if got := status(t, withCert, "GET", base+"/status", "", ""); got != 200 {
		t.Errorf("/status with a client certificate: %d, want 200", got)
	}
}
