package conn_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/testutil"
)

func get(t *testing.T, ep *conn.Endpoint, path string) (int, string) {
	t.Helper()
	resp, err := ep.Do(context.Background(), http.MethodGet, path, nil, nil, "")
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

var hello = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, "hello "+r.URL.Path)
})

// TestRotation checks that credentials and client certificates are re-read from their files, so a rotation
// needs no restart.
func TestRotation(t *testing.T) {
	dir := t.TempDir()
	ca, clientCA := testutil.NewCA(t, "server CA"), testutil.NewCA(t, "client CA")
	testutil.WriteFile(t, dir, "ca.crt", ca.PEM)
	certFile, keyFile := clientCA.Client(t, "detective", testutil.ECDSAP521, time.Hour).WriteFiles(t, dir, "client")
	pwFile := testutil.WriteFile(t, dir, "pw", []byte("one\n"))

	opts := testutil.ServerOptions{Prefix: "/prometheus", ClientCA: clientCA, Mode: testutil.RequireClientCert, BasicUser: "detective", BasicPassword: "one"}
	srv := testutil.NewServer(t, ca, opts, hello)

	cfg, err := config.Parse([]byte(`
sources:
  prometheus:
    url: `+srv.URL+`/prometheus
    http_config:
      basic_auth: { username: detective, password_file: pw }
      tls_config: { ca_file: ca.crt, cert_file: client.crt, key_file: client.key }
`), dir)
	if err != nil {
		t.Fatal(err)
	}
	eps, err := conn.Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ep := eps.Prometheus
	if code, body := get(t, ep, "/api/v1/query"); code != 200 || body != "hello /api/v1/query" {
		t.Fatalf("got %d %q", code, body)
	}

	// The server's password changes; the old one fails until the file is updated.
	opts.BasicPassword = "two"
	srv2 := testutil.NewServer(t, ca, opts, hello)
	ep2, err := conn.New("prometheus", srv2.URL+"/prometheus", cfg.Sources.Prometheus.HTTPConfig, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, ep2, "/api/v1/query"); code != 401 {
		t.Fatalf("old password: got %d, want 401", code)
	}
	if err := os.WriteFile(pwFile, []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, ep2, "/api/v1/query"); code != 200 {
		t.Fatalf("rotated password: got %d, want 200", code)
	}

	// A client certificate from another CA is rejected; rotating the files back in fixes new connections.
	newCert, newKey := testutil.NewCA(t, "other CA").Client(t, "detective", testutil.RSA2048, time.Hour).WriteFiles(t, t.TempDir(), "x")
	good, _ := os.ReadFile(certFile)
	goodKey, _ := os.ReadFile(keyFile)
	copyFile(t, newCert, certFile)
	copyFile(t, newKey, keyFile)
	ep2.Client.CloseIdleConnections()
	if code, body := get(t, ep2, "/api/v1/query"); code == 200 {
		t.Fatalf("certificate from another CA accepted: %s", body)
	}
	_ = os.WriteFile(certFile, good, 0o600)
	_ = os.WriteFile(keyFile, goodKey, 0o600)
	ep2.Client.CloseIdleConnections()
	if code, body := get(t, ep2, "/api/v1/query"); code != 200 {
		t.Fatalf("restored certificate: got %d %s", code, body)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGrafanaProxyAndOrgHeader(t *testing.T) {
	ca := testutil.NewCA(t, "CA")
	var gotOrg, gotPath string
	srv := testutil.NewServer(t, ca, testutil.ServerOptions{Prefix: "/grafana", Bearer: "tok"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOrg, gotPath = r.Header.Get("X-Grafana-Org-Id"), r.URL.Path
	}))
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "ca.crt", ca.PEM)
	cfg, err := config.Parse([]byte(`
sources:
  grafana:
    url: `+srv.URL+`/grafana
    org_id: 3
    http_config: { authorization: { credentials: tok }, tls_config: { ca_file: ca.crt } }
  loki: { grafana_datasource_uid: abc }
`), dir)
	if err != nil {
		t.Fatal(err)
	}
	eps, err := conn.Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, eps.Loki, "/loki/api/v1/labels"); code != 200 {
		t.Fatalf("got %d %s", code, body)
	}
	if gotOrg != "3" || gotPath != "/api/datasources/proxy/uid/abc/loki/api/v1/labels" {
		t.Errorf("org header %q, path %q", gotOrg, gotPath)
	}
	if eps.GrafanaAnnotations == nil || eps.Loki.Via != "Grafana datasource abc" {
		t.Errorf("endpoints = %+v", eps)
	}
}

func TestMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"status":"error","error":"bad query"}`:                   "bad query",
		`{"error":{"message":"model not found","type":"x"}}`:       "model not found",
		`{"message":"Unauthorized"}`:                               "Unauthorized",
		"<html><head><title>502 Bad Gateway</title></head></html>": "502 Bad Gateway",
		"too many requests\n":                                      "too many requests",
		"<html><body>no title</body></html>":                       "",
	} {
		if got := conn.Message([]byte(body)); got != want {
			t.Errorf("Message(%q) = %q, want %q", body, got, want)
		}
	}
}
