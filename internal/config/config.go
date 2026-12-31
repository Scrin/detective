// Package config loads and validates Detective's YAML configuration.
//
// Every outbound connection takes Prometheus's http_config block (github.com/prometheus/common/config),
// so authentication and TLS work the way LGTM users already know from scrape and remote-write configs.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	pconfig "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"github.com/Scrin/detective/internal/logging"
)

// Defaults for settings that are omitted.
const (
	DefaultSourceTimeout     = 30 * time.Second
	DefaultLLMTimeout        = 3 * time.Minute
	DefaultMaxToolRounds     = 5
	DefaultGrafanaOrgID      = 1
	DefaultMaxPerDay         = 5
	DefaultRejudgeAfter      = 24 * time.Hour
	DefaultRequestsPerMinute = 10
	DefaultLLMMaxRetries     = 5
	DefaultTracingTimeout    = 10 * time.Second
)

// Config is the root of the configuration file.
type Config struct {
	// Timezone is where the environment's schedules run, for seasonal baselines.
	Timezone      string         `yaml:"timezone"`
	Sources       Sources        `yaml:"sources"`
	Alertmanagers []Alertmanager `yaml:"alertmanagers"`
	Entities      Entities       `yaml:"entities"`
	Detect        Detect         `yaml:"detect"`
	CustomSignals []Signal       `yaml:"custom_signals"`
	Scopes        []Scope        `yaml:"scopes"`
	// Redact masks what the LLM sees, whatever the scopes; each scope's masks add to it.
	Redact Redact `yaml:"redact"`
	// Store is the PostgreSQL database Detective keeps its state in.
	Store Store `yaml:"store"`
	// SystemCard is an optional Markdown or text file describing the environment for the LLM: services and what
	// depends on what, schedules such as backups, known noise, what matters most.
	SystemCard string `yaml:"system_card"`
	Server     Server `yaml:"server"`
	LLM        *LLM   `yaml:"llm"`
	Notify     Notify `yaml:"notify"`
	Log        Log    `yaml:"log"`
	// Tracing sends Detective's own traces to an OTLP endpoint. Without it, the standard OTEL_* variables apply.
	Tracing *Tracing `yaml:"tracing"`
	// MetricML learns models of metric series and raises signals when they stop behaving as they have lately.
	MetricML MetricML `yaml:"metricml"`
	// Alerts takes the firing alerts Alertmanager sends to the webhook as signals, to investigate.
	Alerts Alerts `yaml:"alerts"`
	// Suppress are the suppression rules: candidates people have judged not worth their attention again.
	Suppress []Suppress `yaml:"suppress"`

	// Location is Timezone, loaded.
	Location *time.Location `yaml:"-"`
}

// Sources are the backends Detective reads from.
type Sources struct {
	Loki       *Source  `yaml:"loki"`
	Prometheus *Source  `yaml:"prometheus"`
	Tempo      *Source  `yaml:"tempo"`
	Grafana    *Grafana `yaml:"grafana"`
}

// Source is a backend reached either directly at URL, or through Grafana's datasource proxy.
type Source struct {
	URL                  string                   `yaml:"url"`
	GrafanaDatasourceUID string                   `yaml:"grafana_datasource_uid"`
	HTTPConfig           pconfig.HTTPClientConfig `yaml:"http_config"`
	Timeout              model.Duration           `yaml:"timeout"`
}

// ViaGrafana reports whether the source is reached through Grafana's datasource proxy.
func (s *Source) ViaGrafana() bool { return s.GrafanaDatasourceUID != "" }

func (s *Source) UnmarshalYAML(unmarshal func(any) error) error {
	*s = Source{HTTPConfig: pconfig.DefaultHTTPClientConfig, Timeout: model.Duration(DefaultSourceTimeout)}
	type plain Source
	return unmarshal((*plain)(s))
}

// Grafana is used for datasource lookups, short links, annotations and, optionally, as a proxy to the sources.
type Grafana struct {
	URL   string `yaml:"url"`
	OrgID int64  `yaml:"org_id"`
	// HTTPConfig carries a read-only (Viewer) credential.
	HTTPConfig pconfig.HTTPClientConfig `yaml:"http_config"`
	// AnnotationsHTTPConfig carries the credential that may write annotations (Editor in Grafana OSS).
	// When nil, HTTPConfig is used for annotations too.
	AnnotationsHTTPConfig *pconfig.HTTPClientConfig `yaml:"annotations_http_config"`
	// DatasourceUIDs maps a source (loki, prometheus, tempo) to its Grafana datasource, for Explore links.
	// Only needed where Grafana reaches a backend at a different URL than Detective does.
	DatasourceUIDs map[string]string `yaml:"datasource_uids"`
	// Links says where the web UI's links into Grafana open, when that isn't where Detective reaches its API.
	Links   *GrafanaLinks  `yaml:"links"`
	Timeout model.Duration `yaml:"timeout"`
}

