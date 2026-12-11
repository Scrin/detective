package check_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/check"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

type env struct {
	t   *testing.T
	dir string
	ca  *testutil.CA
	// caFile is the server CA, for tls_config.ca_file.
	caFile string
	// clientCA signs client certificates; certFile and keyFile are a client certificate from it.
	clientCA          *testutil.CA
	certFile, keyFile string
	pwFile            string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), ca: testutil.NewCA(t, "Test Server CA"), clientCA: testutil.NewCA(t, "Test Client CA")}
	e.caFile = testutil.WriteFile(t, e.dir, "ca.crt", e.ca.PEM)
	e.certFile, e.keyFile = e.clientCA.Client(t, "detective", testutil.ECDSAP521, 90*24*time.Hour).WriteFiles(t, e.dir, "client")
	e.pwFile = testutil.WriteFile(t, e.dir, "password", []byte("s3cret\n"))
	return e
}

func (e *env) run(yaml string) *report.Report {
	e.t.Helper()
	cfg, err := config.Parse([]byte(yaml), e.dir)
	if err != nil {
		e.t.Fatalf("config: %v\n%s", err, yaml)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := check.New(cfg, clock.Real{})
	c.Getenv = func(string) string { return "" } // the tests' own OTEL_* variables, if any, aren't theirs
	rep := c.Run(ctx)
	var b bytes.Buffer
	_ = rep.WriteText(&b)
	e.t.Log("\n" + b.String())
	return rep
}

// find returns the first step or capability called name in the result called result.
func find(t *testing.T, rep *report.Report, result, name string) report.Item {
	t.Helper()
	for _, r := range rep.Sections {
		if r.Name != result {
			continue
		}
		for _, it := range append(append([]report.Item{}, r.Steps...), r.Capabilities...) {
			if it.Name == name {
				return it
			}
		}
		t.Fatalf("%s has no %s item", result, name)
	}
	t.Fatalf("no result %s", result)
	return report.Item{}
}

func want(t *testing.T, it report.Item, status report.Status, detail string) {
	t.Helper()
	if it.Status != status || !strings.Contains(it.Detail+" "+it.Hint, detail) {
		t.Errorf("%s = %s %q (hint %q), want %s containing %q", it.Name, it.Status, it.Detail, it.Hint, status, detail)
	}
}

func lokiStreams() []map[string]string {
	return []map[string]string{
		{"host": "web1", "compose_project": "shop", "container_name": "shop-api-1"},
		{"host": "web1", "unit": "sshd.service"},
	}
}

func TestLokiMTLSUnderPrefix(t *testing.T) {
	e := newEnv(t)
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Prefix: "/loki-proxy", ClientCA: e.clientCA, Mode: testutil.RequireClientCert},
		&testutil.FakeLoki{Streams: lokiStreams(), Patterns: false})
	rep := e.run(fmt.Sprintf(`
sources:
  loki:
    url: %s/loki-proxy
    http_config:
      tls_config: { ca_file: ca.crt, cert_file: client.crt, key_file: client.key }
`, srv.URL))
	want(t, find(t, rep, "loki", "tls"), report.OK, "certificate for localhost")
	want(t, find(t, rep, "loki", "client-cert"), report.OK, "sent detective from Test Client CA")
	want(t, find(t, rep, "loki", "auth"), report.OK, "client certificate")
	want(t, find(t, rep, "loki", "api"), report.OK, "Loki API: 4 labels")
	want(t, find(t, rep, "loki", "patterns API"), report.Info, "off")
	want(t, find(t, rep, "loki", "index stats"), report.OK, "on")
	want(t, find(t, rep, "loki", "history"), report.OK, "365 days")
	if failed, _ := rep.Counts(); failed != 0 {
		t.Errorf("%d failures, want 0", failed)
	}
}

