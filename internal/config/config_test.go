package config_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
)

const full = `
timezone: Europe/Helsinki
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
	if !cfg.Sources.Tempo.ViaGrafana() || cfg.Sources.Grafana.OrgID != 1 {
		t.Errorf("tempo via grafana = %v, org = %d", cfg.Sources.Tempo.ViaGrafana(), cfg.Sources.Grafana.OrgID)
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
	if !n.Shadow || n.Alertmanager.MinSeverity != config.SeverityWarning || n.Alertmanager.MaxPerDay != 5 {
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
	if cfg.Timezone != "UTC" || !cfg.Notify.Shadow {
		t.Errorf("defaults = %+v", cfg)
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
		{"api key twice", "llm: { base_url: https://x, model: m, api_key_file: k, http_config: { authorization: { credentials: y } } }\n", "not both"},
		{"bad tools", "llm: { base_url: https://x, model: m, features: { tools: maybe } }\n", "features.tools"},
		{"llm without model", "llm: { base_url: https://x }\n", "model is required"},
		{"bad datasource key", "sources:\n  grafana: { url: https://g, datasource_uids: { mimir: x } }\n", `unknown source "mimir"`},
		{"match-all scope", "sources: { loki: { url: https://l } }\nscopes: [{ name: all, logs: '{job=~\".*\"}' }]\n", "would match every stream"},
		{"scope without loki", "scopes: [{ name: shop, logs: '{namespace=\"shop\"}' }]\n", "need sources.loki"},
		{"mask pattern matching nothing", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { user: 'x*' } }]\n", "matches empty text"},
		{"bad mask pattern", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { user: '(' } }]\n", "mask_patterns.user"},
		{"mask pattern named ip", "sources: { loki: { url: https://l } }\nscopes: [{ name: chat, logs: '{app=\"chat\"}', mask_patterns: { ip: 'x+' } }]\n", "not ip or email"},
		{"signal with both queries", "custom_signals: [{ name: x, promql: up, logql: 'rate({a=\"b\"}[1m])' }]\n", "either promql or logql"},
		{"unknown detector", "custom_signals: [{ name: x, promql: up, detectors: [magic] }]\n", `unknown "magic"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.yaml), ".")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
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
}