// GrafanaLinks is the Grafana that people's browsers open links in. Every field is optional.
type GrafanaLinks struct {
	// URL is where browsers reach Grafana; default: the Grafana's url.
	URL string `yaml:"url"`
	// OrgID is the org links open in; default: the Grafana's org_id.
	OrgID int64 `yaml:"org_id"`
	// DatasourceUIDs maps a source (loki, prometheus, tempo) to its datasource in that org. They're the only way to
	// name datasources in another org than the API's, whose token can't see them.
	DatasourceUIDs map[string]string `yaml:"datasource_uids"`
}

// LinksURL is where browsers reach Grafana.
func (g *Grafana) LinksURL() string {
	if g.Links != nil && g.Links.URL != "" {
		return g.Links.URL
	}
	return g.URL
}

// LinksOrgID is the org that links open in.
func (g *Grafana) LinksOrgID() int64 {
	if g.Links != nil && g.Links.OrgID != 0 {
		return g.Links.OrgID
	}
	return g.OrgID
}

// LinksDatasourceUID is the datasource that links to source open in, when links.datasource_uids names one.
func (g *Grafana) LinksDatasourceUID(source string) string {
	if g.Links == nil {
		return ""
	}
	return g.Links.DatasourceUIDs[source]
}

func (g *Grafana) UnmarshalYAML(unmarshal func(any) error) error {
	*g = Grafana{
		OrgID:      DefaultGrafanaOrgID,
		HTTPConfig: pconfig.DefaultHTTPClientConfig,
		Timeout:    model.Duration(DefaultSourceTimeout),
	}
	type plain Grafana
	return unmarshal((*plain)(g))
}

// Alertmanager is one member of an Alertmanager cluster. Findings are sent to every configured member.
type Alertmanager struct {
	URL        string                   `yaml:"url"`
	HTTPConfig pconfig.HTTPClientConfig `yaml:"http_config"`
	Timeout    model.Duration           `yaml:"timeout"`
}

func (a *Alertmanager) UnmarshalYAML(unmarshal func(any) error) error {
	*a = Alertmanager{HTTPConfig: pconfig.DefaultHTTPClientConfig, Timeout: model.Duration(DefaultSourceTimeout)}
	type plain Alertmanager
	return unmarshal((*plain)(a))
}

// Entities configures how series and streams map onto entities.
type Entities struct {
	// Preset is kubernetes, compose or prometheus. Empty means prometheus.
	Preset string `yaml:"preset"`
	// Levels replaces the preset's label lists for every source. Empty lists keep the preset's.
	Levels Levels `yaml:"levels"`
	// Sources replaces label lists per source (loki, metrics, traces, alerts), on top of Levels.
	Sources map[string]Levels `yaml:"sources"`
	// PartitionLabels stay on the evidence but don't split entities, such as HA replica labels. Hosts that booted
	// together are described by the ones they share.
	PartitionLabels []string `yaml:"partition_labels"`
}

// Levels are ordered label lists: the first label present on a series or stream wins.
type Levels struct {
	Scope    []string `yaml:"scope"`
	Group    []string `yaml:"group"`
	Workload []string `yaml:"workload"`
}

// LLM is the one OpenAI-compatible endpoint Detective uses.
type LLM struct {
	BaseURL string `yaml:"base_url"`
	// APIKeyFile is sent as a Bearer token and re-read on every request.
	APIKeyFile string `yaml:"api_key_file"`
	Model      string `yaml:"model"`
	// ClassifyModel is an optional cheaper model for log template classification.
	ClassifyModel     string      `yaml:"classify_model"`
	RequestsPerMinute float64     `yaml:"requests_per_minute"`
	MaxRetries        int         `yaml:"max_retries"`
	Features          LLMFeatures `yaml:"features"`
	// ExtraBody is merged into every request body, for provider options such as OpenRouter's provider
	// object or Qwen's chat_template_kwargs.
	ExtraBody map[string]any `yaml:"extra_body"`
	// ClassifyExtraBody is merged over ExtraBody for template classification only, such as to turn a thinking
	// model's thinking off for this simple, frequent task.
	ClassifyExtraBody map[string]any `yaml:"classify_extra_body"`
	// MaxToolRounds is how many rounds of read-only tool calls triage may make before it must answer.
	MaxToolRounds int `yaml:"max_tool_rounds"`
	// ProviderName names the provider in traces (gen_ai.provider.name). Empty means base_url's host.
	ProviderName string                   `yaml:"provider_name"`
	HTTPConfig   pconfig.HTTPClientConfig `yaml:"http_config"`
	Timeout      model.Duration           `yaml:"timeout"`
	// Prices are what the models' tokens cost, by model name. A request to a model with a price is costed by it; one
	// to a model without takes the cost its response reports, as OpenRouter's do, or none.
	Prices map[string]LLMPrice `yaml:"prices"`
	// Currency names the unit of Prices and of the costs providers report, for the reports.
	Currency string `yaml:"currency"`
}