func TestClientCertFailures(t *testing.T) {
	e := newEnv(t)
	wrongCert, wrongKey := testutil.NewCA(t, "Other CA").Client(t, "detective", testutil.RSA2048, 90*24*time.Hour).WriteFiles(t, e.dir, "wrong")
	for _, tc := range []struct {
		name string
		mode testutil.ClientCertMode
		tls  string
		want string
	}{
		{"tls missing", testutil.RequireClientCert, "{ ca_file: ca.crt }", "requires a client certificate and none was sent"},
		{"tls wrong CA", testutil.RequireClientCert, fmt.Sprintf("{ ca_file: ca.crt, cert_file: %s, key_file: %s }", wrongCert, wrongKey), "rejected the client certificate"},
		{"nginx missing", testutil.NginxClientCert, "{ ca_file: ca.crt }", "requires a client certificate and none was sent"},
		{"nginx wrong CA", testutil.NginxClientCert, fmt.Sprintf("{ ca_file: ca.crt, cert_file: %s, key_file: %s }", wrongCert, wrongKey), "rejected the client certificate"},
		{"unreadable", testutil.RequireClientCert, "{ ca_file: ca.crt, cert_file: missing.crt, key_file: missing.key }", "missing.crt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{ClientCA: e.clientCA, Mode: tc.mode}, &testutil.FakeLoki{})
			rep := e.run(fmt.Sprintf("sources:\n  loki:\n    url: %s\n    http_config:\n      tls_config: %s\n", srv.URL, tc.tls))
			want(t, find(t, rep, "loki", "client-cert"), report.Fail, tc.want)
		})
	}
}

func TestServerTLSFailures(t *testing.T) {
	e := newEnv(t)
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{}, &testutil.FakeProm{})
	plain := testutil.NewServer(t, e.ca, testutil.ServerOptions{Plain: true}, &testutil.FakeProm{})
	for _, tc := range []struct {
		name, url, tls, want string
	}{
		{"untrusted CA", srv.URL, "{}", "set tls_config.ca_file"},
		{"wrong name", srv.URL, "{ ca_file: ca.crt, server_name: wrong.example }", "wrong.example"},
		{"not TLS", strings.Replace(plain.URL, "http://", "https://", 1), "{}", "didn't answer with TLS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := e.run(fmt.Sprintf("sources:\n  prometheus:\n    url: %s\n    http_config:\n      tls_config: %s\n", tc.url, tc.tls))
			want(t, find(t, rep, "prometheus", "tls"), report.Fail, tc.want)
		})
	}
}

func TestNetworkFailures(t *testing.T) {
	e := newEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()
	rep := e.run("sources:\n  prometheus:\n    url: https://" + closed + "\n")
	want(t, find(t, rep, "prometheus", "tcp"), report.Fail, "can't connect")

	rep = e.run("sources:\n  prometheus:\n    url: https://detective-check.invalid\n")
	want(t, find(t, rep, "prometheus", "dns"), report.Fail, "can't resolve detective-check.invalid")
}

func TestBasicAuthAndPathPrefix(t *testing.T) {
	e := newEnv(t)
	fp := &testutil.FakeProm{Series: []map[string]string{{"__name__": "up", "job": "node"}, {"__name__": "node_uname_info", "job": "node"}}}
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Prefix: "/prometheus", BasicUser: "detective", BasicPassword: "s3cret"}, fp)
	badPw := testutil.WriteFile(t, e.dir, "bad", []byte("nope"))

	for _, tc := range []struct {
		name, path, auth, step string
		status                 report.Status
		want                   string
	}{
		{"ok", "/prometheus", "basic_auth: { username: detective, password_file: password }", "api", report.OK, "Prometheus query API"},
		{"no credentials", "/prometheus", "{}", "auth", report.Fail, "set basic_auth"},
		{"wrong password", "/prometheus", "basic_auth: { username: detective, password_file: " + badPw + " }", "auth", report.Fail, "credentials rejected (401) for Basic auth as detective"},
		{"missing prefix", "", "basic_auth: { username: detective, password_file: password }", "api", report.Fail, "try " + srv.URL + "/prometheus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := tc.auth
			if !strings.HasPrefix(hc, "{") {
				hc = "{ tls_config: { ca_file: ca.crt }, " + hc + " }"
			} else {
				hc = "{ tls_config: { ca_file: ca.crt } }"
			}
			rep := e.run(fmt.Sprintf("sources:\n  prometheus:\n    url: %s%s\n    http_config: %s\n", srv.URL, tc.path, hc))
			want(t, find(t, rep, "prometheus", tc.step), tc.status, tc.want)
			if tc.name == "ok" {
				want(t, find(t, rep, "prometheus", "scrape"), report.Info, "interval ≈ 1m0s")
				want(t, find(t, rep, "prometheus", "metrics"), report.Info, "found: node_exporter")
				want(t, find(t, rep, "prometheus", "history"), report.OK, "365 days")
				want(t, find(t, rep, "prometheus", "version"), report.Info, "Grafana Mimir 2.17.0")
			}
		})
	}
}

