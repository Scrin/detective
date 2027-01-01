package config_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Scrin/detective/internal/config"
)

const full = `
timezone: Europe/Helsinki
store: { url: postgres://detective@db.example.com/detective, password_file: secrets/postgres_password }
sources:
  loki:
    url: https://logs.example.com
    http_config:
      tls_config: { cert_file: secrets/loki.crt, key_file: secrets/loki.key }
  prometheus:
    url: https://metrics.example.com/prometheus
    http_config:
      basic_auth: { username: detective, password_file: /run/secrets/metrics_password }
  tempo:
    grafana_datasource_uid: tempo-uid
  grafana:
    url: https://grafana.example.com
    http_config: { authorization: { credentials_file: grafana_token } }
    annotations_http_config: { authorization: { credentials_file: grafana_annotations_token } }
    datasource_uids: { loki: loki-uid }
alertmanagers:
  - url: https://am1.example.com/alertmanager/
    http_config: &am { basic_auth: { username: detective, password_file: am_password } }
  - url: https://am2.example.com/alertmanager/
    http_config: *am
entities:
  preset: compose
  partition_labels: [availability_zone]
  sources:
    loki: { workload: [container_name, unit] }
llm:
  base_url: https://inference.example.com/api/v1
  api_key_file: llm_key
  model: big
  classify_model: small
  features: { tools: native, response_format: json_schema }
  extra_body: { chat_template_kwargs: { enable_thinking: false } }
notify:
  alertmanager:
    severity_labels: { critical: P1 }
    extra_labels: { team: ops }
`

func TestParseFull(t *testing.T) {
	cfg, err := config.Parse([]byte(full), "/etc/detective")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Location.String() != "Europe/Helsinki" {
		t.Errorf("location = %s", cfg.Location)
	}
	loki := cfg.Sources.Loki
	if got := loki.HTTPConfig.TLSConfig.CertFile; got != filepath.FromSlash("/etc/detective/secrets/loki.crt") {
		t.Errorf("relative cert_file resolved to %s", got)
	}
	if !loki.HTTPConfig.FollowRedirects || !loki.HTTPConfig.EnableHTTP2 || time.Duration(loki.Timeout) != config.DefaultSourceTimeout {
		t.Errorf("source defaults not applied: %+v", loki)
	}
	if got := cfg.Sources.Prometheus.HTTPConfig.BasicAuth.PasswordFile; got != "/run/secrets/metrics_password" {
		t.Errorf("absolute password_file changed to %s", got)
	}
	if st := cfg.Store; st.PasswordFile != filepath.FromSlash("/etc/detective/secrets/postgres_password") || st.MaxConnections != config.DefaultMaxConnections {
		t.Errorf("store = %+v, want the password file resolved and the default connections", st)
	}
	if !cfg.Sources.Tempo.ViaGrafana() || cfg.Sources.Grafana.OrgID != 1 {
		t.Errorf("tempo via grafana = %v, org = %d", cfg.Sources.Tempo.ViaGrafana(), cfg.Sources.Grafana.OrgID)
	}
	if g := cfg.Sources.Grafana; g.LinksURL() != "https://grafana.example.com" || g.LinksOrgID() != 1 || g.LinksDatasourceUID("loki") != "" {
		t.Errorf("links default to the API's Grafana: %s, org %d", g.LinksURL(), g.LinksOrgID())
	}
	if got := cfg.Alertmanagers[1].HTTPConfig.BasicAuth.PasswordFile; got != "/etc/detective/am_password" {
		t.Errorf("YAML alias password_file = %s", got)
	}
	l := cfg.LLM
	if l.HTTPConfig.Authorization == nil || l.HTTPConfig.Authorization.CredentialsFile != "/etc/detective/llm_key" || l.HTTPConfig.Authorization.Type != "Bearer" {
		t.Errorf("api_key_file not turned into a Bearer credential: %+v", l.HTTPConfig.Authorization)
	}
	if l.RequestsPerMinute != config.DefaultRequestsPerMinute || len(l.Models()) != 2 {
		t.Errorf("llm = %+v", l)
	}
	n := cfg.Notify
	if !n.Shadow || n.Alertmanager.MinSeverity != config.SeverityWarning || n.Alertmanager.MaxPerDay != 5 ||
		time.Duration(n.Alertmanager.RejudgeAfter) != 24*time.Hour {
		t.Errorf("notify defaults = %+v", n)
	}
	if n.Alertmanager.SeverityLabel(config.SeverityCritical) != "P1" || n.Alertmanager.SeverityLabel(config.SeverityWarning) != "warning" {
		t.Error("severity_labels not applied")
	}
}