// LLMPrice is what a model's tokens cost, per million.
type LLMPrice struct {
	Input float64 `yaml:"input"`
	// CachedInput is the price of input the provider served from its cache; Input's when unset.
	CachedInput *float64 `yaml:"cached_input"`
	// Output is the price of the completion, reasoning included.
	Output float64 `yaml:"output"`
}

// Cached returns the price of cached input.
func (p LLMPrice) Cached() float64 {
	if p.CachedInput != nil {
		return *p.CachedInput
	}
	return p.Input
}

// LLM feature settings, as reported by `detective probe`.
const (
	ToolsNative = "native"
	ToolsPrompt = "prompt"

	ResponseFormatJSONSchema = "json_schema"
	ResponseFormatJSONObject = "json_object"
	ResponseFormatNone       = "none"
)

// LLMFeatures says which OpenAI API features the endpoint honours.
type LLMFeatures struct {
	// Tools is native (OpenAI tool calling) or prompt (a JSON protocol in the prompt).
	Tools string `yaml:"tools"`
	// ResponseFormat is json_schema, json_object or none.
	ResponseFormat string `yaml:"response_format"`
}

func (l *LLM) UnmarshalYAML(unmarshal func(any) error) error {
	*l = LLM{
		RequestsPerMinute: DefaultRequestsPerMinute,
		MaxRetries:        DefaultLLMMaxRetries,
		MaxToolRounds:     DefaultMaxToolRounds,
		Features:          LLMFeatures{Tools: ToolsPrompt, ResponseFormat: ResponseFormatNone},
		HTTPConfig:        pconfig.DefaultHTTPClientConfig,
		Timeout:           model.Duration(DefaultLLMTimeout),
	}
	type plain LLM
	return unmarshal((*plain)(l))
}

// Models returns the distinct configured models, the main model first.
func (l *LLM) Models() []string {
	if l.ClassifyModel == "" || l.ClassifyModel == l.Model {
		return []string{l.Model}
	}
	return []string{l.Model, l.ClassifyModel}
}

// Notify configures where findings go.
type Notify struct {
	// Shadow keeps findings in the store and annotations only, with no Alertmanager notifications.
	Shadow             bool               `yaml:"shadow"`
	Alertmanager       NotifyAlertmanager `yaml:"alertmanager"`
	GrafanaAnnotations NotifyAnnotations  `yaml:"grafana_annotations"`
}

// NotifyAlertmanager configures findings sent to Alertmanager.
type NotifyAlertmanager struct {
	MinSeverity    Severity `yaml:"min_severity"`
	LLMMaxSeverity Severity `yaml:"llm_max_severity"`
	MaxPerDay      int      `yaml:"max_per_day"`
	// RejudgeAfter is how long an alert fires after its finding's last judgement before the finding is judged again,
	// to check that it still needs someone's attention. 0 turns the check off.
	RejudgeAfter model.Duration `yaml:"rejudge_after"`
	// SeverityLabels maps Detective's severities to the values a routing tree expects.
	SeverityLabels map[Severity]string `yaml:"severity_labels"`
	ExtraLabels    map[string]string   `yaml:"extra_labels"`
}

// NotifyAnnotations configures findings written as Grafana annotations.
type NotifyAnnotations struct {
	Tags []string `yaml:"tags"`
	// Disabled stops Detective writing annotations; it still reads them, as changes. For a
	// second Detective, such as one under development, sharing a Grafana org with the one whose results count.
	Disabled bool `yaml:"disabled"`
}

// SeverityLabel returns the severity label value sent to Alertmanager for s.
func (n *NotifyAlertmanager) SeverityLabel(s Severity) string {
	if v, ok := n.SeverityLabels[s]; ok {
		return v
	}
	return string(s)
}

// goTypeRE matches the Go type names YAML errors mention, which mean nothing to someone editing the file.
var goTypeRE = regexp.MustCompile(` (in|into) type [\w.*\[\]]+`)

// Log configures Detective's own logging.
type Log struct {
	// Level is trace, debug, info, notice, warn, error or critical.
	Level string `yaml:"level"`
	// Format is json or text, for run and serve; the other commands write text to stderr.
	Format string `yaml:"format"`
	// Components sets the level of single components, overriding Level.
	Components map[string]string `yaml:"components"`
	// SummaryEvery is how often an INFO line sums up the period; 0 turns it off.
	SummaryEvery model.Duration `yaml:"summary_every"`
}

// Levels returns the configured levels.
func (l Log) Levels() (logging.Levels, error) { return logging.ParseLevels(l.Level, l.Components) }

func (l Log) validate() error {
	if _, err := l.Levels(); err != nil {
		return err
	}
	if l.Format != "json" && l.Format != "text" {
		return fmt.Errorf("format: %q isn't json or text", l.Format)
	}
	return nil
}