func TestShortHistory(t *testing.T) {
	e := newEnv(t)
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{}, &testutil.FakeProm{HistoryDays: 2, Series: []map[string]string{{"__name__": "up"}}})
	rep := e.run(fmt.Sprintf("sources:\n  prometheus:\n    url: %s\n    http_config: { tls_config: { ca_file: ca.crt } }\n", srv.URL))
	want(t, find(t, rep, "prometheus", "history"), report.Warn, "data found 1 day back, but not 7 days")
}

func TestBearerPlusMTLS(t *testing.T) {
	e := newEnv(t)
	tokenFile := testutil.WriteFile(t, e.dir, "token", []byte("tempo-token\n"))
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{ClientCA: e.clientCA, Mode: testutil.NginxClientCert, Bearer: "tempo-token"},
		&testutil.FakeTempo{Services: []string{"checkout", "cart"}})
	rep := e.run(fmt.Sprintf(`
sources:
  tempo:
    url: %s
    http_config:
      authorization: { credentials_file: %s }
      tls_config: { ca_file: ca.crt, cert_file: client.crt, key_file: client.key }
`, srv.URL, tokenFile))
	want(t, find(t, rep, "tempo", "auth"), report.OK, "Bearer credentials + client certificate")
	want(t, find(t, rep, "tempo", "version"), report.Info, "Tempo 2.8.0")
	want(t, find(t, rep, "tempo", "services"), report.Info, "2 with traces")
	want(t, find(t, rep, "tempo", "TraceQL metrics"), report.Info, "off")
}

func TestGrafanaProxyMode(t *testing.T) {
	e := newEnv(t)
	tokenFile := testutil.WriteFile(t, e.dir, "token", []byte("viewer"))
	g := &testutil.FakeGrafana{
		OrgID: 1,
		Datasources: []map[string]string{
			{"uid": "loki-uid", "name": "Loki", "type": "loki", "url": "http://loki:3100"},
			{"uid": "mimir-uid", "name": "Mimir", "type": "prometheus", "url": "https://metrics.example.com/prometheus"},
		},
		Proxied:     map[string]http.Handler{"loki-uid": &testutil.FakeLoki{Streams: lokiStreams()}},
		Permissions: map[string][]string{"annotations:read": {"annotations:type:organization"}},
	}
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Bearer: "viewer"}, g)
	rep := e.run(fmt.Sprintf(`
sources:
  grafana:
    url: %s
    http_config: { authorization: { credentials_file: %s }, tls_config: { ca_file: ca.crt } }
  loki: { grafana_datasource_uid: loki-uid }
  tempo: { grafana_datasource_uid: no-such-uid }
`, srv.URL, tokenFile))
	want(t, find(t, rep, "grafana", "api"), report.OK, "acting in org 1")
	want(t, find(t, rep, "grafana", "annotations"), report.Fail, "can't create annotations")
	want(t, find(t, rep, "loki", "api"), report.OK, "Loki API")
	want(t, find(t, rep, "tempo", "api"), report.Fail, "nothing at")

	// The token belongs to org 1; asking for org 2 is rejected.
	rep = e.run(fmt.Sprintf(`
sources:
  grafana:
    url: %s
    org_id: 2
    http_config: { authorization: { credentials_file: %s }, tls_config: { ca_file: ca.crt } }
`, srv.URL, tokenFile))
	want(t, find(t, rep, "grafana", "auth"), report.Fail, "does not belong to the requested organization")
}