func TestValidateTwice(t *testing.T) {
	cfg, err := config.Parse([]byte(full), "/etc/detective")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("second Validate: %v", err)
	}
}

func TestParseEmpty(t *testing.T) {
	cfg, err := config.Parse(nil, ".")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Timezone != "UTC" || !cfg.Notify.Shadow || cfg.Detect.OrdinaryBursts != config.OrdinaryOff {
		t.Errorf("defaults = %+v", cfg)
	}
	// off without quotes is the word, not YAML's false.
	for _, mode := range []string{config.OrdinaryOff, config.OrdinaryMark} {
		cfg, err := config.Parse([]byte("detect: { ordinary_bursts: "+mode+" }\n"), ".")
		if err != nil || cfg.Detect.OrdinaryBursts != mode {
			t.Errorf("ordinary_bursts %s: %v", mode, err)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"unknown field", "sources:\n  loki:\n    url: https://x\n    urll: y\n", "field urll not found"},
		{"unknown field in http_config", "sources:\n  loki:\n    url: https://x\n    http_config: { basic_auth: { user: x } }\n", "field user not found"},
		{"both url and uid", "sources:\n  grafana: { url: https://g }\n  loki: { url: https://x, grafana_datasource_uid: u }\n", "not both"},
		{"proxy without grafana", "sources:\n  loki: { grafana_datasource_uid: u }\n", "needs sources.grafana"},
		{"credentials in url", "sources:\n  loki: { url: 'https://user:pw@x' }\n", "put credentials in http_config"},
		{"bad scheme", "alertmanagers:\n  - url: ftp://x\n", "scheme must be http or https"},
		{"bad timezone", "timezone: Mars/Olympus\n", "timezone"},
		{"bad preset", "entities: { preset: nomad }\n", `unknown "nomad"`},
		{"bad severity", "notify: { alertmanager: { min_severity: high } }\n", `unknown severity "high"`},
		{"reserved extra label", "notify: { alertmanager: { extra_labels: { severity: x } } }\n", "set by Detective"},
		{"rechecks too often", "notify: { alertmanager: { rejudge_after: 10m } }\n", "rejudge_after: 10m is under an hour"},
		{"api key twice", "llm: { base_url: https://x, model: m, api_key_file: k, http_config: { authorization: { credentials: y } } }\n", "not both"},
		{"bad tools", "llm: { base_url: https://x, model: m, features: { tools: maybe } }\n", "features.tools"},
		{"llm without model", "llm: { base_url: https://x }\n", "model is required"},
		{"a negative price", "llm: { base_url: https://x, model: m, prices: { m: { input: 0.1, cached_input: -1, output: 0.4 } } }\n", "prices.m: a price must not be negative"},
		{"a price's unknown field", "llm: { base_url: https://x, model: m, prices: { m: { inputs: 0.1 } } }\n", "field inputs not found"},
		{"bad datasource key", "sources:\n  grafana: { url: https://g, datasource_uids: { mimir: x } }\n", `unknown source "mimir"`},
		{"bad links datasource key", "sources:\n  grafana: { url: https://g, links: { datasource_uids: { mimir: x } } }\n", `links.datasource_uids: unknown source "mimir"`},
		{"empty links datasource", "sources:\n  grafana: { url: https://g, links: { datasource_uids: { loki: '' } } }\n", "loki: the UID is empty"},
		{"bad links url", "sources:\n  grafana: { url: https://g, links: { url: grafana.example.com } }\n", "links.url"},
		{"external url without the ui", "server: { external_url: https://detective.example.com }\n", "need web_ui: true"},
		{"external url with a path", "server: { web_ui: true, external_url: https://example.com/detective }\n", "give no path"},
		{"external url without a scheme", "server: { web_ui: true, external_url: detective.example.com }\n", "external_url"},
		{"allowed host with a scheme", "server: { allowed_hosts: ['https://detective.example.com'] }\n", "allowed_hosts: \"https://detective.example.com\": want a host name"},
		{"allowed host with a port", "server: { allowed_hosts: [detective.example.com, 'detective.example.com:8080'] }\n", "without a scheme or port"},
		{"allowed host empty", "server: { allowed_hosts: [''] }\n", "allowed_hosts"},
		{"push credential of neither kind", "sources: { prometheus: { url: https://p } }\nmetricml: { enabled: true }\nserver: { push_auth: {} }\n", "push_auth: set either basic_auth or bearer_token_file"},
		{"push credential without a password", "sources: { prometheus: { url: https://p } }\nmetricml: { enabled: true }\nserver: { push_auth: { basic_auth: { username: prometheus } } }\n", "push_auth.basic_auth: username and password_file are both required"},
		{"push credential without the learned models", "server: { push_auth: { bearer_token_file: push } }\n", "server.push_auth: only pushes to the learned models take it"},
		{"match-all scope", "sources: { loki: { url: https://l } }\nscopes: [{ name: all, logs: '{job=~\".*\"}' }]\n", "would match every stream"},
		{"match-all scope with a filter", "sources: { loki: { url: https://l } }\nscopes: [{ name: all, logs: '{job=~\".+\"} |= \"error\"' }]\n", "would match every stream"},
		{"scope with a parser", "sources: { loki: { url: https://l } }\nscopes: [{ name: shop, logs: '{app=\"shop\"} | json | level=\"error\"' }]\n", "isn't only filters"},
		{"scope that isn't a selector", "sources: { loki: { url: https://l } }\nscopes: [{ name: shop, logs: 'app=\"shop\"' }]\n", "isn't a stream selector"},
		{"scope without loki", "scopes: [{ name: shop, logs: '{namespace=\"shop\"}' }]\n", "need sources.loki"},
		{"mask pattern matching nothing", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { user: 'x*' } }]\n", "matches empty text"},
		{"bad mask pattern", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { user: '(' } }]\n", "mask_patterns.user"},
		{"mask pattern named ip", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { ip: 'x+' } }]\n", "not ip, email or url"},
		{"mask pattern named url", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { url: 'x+' } }]\n", "not ip, email or url"},
		{"unknown mask", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask: [phone] }]\n", "want ip, email or url"},
		{"unknown redact mask", "redact: { mask: [phone] }\n", `redact: mask: unknown "phone"`},
		{"redact pattern matching nothing", "redact: { mask_patterns: { user: 'x*' } }\n", "redact: mask_patterns.user"},
		{"signal with both queries", "custom_signals: [{ name: x, promql: up, logql: 'rate({a=\"b\"}[1m])' }]\n", "either promql or logql"},
		{"unknown detector", "custom_signals: [{ name: x, promql: up, detectors: [magic] }]\n", `unknown "magic"`},
		{"too many connections", "store: { url: postgres://db.example.com/detective, max_connections: 500 }\n", "store: max_connections: 500 is out of range"},
		{"no connections", "store: { url: postgres://db.example.com/detective, max_connections: 0 }\n", "store: max_connections: 0 is out of range"},
		{"password without a url", "store: { password_file: pw }\n", "password_file is set without url"},
		{"a rule without an end", "suppress: [{ name: x, template: 1, action: quiet, reason: r }]\n", "x: until is required"},
		{"a rule without a reason", "suppress: [{ name: x, template: 1, action: quiet, until: 2026-12-31 }]\n", "x: reason is required"},
		{"a rule with both matches", "suppress: [{ name: x, template: 1, signal: { name: cpu }, action: quiet, until: 2026-12-31, reason: r }]\n", "x: give template or signal, not both"},
		{"a rule with neither", "suppress: [{ name: x, action: quiet, until: 2026-12-31, reason: r }]\n", "x: give template"},
		{"a rule of a whole detector anywhere", "suppress: [{ name: x, signal: { detector: metricml }, action: quiet, until: 2026-12-31, reason: r }]\n", "would hold back everything"},
		{"a rule's unknown action", "suppress: [{ name: x, template: 1, action: mute, until: 2026-12-31, reason: r }]\n", `x: action "mute"`},
		{"a rule's bad end", "suppress: [{ name: x, template: 1, action: quiet, until: soon, reason: r }]\n", `x: until "soon"`},
		{"a rule's bad regexp", "suppress: [{ name: x, template: 1, entity: { host: '=~(' }, action: quiet, until: 2026-12-31, reason: r }]\n", "x: entity.host"},
		{"two rules of one name", "suppress: [{ name: x, template: 1, action: quiet, until: 2026-12-31, reason: r }, { name: x, template: 2, action: quiet, until: 2026-12-31, reason: r }]\n", "x: the name is used twice"},
		{"intervals kept too briefly", "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true, keep_intervals: 1h }\n", "keep_intervals is 1h: keep at least 6h"},
		{"series forgotten in an outage", "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true, forget_after: 30m }\n", "forget_after is 30m: give at least 1h"},
		{"no failover", "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true, push: { failover: 0s } }\n", "push.failover must be positive"},
		{"selectors, gone", "metricml: { enabled: true, selectors: ['{job=\"node\"}'] }\n", "metricml.selectors is gone: the learned models take every series pushed"},
		{"warm_start, gone", "metricml: { enabled: true, warm_start: 54h }\n", "metricml.warm_start is gone: a start reads no history"},
		{"backfill without a rate", "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true, backfill_rate: 0 }\n", "backfill_rate must be positive"},
		{"backfill without a query rate", "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true, backfill_query_rate: 0 }\n", "backfill_query_rate must be positive"},
		{"a label to mask that isn't one", "sources: { prometheus: { url: https://m } }\nredact: { mask_labels: [{ label: friendly_name, jobs: [home] }, { label: 'friendly name' }] }\n", `mask_labels[1].label: "friendly name" isn't a label that can be masked`},
		{"a label to mask in an empty job", "sources: { prometheus: { url: https://m } }\nredact: { mask_labels: [{ label: name, jobs: [''] }] }\n", `mask_labels[0].jobs: an empty job`},
		{"join_only not a regular expression", "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true, join_only: ['go_(gc'] }\n", "join_only \"go_(gc\" isn't a regular expression"},
		{"trace errors lasting no time", "sources: { tempo: { url: https://t } }\ndetect: { traces: { open: { enabled: true, sustained_for: 10s } } }\n", "traces.open.sustained_for: must be at least 1m"},
		{"trace errors lasting in no minutes", "sources: { tempo: { url: https://t } }\ndetect: { traces: { open: { min_minutes: 0 } } }\n", "traces.open.min_minutes: must be at least 1"},
		{"an unknown way with ordinary bursts", "detect: { ordinary_bursts: hold }\n", `ordinary_bursts: must be off or mark, not "hold"`},
		{"a negative cap of trace errors", "sources: { tempo: { url: https://t } }\ndetect: { traces: { open: { max_per_day: -1 } } }\n", "traces.open.max_per_day: must not be negative"},
		{"push.enabled, gone", "metricml: { enabled: true, push: { enabled: true } }\n", "metricml.push.enabled is gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.yaml), ".")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The learned models' intervals stay 7 days, and their silent series a day, unless the configuration says
// otherwise; 0 keeps them for good.
func TestMetricMLKeepIntervals(t *testing.T) {
	const base = "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true%s }\n"
	for _, tc := range []struct {
		extra        string
		keep, forget time.Duration
	}{
		{"", 7 * 24 * time.Hour, 24 * time.Hour},
		{", keep_intervals: 30d, forget_after: 3d", 30 * 24 * time.Hour, 72 * time.Hour},
		{", keep_intervals: 0s, forget_after: 0s", 0, 0},
	} {
		cfg, err := config.Parse([]byte(fmt.Sprintf(base, tc.extra)), ".")
		if err != nil {
			t.Fatalf("%q: %v", tc.extra, err)
		}
		if got := time.Duration(cfg.MetricML.KeepIntervals); got != tc.keep {
			t.Errorf("%q: keep_intervals %v, want %v", tc.extra, got, tc.keep)
		}
		if got := time.Duration(cfg.MetricML.ForgetAfter); got != tc.forget {
			t.Errorf("%q: forget_after %v, want %v", tc.extra, got, tc.forget)
		}
	}
}

// The Go runtime's internals only join by default; join_only replaces the list, and an empty one lets every family
// open candidates.
func TestMetricMLJoinOnly(t *testing.T) {
	const base = "sources: { prometheus: { url: https://m } }\nmetricml: { enabled: true%s }\n"
	for _, tc := range []struct {
		extra string
		want  []string
	}{
		{"", []string{"go_gc_.*", "go_memstats_.*", "go_sched_.*"}},
		{", join_only: [jvm_gc_.*]", []string{"jvm_gc_.*"}},
		{", join_only: []", []string{}},
	} {
		cfg, err := config.Parse([]byte(fmt.Sprintf(base, tc.extra)), ".")
		if err != nil {
			t.Fatalf("%q: %v", tc.extra, err)
		}
		if got := cfg.MetricML.JoinOnly; !slices.Equal(got, tc.want) {
			t.Errorf("%q: join_only %q, want %q", tc.extra, got, tc.want)
		}
	}
}

func TestSeverity(t *testing.T) {
	if !config.SeverityCritical.AtLeast(config.SeverityWarning) || config.SeverityInfo.AtLeast(config.SeverityWarning) {
		t.Error("severity order is wrong")
	}
}

func TestExampleConfig(t *testing.T) {
	cfg, err := config.Load("../../deploy/detective.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources.Loki.HTTPConfig.TLSConfig.CertFile != "/run/secrets/loki-client.crt" || len(cfg.Alertmanagers) != 2 {
		t.Errorf("example config = %+v", cfg)
	}
	// The development stack's config, which compose.yaml and CI's integration and image jobs run.
	dev, err := config.Load("../../deploy/dev/detective.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Store.URL == "" || dev.Sources.Loki == nil {
		t.Errorf("dev config = %+v", dev)
	}
}

// The shipped alert rules for Detective itself are well-formed: a group of named rules, each with an expression
// and a severity.
func TestShippedRules(t *testing.T) {
	b, err := os.ReadFile("../../deploy/prometheus/detective-rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Groups []struct {
			Name  string `yaml:"name"`
			Rules []struct {
				Alert  string            `yaml:"alert"`
				Expr   string            `yaml:"expr"`
				Labels map[string]string `yaml:"labels"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Groups) != 1 || len(f.Groups[0].Rules) < 3 {
		t.Fatalf("groups = %+v", f.Groups)
	}
	ref, err := os.ReadFile("../../docs/technical/metrics.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range f.Groups[0].Rules {
		if r.Alert == "" || r.Expr == "" || r.Labels["severity"] == "" {
			t.Errorf("rule %+v lacks a name, expression or severity", r)
		}
		// A rule on a metric that doesn't exist never fires.
		for _, m := range regexp.MustCompile(`detective_[a-z_]+`).FindAllString(r.Expr, -1) {
			m = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(m, "_bucket"), "_sum"), "_count")
			if !strings.Contains(string(ref), "| `"+m+"` |") {
				t.Errorf("rule %s uses %s, which docs/technical/metrics.md doesn't describe", r.Alert, m)
			}
		}
	}
}

// The shipped dashboard reads only Detective's metrics, through its datasource variable: no fixed datasource, and
// no logs or traces.
func TestShippedDashboard(t *testing.T) {
	b, err := os.ReadFile("../../deploy/grafana/detective.json")
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		UID    string `json:"uid"`
		Panels []struct {
			Title      string `json:"title"`
			Type       string `json:"type"`
			Datasource *struct {
				Type, UID string
			} `json:"datasource"`
			Targets []struct {
				Datasource struct{ Type, UID string } `json:"datasource"`
				Expr       string                     `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	queries := 0
	for _, p := range d.Panels {
		if p.Type == "row" {
			continue
		}
		if p.Datasource == nil || p.Datasource.Type != "prometheus" || p.Datasource.UID != "${datasource}" {
			t.Errorf("panel %q: datasource %+v, want the prometheus ${datasource} variable", p.Title, p.Datasource)
		}
		for _, q := range p.Targets {
			queries++
			if q.Datasource.UID != "${datasource}" || !strings.Contains(q.Expr, `job="$job"`) {
				t.Errorf("panel %q: query %q must use ${datasource} and select $job", p.Title, q.Expr)
			}
		}
	}
	if d.UID != "detective" || queries < 30 {
		t.Errorf("uid %q, %d queries", d.UID, queries)
	}
}

func TestWebUIAccess(t *testing.T) {
	basic := &config.ServerAuth{BasicAuth: &config.ServerBasicAuth{Username: "ops", PasswordFile: "pw"}}
	certs := &config.ServerTLS{CertFile: "c", KeyFile: "k", ClientCAFile: "ca"}
	for _, tc := range []struct {
		server config.Server
		want   string
		ok     bool
	}{
		{config.Server{}, "no auth of its own", true},
		{config.Server{Auth: basic}, "Basic auth", true},
		{config.Server{TLS: certs}, "client certificates", true},
		{config.Server{Auth: basic, TLS: certs}, "client certificates and Basic auth", true},
		{config.Server{Auth: &config.ServerAuth{BearerTokenFile: "token"}}, "Bearer auth, which browsers can't send", false},
	} {
		how, ok := tc.server.WebUIAccess()
		if !strings.HasPrefix(how, tc.want) || ok != tc.ok {
			t.Errorf("%+v: %q, %t; want %q…, %t", tc.server, how, ok, tc.want, tc.ok)
		}
	}
}

// TestPushAccess: push is protected by server.push_auth, server.auth or client certificates, and open without any.
func TestPushAccess(t *testing.T) {
	bearer := &config.ServerAuth{BearerTokenFile: "token"}
	certs := &config.ServerTLS{CertFile: "c", KeyFile: "k", ClientCAFile: "ca"}
	for _, tc := range []struct {
		server config.Server
		want   string
	}{
		{config.Server{}, "no auth of its own"},
		{config.Server{TLS: &config.ServerTLS{CertFile: "c", KeyFile: "k"}}, "no auth of its own"},
		{config.Server{Auth: bearer}, "server.auth's credential"},
		{config.Server{TLS: certs}, "client certificates"},
		{config.Server{Auth: bearer, TLS: certs}, "client certificates and server.auth's credential"},
		{config.Server{Auth: bearer, PushAuth: bearer}, "server.push_auth's credential, which can only push"},
		{config.Server{PushAuth: bearer}, "server.push_auth's credential"},
		{config.Server{PushAuth: bearer, TLS: certs}, "client certificates and server.push_auth's credential"},
	} {
		if how := tc.server.PushAccess(); !strings.HasPrefix(how, tc.want) {
			t.Errorf("%+v: %q, want %q…", tc.server, how, tc.want)
		}
	}
}

// TestPushAuthPaths: push_auth's files are relative to the configuration's directory, as auth's are.
func TestPushAuthPaths(t *testing.T) {
	cfg, err := config.Parse([]byte(`sources: { prometheus: { url: https://p } }
metricml: { enabled: true }
server:
  auth: { bearer_token_file: secrets/token }
  push_auth: { basic_auth: { username: prometheus, password_file: secrets/push } }
`), "/etc/detective")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Server.PushAuth.BasicAuth.PasswordFile; got != filepath.FromSlash("/etc/detective/secrets/push") {
		t.Errorf("relative push_auth password_file resolved to %s", got)
	}
	if got := cfg.Server.Auth.BearerTokenFile; got != filepath.FromSlash("/etc/detective/secrets/token") {
		t.Errorf("relative auth bearer_token_file resolved to %s", got)
	}
}

func TestLog(t *testing.T) {
	cfg, err := config.Parse([]byte("log: { level: notice, components: { llm: debug } }\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	levels, _ := cfg.Log.Levels()
	if name, comps := levels.Names(); name != "notice" || comps["llm"] != "debug" || cfg.Log.Format != "json" || time.Duration(cfg.Log.SummaryEvery) != time.Hour {
		t.Errorf("log = %+v", cfg.Log)
	}
	for _, bad := range []string{
		"log: { level: verbose }",
		"log: { components: { nope: debug } }",
		"log: { format: xml }",
	} {
		if _, err := config.Parse([]byte(bad+"\n"), t.TempDir()); err == nil || !strings.Contains(err.Error(), "log:") {
			t.Errorf("%s: %v, want a log: error", bad, err)
		}
	}
}

func TestTracing(t *testing.T) {
	cfg, err := config.Parse([]byte(`
tracing:
  endpoint: https://otlp.example.com
  http_config: { basic_auth: { username: detective, password_file: otlp_password } }
  resource_attributes: { host.name: host1.example.com }
  evaluation_sampling: 0.1
`), "/etc/detective")
	if err != nil {
		t.Fatal(err)
	}
	tr := cfg.Tracing
	if tr.Sampling != 1 || tr.EvaluationSampling != 0.1 || !tr.Propagate || tr.CaptureLLMContent || time.Duration(tr.Timeout) != config.DefaultTracingTimeout {
		t.Errorf("tracing defaults = %+v", tr)
	}
	if got := tr.HTTPConfig.BasicAuth.PasswordFile; got != filepath.FromSlash("/etc/detective/otlp_password") {
		t.Errorf("relative password_file resolved to %s", got)
	}
	if !tr.HTTPConfig.FollowRedirects {
		t.Error("http_config defaults not applied")
	}
	if empty, _ := config.Parse(nil, "."); empty.Tracing != nil {
		t.Error("tracing is on without a tracing section")
	}
	for _, tc := range []struct{ yaml, want string }{
		{"tracing: { sampling: 1 }", "tracing: endpoint: url is required"},
		{"tracing: { endpoint: 'grpc://otlp:4317' }", "scheme must be http or https"},
		{"tracing: { endpoint: https://otlp, sampling: 2 }", "sampling: 2 isn't a share from 0 to 1"},
		{"tracing: { endpoint: https://otlp, evaluation_sampling: -1 }", "evaluation_sampling: -1 isn't a share"},
		{"tracing: { endpoint: https://otlp, timeout: 0s }", "timeout must be positive"},
		{"tracing: { endpoint: https://otlp, protocol: grpc }", "field protocol not found"},
	} {
		if _, err := config.Parse([]byte(tc.yaml+"\n"), "."); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.yaml, err, tc.want)
		}
	}
}

func TestGrafanaLinks(t *testing.T) {
	cfg, err := config.Parse([]byte(`
sources:
  grafana:
    url: http://grafana:3000
    org_id: 1
    links: { url: https://grafana.example.com, org_id: 2, datasource_uids: { tempo: tempo-uid } }
`), ".")
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Sources.Grafana
	if g.LinksURL() != "https://grafana.example.com" || g.LinksOrgID() != 2 || g.LinksDatasourceUID("tempo") != "tempo-uid" {
		t.Errorf("links = %s, org %d, tempo %q", g.LinksURL(), g.LinksOrgID(), g.LinksDatasourceUID("tempo"))
	}
}

func TestScopeFilters(t *testing.T) {
	for logs, filtered := range map[string]bool{
		`{app="shop"}`:                                                                  false,
		` {app="shop", path="/a}b"} `:                                                   false,
		"{app=`shop`} |~ `(?i)\\b(error|fatal)\\b`":                                     true,
		`{app="shop"} |= "error" or "fatal" != "GET /health"`:                           true,
		`{app="shop"} | decolorize`:                                                     false,
		`{app="shop"} | decolorize |~ "\\berror\\b"`:                                    true,
		`{app="shop"} | detected_level=~"error|critical"`:                               true,
		`{app="shop"} | detected_level="error" or detected_level="fatal" |= "x | json"`: true,
	} {
		y, err := yaml.Marshal(map[string]any{
			"sources": map[string]any{"loki": map[string]any{"url": "https://l"}},
			"scopes":  []any{map[string]any{"name": "shop", "logs": logs}},
		})
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Parse(y, ".")
		if err != nil {
			t.Errorf("%s: %v", logs, err)
			continue
		}
		if got := cfg.Scopes[0].Filtered(); got != filtered {
			t.Errorf("%s: filtered = %v, want %v", logs, got, filtered)
		}
	}
}

func TestScopeMasks(t *testing.T) {
	cfg, err := config.Parse([]byte("sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask: [ip, email, url] }]\n"), ".")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Scopes[0].Mask; len(got) != 3 || got[2] != "url" {
		t.Errorf("mask = %q", got)
	}
	cfg, err = config.Parse([]byte("redact: { mask: [ip, email], mask_patterns: { ticket: 'TCK-[0-9]+' } }\n"), ".")
	if err != nil {
		t.Fatal(err)
	}
	if r := cfg.Redact; len(r.Mask) != 2 || r.MaskPatterns["ticket"] != "TCK-[0-9]+" {
		t.Errorf("redact = %+v", r)
	}
}

func TestLoadVariants(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "variants.yaml")
	if err := os.WriteFile(path, []byte(`
variants:
  - name: current
  - model: smaller-model
    prompt: prompts/candidate.md
  - name: elsewhere
    llm: { base_url: https://llm.example.com/v1, model: big, api_key_file: keys/other, features: { tools: native, response_format: json_schema } }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	base := &config.LLM{BaseURL: "https://inference.example.com/v1", Model: "main-model"}
	vs, err := config.LoadVariants(path, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 3 || vs[0].Name != "current" || vs[0].LLM.Model != "main-model" || vs[1].Name != "smaller-model" ||
		vs[1].LLM.BaseURL != base.BaseURL || vs[1].Prompt != filepath.Join(dir, "prompts/candidate.md") {
		t.Fatalf("variants = %+v", vs)
	}
	if l := vs[2].LLM; l.BaseURL != "https://llm.example.com/v1" || l.HTTPConfig.Authorization == nil ||
		l.HTTPConfig.Authorization.CredentialsFile != filepath.Join(dir, "keys/other") || l.MaxToolRounds != config.DefaultMaxToolRounds {
		t.Errorf("a variant's own llm: %+v", l)
	}
	if base.Model != "main-model" {
		t.Error("a variant changed the config's llm")
	}
	for _, bad := range []string{
		"variants: []\n", "variants: [{ name: a }, { name: a }]\n", "variants: [{ temperature: 0.2 }]\n",
		"variants: [{ model: x, llm: { base_url: https://x, model: y } }]\n",
	} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.LoadVariants(path, base); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