// Store is the PostgreSQL database Detective keeps its state in: candidates, findings, feedback, log templates and
// the history it saved for restarts. One `detective run` uses a database at a time.
type Store struct {
	// URL is a libpq connection URL or key=value string. TLS is set in it (sslmode, sslrootcert, sslcert, sslkey), and
	// the standard PG* environment variables fill in what it leaves out.
	URL string `yaml:"url"`
	// PasswordFile holds the password, read for each new connection, so rotating it needs no restart.
	PasswordFile string `yaml:"password_file"`
	// MaxConnections caps the connections the store opens. The runner holds one more, for its lock.
	MaxConnections int `yaml:"max_connections"`
}

// DefaultMaxConnections is enough for the runner's writes and the web UI's reads not to wait on each other.
const DefaultMaxConnections = 8

func (s *Store) validate() error {
	if s.MaxConnections < 1 || s.MaxConnections > 100 {
		return fmt.Errorf("max_connections: %d is out of range: use 1 to 100", s.MaxConnections)
	}
	if s.PasswordFile != "" && s.URL == "" {
		return errors.New("password_file is set without url")
	}
	return nil
}

// Tracing sends Detective's own traces as OTLP over HTTP (protobuf).
type Tracing struct {
	// Endpoint is the OTLP/HTTP base URL, such as https://otlp.example.com; /v1/traces is appended unless it's there.
	Endpoint   string                   `yaml:"endpoint"`
	HTTPConfig pconfig.HTTPClientConfig `yaml:"http_config"`
	Timeout    model.Duration           `yaml:"timeout"`
	// ResourceAttributes describe this Detective, such as host.name and deployment.environment.name. service.name,
	// service.version and service.instance.id are set unless given here.
	ResourceAttributes map[string]string `yaml:"resource_attributes"`
	// Sampling is the share of the traces Detective starts itself that are kept. A caller's decision, such as a
	// reverse proxy's, is followed.
	Sampling float64 `yaml:"sampling"`
	// EvaluationSampling is the share of the every-interval evaluation traces that are kept: the bulk of the spans.
	EvaluationSampling float64 `yaml:"evaluation_sampling"`
	// Propagate sends W3C trace context with every request, so the backends' own spans join Detective's traces.
	Propagate bool `yaml:"propagate"`
	// CaptureLLMContent records on spans the messages sent to the LLM, redacted as they were sent, and its replies.
	// Off by default: anyone who can read the traces could read the evidence.
	CaptureLLMContent bool `yaml:"capture_llm_content"`
}

func (t *Tracing) UnmarshalYAML(unmarshal func(any) error) error {
	*t = Tracing{
		HTTPConfig: pconfig.DefaultHTTPClientConfig, Timeout: model.Duration(DefaultTracingTimeout),
		Sampling: 1, EvaluationSampling: 1, Propagate: true,
	}
	type plain Tracing
	return unmarshal((*plain)(t))
}

func (t *Tracing) validate() error {
	if err := validateURL(t.Endpoint); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}
	if t.Timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	for name, v := range map[string]float64{"sampling": t.Sampling, "evaluation_sampling": t.EvaluationSampling} {
		if v < 0 || v > 1 {
			return fmt.Errorf("%s: %v isn't a share from 0 to 1", name, v)
		}
	}
	for k := range t.ResourceAttributes {
		if strings.TrimSpace(k) == "" {
			return errors.New("resource_attributes: an attribute has no name")
		}
	}
	if err := t.HTTPConfig.Validate(); err != nil {
		return fmt.Errorf("http_config: %w", err)
	}
	return nil
}

// Server is Detective's own HTTP server: /healthz, /metrics, /api and, when WebUI is set, the web UI.
type Server struct {
	Listen string `yaml:"listen"`
	// TLS serves HTTPS. Without it, put Detective behind a proxy that does, or keep it on a private network.
	TLS *ServerTLS `yaml:"tls"`
	// Auth protects /api, the web UI and, unless metrics_auth is false, /metrics. /healthz is always open.
	Auth        *ServerAuth `yaml:"auth"`
	MetricsAuth *bool       `yaml:"metrics_auth"`
	// PushAuth is a credential that can only push: remote_write's POST /api/v1/write takes it, or Auth's, and every
	// other path refuses it. So a Prometheus that pushes to the learned models needn't hold the credential that reads
	// findings, gives feedback and changes log levels. Without Auth, the other paths stay as open as before.
	PushAuth *ServerAuth `yaml:"push_auth"`
	// AlertsAuth is a credential that can only send alerts: Alertmanager's webhook, POST /api/alertmanager, takes it,
	// or Auth's, and every other path refuses it. Without Auth, the other paths stay as open as before.
	AlertsAuth *ServerAuth `yaml:"alerts_auth"`
	// WebUI serves the web UI on every path outside /api, /metrics and /healthz, with the same auth as /api.
	// Browsers prompt for Basic auth and offer client certificates, but can't send a Bearer token.
	WebUI bool `yaml:"web_ui"`
	// ExternalURL is where people reach the web UI, such as https://detective.example.com, for links to findings in
	// notifications and Grafana annotations. It needs web_ui, and no path: the UI is served at the root of its host.
	ExternalURL string `yaml:"external_url"`
	// AllowedHosts are the names Detective answers to without auth, besides IP addresses, names without a dot or in
	// local domains, and external_url's and listen's host; "*" answers every name. Other names are refused, against
	// DNS rebinding.
	AllowedHosts []string `yaml:"allowed_hosts"`
}