func TestGrafanaDatasourceMatching(t *testing.T) {
	e := newEnv(t)
	tokenFile := testutil.WriteFile(t, e.dir, "token", []byte("viewer"))
	promSrv := testutil.NewServer(t, e.ca, testutil.ServerOptions{}, &testutil.FakeProm{})
	lokiSrv := testutil.NewServer(t, e.ca, testutil.ServerOptions{}, &testutil.FakeLoki{})
	g := &testutil.FakeGrafana{
		OrgID: 1,
		Datasources: []map[string]string{
			{"uid": "loki-uid", "name": "Loki", "type": "loki", "url": "http://loki:3100"},
			{"uid": "mimir-uid", "name": "Mimir", "type": "prometheus", "url": promSrv.URL + "/"},
		},
		Permissions: map[string][]string{"annotations:create": {"annotations:type:organization"}},
	}
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Bearer: "viewer"}, g)
	rep := e.run(fmt.Sprintf(`
sources:
  grafana:
    url: %s
    http_config: { authorization: { credentials_file: %s }, tls_config: { ca_file: ca.crt } }
  prometheus: { url: %s, http_config: { tls_config: { ca_file: ca.crt } } }
  loki: { url: %s, http_config: { tls_config: { ca_file: ca.crt } } }
`, srv.URL, tokenFile, promSrv.URL, lokiSrv.URL))
	var got []string
	for _, it := range rep.Sections[0].Capabilities {
		if it.Name == "datasource" {
			got = append(got, string(it.Status)+" "+it.Detail+" "+it.Hint)
		}
	}
	if len(got) != 2 || !strings.Contains(got[0], "loki: no loki datasource") || !strings.Contains(got[0], "candidates: loki-uid") ||
		!strings.Contains(got[1], "prometheus: mimir-uid (Mimir, matched by URL)") {
		t.Errorf("datasources = %q", got)
	}
	want(t, find(t, rep, "grafana", "annotations"), report.OK, "may create")
}

const amConfig = `
route:
  receiver: "null"
  group_by: ['...']
  routes:
    - matchers: ['severity=~"critical|high"']
      receiver: pager
      continue: true
    - matchers: ['severity=~"critical|warning|high|medium"']
      receiver: mail
receivers:
  - name: "null"
  - name: pager
    webhook_configs: [{ url: "http://pager.example/hook" }]
  - name: mail
    email_configs: [{ to: ops@example.com }]
`

func TestAlertmanagerRouting(t *testing.T) {
	e := newEnv(t)
	am := &testutil.FakeAlertmanager{Config: amConfig, Peers: 3}
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Prefix: "/alertmanager", BasicUser: "detective", BasicPassword: "s3cret"}, am)
	base := fmt.Sprintf(`
alertmanagers:
  - url: %s/alertmanager/
    http_config: { basic_auth: { username: detective, password_file: password }, tls_config: { ca_file: ca.crt } }
`, srv.URL)

	rep := e.run(base)
	routes := []string{}
	for _, it := range rep.Sections[0].Capabilities {
		if it.Name == "routing" {
			routes = append(routes, string(it.Status)+" "+it.Detail)
		}
	}
	wantRoutes := []string{
		`ok severity=critical → "pager" (webhook), "mail" (email)`,
		`ok severity=warning → "mail" (email)`,
		`info severity=info: not sent (below min_severity: warning)`,
		`info notify.shadow is on: nothing is sent until it's turned off`,
	}
	if strings.Join(routes, "\n") != strings.Join(wantRoutes, "\n") {
		t.Errorf("routes:\n%s\nwant:\n%s", strings.Join(routes, "\n"), strings.Join(wantRoutes, "\n"))
	}
	want(t, find(t, rep, "alertmanager[0]", "cluster"), report.Warn, "3 members and 1 are configured")

	// A vocabulary the tree doesn't route lands on the no-op root receiver.
	rep = e.run(base + "notify:\n  alertmanager:\n    min_severity: info\n    severity_labels: { info: P3 }\n")
	want(t, find(t, rep, "alertmanager[0]", "routing"), report.OK, "severity=critical")
	var p3 report.Item
	for _, it := range rep.Sections[0].Capabilities {
		if strings.Contains(it.Detail, "severity=P3") {
			p3 = it
		}
	}
	want(t, p3, report.Fail, `receiver "null" has no integrations`)
}

