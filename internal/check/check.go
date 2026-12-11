// Package check connects to every configured backend and reports, step by step, what works and what doesn't.
//
// "Connection refused", "No required SSL certificate was sent", a 401 and a wrong path prefix all look like
// "can't reach Loki" from the outside, so each connection is checked as DNS, TCP, TLS, client certificate,
// authentication and API path, and a failure names its step. Connections that work are then probed for
// optional capabilities that switch detectors on or off.
package check

import (
	"context"
	"os"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
)

// Checker runs the checks.
type Checker struct {
	cfg   *config.Config
	clock clock.Clock
	// Getenv reads the OTEL_* variables, which configure tracing without a tracing section; nil is os.Getenv.
	Getenv func(string) string
	// storeRead is whether the store's check read it, and alertHeard when it last heard of an alert from the webhook.
	storeRead  bool
	alertHeard time.Time
}

func (c *Checker) getenv() func(string) string {
	if c.Getenv != nil {
		return c.Getenv
	}
	return os.Getenv
}

// New returns a Checker for cfg.
func New(cfg *config.Config, clk clock.Clock) *Checker {
	return &Checker{cfg: cfg, clock: clk}
}

// Run checks every configured connection, one section per connection.
func (c *Checker) Run(ctx context.Context) *report.Report {
	rep := &report.Report{Noun: "connection"}
	if c.cfg.Store.URL != "" {
		rep.Sections = append(rep.Sections, c.checkStore(ctx))
	}

	var grafanaRes *report.Section
	var grafana *conn.Endpoint
	if g := c.cfg.Sources.Grafana; g != nil {
		grafanaRes, grafana = c.checkGrafana(ctx, g)
		rep.Sections = append(rep.Sections, grafanaRes)
		if g.AnnotationsHTTPConfig != nil {
			rep.Sections = append(rep.Sections, c.checkGrafanaAnnotations(ctx, g))
		}
	}

	for _, name := range []string{conn.Loki, conn.Prometheus, conn.Tempo} {
		if s := sourceConfig(c.cfg, name); s != nil {
			rep.Sections = append(rep.Sections, c.checkSource(ctx, name, s, grafana))
		}
	}
	if grafana != nil {
		c.checkDatasources(ctx, grafanaRes, grafana)
	}

	var ams []amStatus
	for i := range c.cfg.Alertmanagers {
		res, st := c.checkAlertmanager(ctx, i, &c.cfg.Alertmanagers[i])
		rep.Sections = append(rep.Sections, res)
		if st != nil {
			ams = append(ams, amStatus{result: res, status: st})
		}
	}
	c.checkAlertmanagerCluster(ams)

	if c.cfg.LLM != nil {
		rep.Sections = append(rep.Sections, c.checkLLM(ctx, c.cfg.LLM))
	}
	if res := c.checkTracing(ctx); res != nil {
		rep.Sections = append(rep.Sections, res)
	}
	if c.cfg.Server.WebUI {
		rep.Sections = append(rep.Sections, webUI(c.cfg.Server))
	}
	if c.cfg.MetricML.Enabled {
		rep.Sections = append(rep.Sections, push(c.cfg.Server))
	}
	if c.cfg.Alerts.Enabled {
		rep.Sections = append(rep.Sections, c.alertsWebhook())
	}
	if res := c.suppressRules(); res != nil {
		rep.Sections = append(rep.Sections, res)
	}
	return rep
}

// webUI reports how the web UI is protected. It's not a connection, so it isn't counted as one.
func webUI(s config.Server) *report.Section {
	res := &report.Section{Name: "web UI", Uncounted: true}
	how, ok := s.WebUIAccess()
	it := report.Item{Name: "access", Status: report.OK, Detail: how}
	if !ok {
		it.Status = report.Warn
		it.Hint = "use server.auth.basic_auth or client certificates, or put an authenticating reverse proxy in front that adds the token"
	}
	res.Add(it)
	return res
}

// alertsWebhook reports how Alertmanager's webhook is protected, and when the store last heard of an alert from it.
// Like the web UI's, it isn't counted as a connection.
func (c *Checker) alertsWebhook() *report.Section {
	res := &report.Section{Name: "alerts", Uncounted: true}
	res.Add(report.Item{Name: "access", Status: report.OK, Detail: c.cfg.Server.AlertsAccess()})
	heard := report.Item{Name: "received", Status: report.Info}
	switch {
	case !c.storeRead:
		heard.Detail = "unknown: the store couldn't be read"
	case c.alertHeard.IsZero():
		heard.Detail = "no alert yet"
		heard.Hint = "send alerts to it from Alertmanager: a receiver with a webhook_config to /api/alertmanager, and a route with continue: true (docs/technical/alerts.md)"
	default:
		heard.Detail = "an alert was last heard of " + c.clock.Now().Sub(c.alertHeard).Round(time.Minute).String() + " ago"
	}
	res.Add(heard)
	return res
}

// push reports how remote_write's pushes to the learned models are protected. Like the web UI's, it isn't counted as
// a connection.
func push(s config.Server) *report.Section {
	res := &report.Section{Name: "push", Uncounted: true}
	res.Add(report.Item{Name: "access", Status: report.OK, Detail: s.PushAccess()})
	return res
}

func sourceConfig(cfg *config.Config, name string) *config.Source {
	switch name {
	case conn.Loki:
		return cfg.Sources.Loki
	case conn.Prometheus:
		return cfg.Sources.Prometheus
	case conn.Tempo:
		return cfg.Sources.Tempo
	}
	return nil
}

// connect runs the transport and HTTP steps for ep against probe, and returns the response body when they pass.
func (c *Checker) connect(ctx context.Context, res *report.Section, ep *conn.Endpoint, probe apiProbe) ([]byte, bool) {
	cc := &clientCert{}
	if ep.Via == "" && conn.PlainCredential(ep.Base, ep.HTTPConfig) {
		res.Add(report.Item{
			Name: stepAuth, Status: report.Warn, Detail: "the credential goes to " + ep.Base.Host + " over plain HTTP, readable on the way",
			Hint: "use an https:// URL, or reach it over a private network",
		})
	}
	if ep.Via == "" {
		steps, tcc, ok := transport(ctx, ep, c.clock.Now())
		res.Steps = append(res.Steps, steps...)
		cc = tcc
		if !ok {
			return nil, false
		}
	}
	return httpSteps(ctx, res, ep, probe, cc)
}

// buildFailed records an endpoint that couldn't be built from its configuration.
func buildFailed(res *report.Section, err error) {
	if isClientCertConfigError(err) {
		res.Add(report.Item{Name: stepClientCert, Status: report.Fail, Detail: err.Error(), Hint: "check tls_config.cert_file and key_file: both readable, PEM, and a matching pair"})
		return
	}
	res.Add(report.Item{Name: stepConfig, Status: report.Fail, Detail: err.Error()})
}

// timeout bounds each capability probe, so a slow backend can't stall the whole check.
func timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 30*time.Second)
}