// hostNameRE is what an allowed host may be: a name, without a scheme or port.
var hostNameRE = regexp.MustCompile(`^[a-zA-Z0-9_]([a-zA-Z0-9._-]*[a-zA-Z0-9_])?\.?$`)

// ServerTLS is the server's certificate. The files are read again when they change, so renewal needs no restart.
type ServerTLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// ClientCAFile, when set, requires clients to present a certificate this CA signed.
	ClientCAFile string `yaml:"client_ca_file"`
}

// ServerAuth is the credential clients must present: Basic or Bearer. Secrets come from files, read on each request.
type ServerAuth struct {
	BasicAuth       *ServerBasicAuth `yaml:"basic_auth"`
	BearerTokenFile string           `yaml:"bearer_token_file"`
}

// ServerBasicAuth is a username and the file holding its password.
type ServerBasicAuth struct {
	Username     string `yaml:"username"`
	PasswordFile string `yaml:"password_file"`
}

// WebUIAccess says how the web UI is protected, for the startup log and `detective check`. ok is false when browsers
// can't get in by themselves: Bearer auth, which a browser can't send unless a reverse proxy adds it.
func (s Server) WebUIAccess() (how string, ok bool) {
	certs := s.TLS != nil && s.TLS.ClientCAFile != ""
	switch {
	case s.Auth != nil && s.Auth.BearerTokenFile != "":
		return "Bearer auth, which browsers can't send: the web UI works only behind a reverse proxy that authenticates people and adds the token", false
	case s.Auth != nil && certs:
		return "client certificates and Basic auth, which browsers prompt for", true
	case s.Auth != nil:
		return "Basic auth, which browsers prompt for", true
	case certs:
		return "client certificates, which browsers offer", true
	}
	return "no auth of its own: anyone who reaches it can read findings, give feedback and change log levels, so keep it on a " +
		"trusted network or behind a reverse proxy that authenticates people", true
}

// PushAccess says how remote_write's pushes to /api/v1/write are protected, for the startup log and
// `detective check`.
func (s Server) PushAccess() string {
	certs := s.TLS != nil && s.TLS.ClientCAFile != ""
	switch {
	case s.PushAuth != nil && certs:
		return "client certificates and server.push_auth's credential, which can only push"
	case s.PushAuth != nil:
		return "server.push_auth's credential, which can only push"
	case s.Auth != nil && certs:
		return "client certificates and server.auth's credential, the same one that reads findings and gives feedback; " +
			"server.push_auth gives pushes a credential of their own"
	case s.Auth != nil:
		return "server.auth's credential, the same one that reads findings and gives feedback; server.push_auth gives " +
			"pushes a credential of their own"
	case certs:
		return "client certificates"
	}
	return "no auth of its own: anyone who reaches it can push series, which the learned models take and keep, so keep it " +
		"on a trusted network or behind a reverse proxy that authenticates Prometheus"
}

// AlertsAccess says how Alertmanager's webhook, POST /api/alertmanager, is protected, for the startup log and
// `detective check`.
func (s Server) AlertsAccess() string {
	certs := s.TLS != nil && s.TLS.ClientCAFile != ""
	switch {
	case s.AlertsAuth != nil && certs:
		return "client certificates and server.alerts_auth's credential, which can only send alerts"
	case s.AlertsAuth != nil:
		return "server.alerts_auth's credential, which can only send alerts"
	case s.Auth != nil && certs:
		return "client certificates and server.auth's credential, the same one that reads findings and gives feedback; " +
			"server.alerts_auth gives Alertmanager a credential of its own"
	case s.Auth != nil:
		return "server.auth's credential, the same one that reads findings and gives feedback; server.alerts_auth gives " +
			"Alertmanager a credential of its own"
	case certs:
		return "client certificates"
	}
	return "no auth of its own: anyone who reaches it can send alerts, which Detective investigates with the LLM, so keep " +
		"it on a trusted network or behind a reverse proxy that authenticates Alertmanager"
}

// AuthMetrics reports whether /metrics needs the credential.
func (s Server) AuthMetrics() bool { return s.Auth != nil && (s.MetricsAuth == nil || *s.MetricsAuth) }