func TestLLMModels(t *testing.T) {
	e := newEnv(t)
	keyFile := testutil.WriteFile(t, e.dir, "key", []byte("sk-test"))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"example-model"},{"id":"example-org/example-classifier"}]}`)
	})
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Bearer: "sk-test"}, h)
	rep := e.run(fmt.Sprintf(`
llm:
  base_url: %s/api/v1
  api_key_file: %s
  model: example-model
  classify_model: missing-model
  http_config: { tls_config: { ca_file: ca.crt } }
`, srv.URL, keyFile))
	want(t, find(t, rep, "llm", "api"), report.OK, "offering 2 models")
	if got := rep.Sections[0].Capabilities; len(got) < 2 || got[0].Status != report.OK || got[1].Status != report.Fail {
		t.Errorf("model items = %+v", got)
	}
}

// TestWebUIAccess checks that a web UI behind Bearer auth, which browsers can't send, is a warning, and that the
// section isn't counted as a connection.
func TestWebUIAccess(t *testing.T) {
	for _, tc := range []struct {
		auth *config.ServerAuth
		want report.Status
	}{
		{nil, report.OK},
		{&config.ServerAuth{BearerTokenFile: "token"}, report.Warn},
	} {
		cfg := &config.Config{Server: config.Server{WebUI: true, Auth: tc.auth}}
		rep := check.New(cfg, clock.Real{}).Run(context.Background())
		if len(rep.Sections) != 1 || rep.Sections[0].Name != "web UI" || !rep.Sections[0].Uncounted || rep.Sections[0].Steps[0].Status != tc.want {
			t.Errorf("auth %+v: %+v, want one uncounted web UI section at %s", tc.auth, rep.Sections, tc.want)
		}
	}
	if rep := check.New(&config.Config{}, clock.Real{}).Run(context.Background()); len(rep.Sections) != 0 {
		t.Errorf("without the web UI: %+v, want no section", rep.Sections)
	}
}

// TestPushAccess checks that how push is protected is reported with the learned models on, in a section that isn't
// counted as a connection; and that there's no section with them off.
func TestPushAccess(t *testing.T) {
	for _, tc := range []struct {
		auth *config.ServerAuth
		want string
	}{
		{nil, "no auth of its own"},
		{&config.ServerAuth{BearerTokenFile: "token"}, "server.auth's credential"},
	} {
		cfg := &config.Config{Server: config.Server{Auth: tc.auth}, MetricML: config.MetricML{Enabled: true}}
		rep := check.New(cfg, clock.Real{}).Run(context.Background())
		if len(rep.Sections) != 1 || rep.Sections[0].Name != "push" || !rep.Sections[0].Uncounted ||
			rep.Sections[0].Steps[0].Status != report.OK || !strings.HasPrefix(rep.Sections[0].Steps[0].Detail, tc.want) {
			t.Errorf("auth %+v: %+v, want one uncounted push section, ok, %q…", tc.auth, rep.Sections, tc.want)
		}
	}
	if rep := check.New(&config.Config{}, clock.Real{}).Run(context.Background()); len(rep.Sections) != 0 {
		t.Errorf("without the learned models: %+v, want no section", rep.Sections)
	}
}

// TestSuppressRules checks that each suppression rule is reported, with a warning when it ends within a week or has
// ended, in a section that isn't counted as a connection.
func TestSuppressRules(t *testing.T) {
	cfg, err := config.Parse([]byte(`timezone: UTC
suppress:
  - { name: far, template: 1, action: quiet, until: 2026-12-31, reason: r }
  - { name: soon, template: 2, action: skip_triage, until: 2026-11-26, reason: r }
  - { name: over, template: 3, action: quiet, until: 2026-11-20, reason: r }
`), ".")
	if err != nil {
		t.Fatal(err)
	}
	rep := check.New(cfg, clock.NewManual(time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC))).Run(context.Background())
	if len(rep.Sections) != 1 || rep.Sections[0].Name != "suppression rules" || !rep.Sections[0].Uncounted {
		t.Fatalf("sections %+v, want one uncounted for the rules", rep.Sections)
	}
	var got []string
	for _, it := range rep.Sections[0].Steps {
		got = append(got, it.Name+" "+string(it.Status))
	}
	if want := []string{"far ok", "soon warn", "over warn"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("rules %v, want %v", got, want)
	}
}

// TestTracing checks the tracing endpoint with an empty export, through its auth.
func TestTracing(t *testing.T) {
	e := newEnv(t)
	var got []string
	otlpEndpoint := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" {
			http.NotFound(w, r)
			return
		}
		got = append(got, r.Header.Get("Content-Type"))
		w.Header().Set("Content-Type", "application/x-protobuf")
	})
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{BasicUser: "detective", BasicPassword: "s3cret"}, otlpEndpoint)
	auth := "{ tls_config: { ca_file: ca.crt }, basic_auth: { username: detective, password_file: password } }"
	rep := e.run(fmt.Sprintf("tracing:\n  endpoint: %s\n  http_config: %s\n", srv.URL, auth))
	want(t, find(t, rep, "tracing", "api"), report.OK, "took an empty export")
	want(t, find(t, rep, "tracing", "settings"), report.Info, "from the tracing section")
	if len(got) != 1 || got[0] != "application/x-protobuf" {
		t.Errorf("requests = %v", got)
	}
	rep = e.run(fmt.Sprintf("tracing:\n  endpoint: %s/otlp\n  http_config: %s\n", srv.URL, auth))
	want(t, find(t, rep, "tracing", "api"), report.Fail, "nothing at "+srv.URL+"/otlp/v1/traces")
}

// Links that open in another org name their datasources in links.datasource_uids, which check can't verify with
// the API's token; a source without one is warned about.
func TestGrafanaLinksOtherOrg(t *testing.T) {
	e := newEnv(t)
	tokenFile := testutil.WriteFile(t, e.dir, "token", []byte("viewer"))
	lokiSrv := testutil.NewServer(t, e.ca, testutil.ServerOptions{}, &testutil.FakeLoki{})
	g := &testutil.FakeGrafana{
		OrgID:       1,
		Datasources: []map[string]string{{"uid": "loki-uid", "name": "Loki", "type": "loki", "url": lokiSrv.URL}},
		Permissions: map[string][]string{"annotations:create": {"annotations:type:organization"}},
	}
	srv := testutil.NewServer(t, e.ca, testutil.ServerOptions{Bearer: "viewer"}, g)
	rep := e.run(fmt.Sprintf(`