func (s Server) validate() error {
	if t := s.TLS; t != nil && (t.CertFile == "" || t.KeyFile == "") {
		return errors.New("tls: cert_file and key_file are both required")
	}
	if err := s.Auth.validate("auth"); err != nil {
		return err
	}
	if err := s.PushAuth.validate("push_auth"); err != nil {
		return err
	}
	if err := s.AlertsAuth.validate("alerts_auth"); err != nil {
		return err
	}
	if s.ExternalURL != "" {
		if err := validateURL(s.ExternalURL); err != nil {
			return fmt.Errorf("external_%w", err)
		}
		if u, _ := url.Parse(s.ExternalURL); strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
			return fmt.Errorf("external_url %q: the web UI is served at the root of its host, so give no path", s.ExternalURL)
		}
		if !s.WebUI {
			return errors.New("external_url: links to the web UI need web_ui: true")
		}
	}
	for _, h := range s.AllowedHosts {
		if h != "*" && !hostNameRE.MatchString(h) {
			return fmt.Errorf("allowed_hosts: %q: want a host name, such as detective.example.com, without a scheme or port; or * for every name", h)
		}
	}
	return nil
}

// validate checks a credential named name: either kind, whole. A nil one is fine.
func (a *ServerAuth) validate(name string) error {
	if a == nil {
		return nil
	}
	basic := a.BasicAuth != nil
	if basic == (a.BearerTokenFile != "") {
		return fmt.Errorf("%s: set either basic_auth or bearer_token_file", name)
	}
	if basic && (a.BasicAuth.Username == "" || a.BasicAuth.PasswordFile == "") {
		return fmt.Errorf("%s.basic_auth: username and password_file are both required", name)
	}
	return nil
}

func (s *Server) setDirectory(dir string) {
	if t := s.TLS; t != nil {
		t.CertFile, t.KeyFile = pconfig.JoinDir(dir, t.CertFile), pconfig.JoinDir(dir, t.KeyFile)
		if t.ClientCAFile != "" {
			t.ClientCAFile = pconfig.JoinDir(dir, t.ClientCAFile)
		}
	}
	s.Auth.setDirectory(dir)
	s.PushAuth.setDirectory(dir)
	s.AlertsAuth.setDirectory(dir)
}

// setDirectory makes the credential's file relative to dir, the configuration's. A nil one is left alone.
func (a *ServerAuth) setDirectory(dir string) {
	if a == nil {
		return
	}
	if a.BasicAuth != nil {
		a.BasicAuth.PasswordFile = pconfig.JoinDir(dir, a.BasicAuth.PasswordFile)
	}
	if a.BearerTokenFile != "" {
		a.BearerTokenFile = pconfig.JoinDir(dir, a.BearerTokenFile)
	}
}

// Default returns the configuration used for omitted settings.
func Default() Config {
	return Config{
		Timezone: "UTC",
		Detect:   DefaultDetect(),
		Store:    Store{MaxConnections: DefaultMaxConnections},
		Server:   Server{Listen: ":8080"},
		Notify: Notify{
			Shadow: true,
			Alertmanager: NotifyAlertmanager{
				MinSeverity:    SeverityWarning,
				LLMMaxSeverity: SeverityWarning,
				MaxPerDay:      DefaultMaxPerDay,
				RejudgeAfter:   model.Duration(DefaultRejudgeAfter),
			},
			GrafanaAnnotations: NotifyAnnotations{Tags: []string{"detective"}},
		},
		Log:      Log{Level: "info", Format: "json", SummaryEvery: model.Duration(time.Hour)},
		MetricML: DefaultMetricML(),
		Alerts:   DefaultAlerts(),
	}
}

// Load reads, decodes and validates the file at path. Relative file paths in it resolve against its directory.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(b, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates b. Relative file paths resolve against dir.
func Parse(b []byte, dir string) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New(goTypeRE.ReplaceAllString(err.Error(), ""))
	}
	cfg.setDirectory(dir)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) setDirectory(dir string) {
	for _, s := range []*Source{c.Sources.Loki, c.Sources.Prometheus, c.Sources.Tempo} {
		if s != nil {
			s.HTTPConfig.SetDirectory(dir)
		}
	}
	if g := c.Sources.Grafana; g != nil {
		g.HTTPConfig.SetDirectory(dir)
		g.AnnotationsHTTPConfig.SetDirectory(dir)
	}
	for i := range c.Alertmanagers {
		c.Alertmanagers[i].HTTPConfig.SetDirectory(dir)
	}
	if c.Store.PasswordFile != "" {
		c.Store.PasswordFile = pconfig.JoinDir(dir, c.Store.PasswordFile)
	}
	c.Server.setDirectory(dir)
	if c.SystemCard != "" {
		c.SystemCard = pconfig.JoinDir(dir, c.SystemCard)
	}
	if l := c.LLM; l != nil {
		l.APIKeyFile = pconfig.JoinDir(dir, l.APIKeyFile)
		l.HTTPConfig.SetDirectory(dir)
	}
	if t := c.Tracing; t != nil {
		t.HTTPConfig.SetDirectory(dir)
	}
}

// Validate checks the configuration and fills in derived values.
func (c *Config) Validate() error {
	var errs []error
	add := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
	}

	loc, err := time.LoadLocation(c.Timezone)
	add("timezone", err)
	c.Location = loc

	g := c.Sources.Grafana
	if g != nil {
		add("sources.grafana", g.validate())
	}
	for name, s := range map[string]*Source{"loki": c.Sources.Loki, "prometheus": c.Sources.Prometheus, "tempo": c.Sources.Tempo} {
		if s == nil {
			continue
		}
		add("sources."+name, s.validate(g != nil))
	}
	for i := range c.Alertmanagers {
		a := &c.Alertmanagers[i]
		field := fmt.Sprintf("alertmanagers[%d]", i)
		add(field, validateURL(a.URL))
		add(field+".http_config", a.HTTPConfig.Validate())
	}
	add("entities", c.Entities.validate())
	add("detect", c.Detect.validate())
	add("custom_signals", validateSignals(c.CustomSignals))
	add("scopes", validateScopes(c.Scopes))
	add("redact", errors.Join(validateMasks("", c.Redact.Mask, c.Redact.MaskPatterns)...))
	for i, m := range c.Redact.MaskLabels {
		if !labelNameRE.MatchString(m.Label) || m.Label == "__name__" || m.Label == "job" {
			add("redact", fmt.Errorf("mask_labels[%d].label: %q isn't a label that can be masked; want a label's name, such as friendly_name", i, m.Label))
		}
		if slices.Contains(m.Jobs, "") {
			add("redact", fmt.Errorf("mask_labels[%d].jobs: an empty job; leave jobs out to mask %s in every job", i, m.Label))
		}
	}
	if len(c.Scopes) > 0 && c.Sources.Loki == nil {
		add("scopes", errors.New("scopes need sources.loki"))
	}
	for _, s := range c.CustomSignals {
		if s.LogQL != "" && c.Sources.Loki == nil {
			add("custom_signals", fmt.Errorf("%s uses logql, which needs sources.loki", s.Name))
		}
	}
	if c.LLM != nil {
		add("llm", c.LLM.validate())
	}
	add("notify", c.Notify.validate())
	add("store", c.Store.validate())
	if _, _, err := net.SplitHostPort(c.Server.Listen); err != nil {
		add("server.listen", fmt.Errorf("%q isn't host:port, such as :8080: %w", c.Server.Listen, err))
	} else {
		add("server", c.Server.validate())
	}
	add("log", c.Log.validate())
	if c.Tracing != nil {
		add("tracing", c.Tracing.validate())
	}
	add("suppress", validateSuppress(c.Suppress, c.Location))
	add("metricml", c.MetricML.validate())
	if c.MetricML.Enabled && c.Sources.Prometheus == nil {
		add("metricml", errors.New("metricml needs sources.prometheus, which it reads"))
	}
	if c.Server.PushAuth != nil && !c.MetricML.Enabled {
		add("server.push_auth", errors.New("only pushes to the learned models take it, and metricml.enabled is off"))
	}
	add("alerts", c.Alerts.validate())
	if c.Server.AlertsAuth != nil && !c.Alerts.Enabled {
		add("server.alerts_auth", errAlertsAuthOff)
	}
	return errors.Join(errs...)
}

func (s *Source) validate(haveGrafana bool) error {
	switch {
	case s.URL != "" && s.GrafanaDatasourceUID != "":
		return errors.New("set either url or grafana_datasource_uid, not both")
	case s.URL == "" && s.GrafanaDatasourceUID == "":
		return errors.New("url or grafana_datasource_uid is required")
	case s.ViaGrafana() && !haveGrafana:
		return errors.New("grafana_datasource_uid needs sources.grafana")
	}
	if s.URL != "" {
		if err := validateURL(s.URL); err != nil {
			return err
		}
	}
	if s.Timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	if err := s.HTTPConfig.Validate(); err != nil {
		return fmt.Errorf("http_config: %w", err)
	}
	return nil
}

func (g *Grafana) validate() error {
	if err := validateURL(g.URL); err != nil {
		return err
	}
	if g.OrgID < 1 {
		return errors.New("org_id must be 1 or greater")
	}
	if g.Timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	if err := validateDatasourceUIDs(g.DatasourceUIDs); err != nil {
		return fmt.Errorf("datasource_uids: %w", err)
	}
	if l := g.Links; l != nil {
		if l.URL != "" {
			if err := validateURL(l.URL); err != nil {
				return fmt.Errorf("links.%w", err)
			}
		}
		if l.OrgID < 0 {
			return errors.New("links.org_id must be 1 or greater")
		}
		if err := validateDatasourceUIDs(l.DatasourceUIDs); err != nil {
			return fmt.Errorf("links.datasource_uids: %w", err)
		}
	}
	if err := g.HTTPConfig.Validate(); err != nil {
		return fmt.Errorf("http_config: %w", err)
	}
	if g.AnnotationsHTTPConfig != nil {
		if err := g.AnnotationsHTTPConfig.Validate(); err != nil {
			return fmt.Errorf("annotations_http_config: %w", err)
		}
	}
	return nil
}