sources:
  grafana:
    url: %s
    http_config: { authorization: { credentials_file: %s }, tls_config: { ca_file: ca.crt } }
    links: { url: https://grafana.example.com, org_id: 2, datasource_uids: { tempo: traces-uid } }
  loki: { url: %s, http_config: { tls_config: { ca_file: ca.crt } } }
`, srv.URL, tokenFile, lokiSrv.URL))
	want(t, find(t, rep, "grafana", "links"), report.Info, "open in https://grafana.example.com, org 2")
	var got []string
	for _, it := range rep.Sections[0].Capabilities {
		if it.Name == "datasource" {
			got = append(got, string(it.Status)+" "+it.Detail+" "+it.Hint)
		}
	}
	if len(got) != 2 || !strings.Contains(got[0], "loki: no datasource for links in org 2 set sources.grafana.links.datasource_uids.loki") ||
		!strings.Contains(got[1], "tempo: traces-uid (from links.datasource_uids, in org 2; not checked") {
		t.Errorf("datasources = %q", got)
	}
}

// TestStore checks the store's database step by step: TLS, the database, the server's version, whether Detective's
// tables are there or can be, and whether a Detective runs on it. It changes nothing.
func TestStore(t *testing.T) {
	e := newEnv(t)
	sc := pgtest.Store(t)
	cfg := fmt.Sprintf("store: { url: %q }\n", sc.URL)
	rep := e.run(cfg)
	want(t, find(t, rep, "store", "database"), report.OK, " as ")
	want(t, find(t, rep, "store", "version"), report.OK, "PostgreSQL ")
	want(t, find(t, rep, "store", "tables"), report.OK, "none yet: Detective creates them in schema public when it starts")
	want(t, find(t, rep, "store", "runner"), report.Info, "no Detective runs on it")

	st, err := store.Open(t.Context(), sc, "run")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if holder, err := st.Lock(t.Context()); err != nil || holder != "" {
		t.Fatalf("lock: %q, %v", holder, err)
	}
	rep = e.run(cfg)
	want(t, find(t, rep, "store", "tables"), report.OK, " in public, current")
	want(t, find(t, rep, "store", "runner"), report.Info, " run runs on it")

	rep = e.run(fmt.Sprintf("store: { url: %q }\n", pgtest.WithDatabase(sc.URL, "no_such_database")))
	want(t, find(t, rep, "store", "database"), report.Fail, "create the database")

	rep = e.run(fmt.Sprintf("store: { url: %q }\n", "host="+t.TempDir()+" user=detective dbname=detective"))
	want(t, find(t, rep, "store", "tcp"), report.Fail, "can't connect to ")
}

// TestAlertsWebhook: with alerts on, an uncounted section says how the webhook is protected, and when the store last
// heard of an alert from it.
func TestAlertsWebhook(t *testing.T) {
	e := newEnv(t)
	sc := pgtest.Store(t)
	cfg := fmt.Sprintf("store: { url: %q }\nalerts: { enabled: true }\nserver: { alerts_auth: { bearer_token_file: token } }\n", sc.URL)
	rep := e.run(cfg)
	want(t, find(t, rep, "alerts", "access"), report.OK, "server.alerts_auth's credential, which can only send alerts")
	want(t, find(t, rep, "alerts", "received"), report.Info, "no alert yet")

	st, err := store.Open(t.Context(), sc, "run")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	heard := time.Now().Add(-90 * time.Minute)
	a := alerts.Alert{
		Fingerprint: "f", Labels: map[string]string{"alertname": "A"}, Annotations: map[string]string{}, StartsAt: heard,
		Received: heard, LastSeen: heard,
	}
	if err := st.SaveAlerts(t.Context(), []alerts.Alert{a}); err != nil {
		t.Fatal(err)
	}
	rep = e.run(cfg)
	want(t, find(t, rep, "alerts", "received"), report.Info, "last heard of 1h30m0s ago")
	for _, s := range rep.Sections {
		if s.Name == "alerts" && !s.Uncounted {
			t.Error("the alerts section is counted as a connection")
		}
	}
	rep = e.run("alerts: { enabled: true }\n")
	want(t, find(t, rep, "alerts", "received"), report.Info, "unknown: the store couldn't be read")
	want(t, find(t, rep, "alerts", "access"), report.OK, "no auth of its own")
}