func validateDatasourceUIDs(uids map[string]string) error {
	for k, v := range uids {
		if !slices.Contains([]string{"loki", "prometheus", "tempo"}, k) {
			return fmt.Errorf("unknown source %q (want loki, prometheus or tempo)", k)
		}
		if v == "" {
			return fmt.Errorf("%s: the UID is empty", k)
		}
	}
	return nil
}

func (e *Entities) validate() error {
	if e.Preset != "" && !slices.Contains(PresetNames, e.Preset) {
		return fmt.Errorf("preset: unknown %q (want one of %s)", e.Preset, strings.Join(PresetNames, ", "))
	}
	for k := range e.Sources {
		if !slices.Contains(EntitySources, k) {
			return fmt.Errorf("sources: unknown source %q (want one of %s)", k, strings.Join(EntitySources, ", "))
		}
	}
	return nil
}

func (l *LLM) validate() error {
	if err := validateURL(l.BaseURL); err != nil {
		return fmt.Errorf("base_url: %w", err)
	}
	if l.Model == "" {
		return errors.New("model is required")
	}
	if l.RequestsPerMinute < 0 {
		return errors.New("requests_per_minute must not be negative (0 means no pacing)")
	}
	if l.MaxRetries < 0 {
		return errors.New("max_retries must not be negative")
	}
	if l.MaxToolRounds < 0 {
		return errors.New("max_tool_rounds must not be negative (0 means no tools)")
	}
	if l.Timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	if !slices.Contains([]string{ToolsNative, ToolsPrompt}, l.Features.Tools) {
		return fmt.Errorf("features.tools: unknown %q (want native or prompt)", l.Features.Tools)
	}
	if !slices.Contains([]string{ResponseFormatJSONSchema, ResponseFormatJSONObject, ResponseFormatNone}, l.Features.ResponseFormat) {
		return fmt.Errorf("features.response_format: unknown %q (want json_schema, json_object or none)", l.Features.ResponseFormat)
	}
	if l.APIKeyFile != "" {
		hc := &l.HTTPConfig
		fromKeyFile := hc.Authorization != nil && hc.Authorization.CredentialsFile == l.APIKeyFile
		if !fromKeyFile && (hc.Authorization != nil || hc.BasicAuth != nil || hc.OAuth2 != nil) {
			return errors.New("set either api_key_file or authentication in http_config, not both")
		}
		hc.Authorization = &pconfig.Authorization{Type: "Bearer", CredentialsFile: l.APIKeyFile}
	}
	if err := l.HTTPConfig.Validate(); err != nil {
		return fmt.Errorf("http_config: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(l.Prices)) {
		p := l.Prices[name]
		switch {
		case strings.TrimSpace(name) == "":
			return errors.New("prices: a model's name is empty")
		case p.Input < 0 || p.Output < 0 || p.Cached() < 0:
			return fmt.Errorf("prices.%s: a price must not be negative", name)
		}
	}
	return nil
}

func (n *Notify) validate() error {
	am := &n.Alertmanager
	if err := am.MinSeverity.Validate(); err != nil {
		return fmt.Errorf("alertmanager.min_severity: %w", err)
	}
	if err := am.LLMMaxSeverity.Validate(); err != nil {
		return fmt.Errorf("alertmanager.llm_max_severity: %w", err)
	}
	if am.MaxPerDay < 0 {
		return errors.New("alertmanager.max_per_day must not be negative (0 means no cap)")
	}
	if d := time.Duration(am.RejudgeAfter); d < 0 || d > 0 && d < time.Hour {
		return fmt.Errorf("alertmanager.rejudge_after: %s is under an hour, and each check is a triage the LLM is paid for; use 1h or more, or 0 to turn the check off", am.RejudgeAfter)
	}
	for s, v := range am.SeverityLabels {
		if err := s.Validate(); err != nil {
			return fmt.Errorf("alertmanager.severity_labels: %w", err)
		}
		if v == "" {
			return fmt.Errorf("alertmanager.severity_labels: empty value for %s", s)
		}
	}
	for k := range am.ExtraLabels {
		if !model.LegacyValidation.IsValidLabelName(k) {
			return fmt.Errorf("alertmanager.extra_labels: invalid label name %q", k)
		}
		if k == "alertname" || k == "severity" {
			return fmt.Errorf("alertmanager.extra_labels: %q is set by Detective", k)
		}
	}
	return nil
}

func validateURL(s string) error {
	if s == "" {
		return errors.New("url is required")
	}
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url %q: scheme must be http or https", s)
	}
	if u.Host == "" {
		return fmt.Errorf("url %q: host is missing", s)
	}
	if u.User != nil {
		return fmt.Errorf("url %q: put credentials in http_config, not in the URL", u.Redacted())
	}
	return nil
}
