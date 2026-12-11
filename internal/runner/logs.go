package runner

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/logging"
)

// loggers are the components' loggers, each with its name in the component attribute, so each logs at its own level.
type loggers struct {
	runner, detect, intake, correlate, triage, classify, llm, query, notify, annotate, server, store, tracing, metricml, alerts *slog.Logger
}

func newLoggers(log *slog.Logger) loggers {
	log = logging.Or(log)
	c := func(name string) *slog.Logger { return log.With("component", name) }
	return loggers{
		runner: c(logging.Runner), detect: c(logging.Detect), intake: c(logging.Intake), correlate: c(logging.Correlate),
		triage: c(logging.Triage), classify: c(logging.Classify), llm: c(logging.LLM), query: c(logging.Query),
		notify: c(logging.Notify), annotate: c(logging.Annotate), server: c(logging.Server), store: c(logging.Store),
		tracing: c(logging.Tracing), metricml: c(logging.MetricML), alerts: c(logging.Alerts),
	}
}

// logConfiguration logs, once at start, what Detective watches and how it reports: the configuration's shape, with
// no secrets.
func (r *Runner) logConfiguration() {
	cfg := r.cfg
	sources := map[string]string{}
	for name, s := range map[string]*config.Source{"loki": cfg.Sources.Loki, "prometheus": cfg.Sources.Prometheus, "tempo": cfg.Sources.Tempo} {
		switch {
		case s == nil:
		case s.ViaGrafana():
			sources[name] = "via Grafana, datasource " + s.GrafanaDatasourceUID
		default:
			sources[name] = s.URL
		}
	}
	if g := cfg.Sources.Grafana; g != nil {
		sources["grafana"] = g.URL
	}
	scopes := make([]string, 0, len(cfg.Scopes))
	for _, s := range cfg.Scopes {
		scopes = append(scopes, s.Name)
	}
	annotations := "on"
	switch {
	case cfg.Sources.Grafana == nil:
		annotations = "off: no sources.grafana"
	case cfg.Notify.GrafanaAnnotations.Disabled:
		annotations = "off: disabled"
	}
	auth := "none"
	if a := cfg.Server.Auth; a != nil {
		auth = "bearer"
		if a.BasicAuth != nil {
			auth = "basic"
		}
	}
	attrs := []any{
		"sources", sources, "scopes", scopes, "custom_signals", len(cfg.CustomSignals), "disabled_detectors", cfg.Detect.Disable,
		"alertmanagers", len(cfg.Alertmanagers), "system_card", cfg.SystemCard != "",
		"shadow", cfg.Notify.Shadow, "min_severity", cfg.Notify.Alertmanager.MinSeverity, "max_per_day", cfg.Notify.Alertmanager.MaxPerDay,
		"annotations", annotations,
		"listen", cfg.Server.Listen, "tls", cfg.Server.TLS != nil, "auth", auth, "web_ui", cfg.Server.WebUI,
		"summary_every", time.Duration(cfg.Log.SummaryEvery),
	}
	if l := cfg.LLM; l != nil {
		attrs = append(attrs, "llm", l.BaseURL, "model", l.Model, "classify_model", l.ClassifyModel, "tools", l.Features.Tools,
			"response_format", l.Features.ResponseFormat)
	}
	r.log.Info("configuration", attrs...)
}

// summaryState is what the periodic summary compares with: when the period began, the counters then, and what no
// counter records.
type summaryState struct {
	at          time.Time
	counters    []sample
	slowest     time.Duration
	closed      int
	wouldNotify int
}

type sample struct {
	name   string
	labels map[string]string
	value  float64
}

// samples reads Detective's counters from its own registry, so the summary always agrees with /metrics.
func (r *Runner) samples() []sample {
	mfs, err := r.reg.Gather()
	if err != nil {
		r.log.Debug("summary: can't read the metrics", "err", err)
	}
	var out []sample
	for _, mf := range mfs {
		if mf.GetType() != dto.MetricType_COUNTER {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			out = append(out, sample{name: mf.GetName(), labels: labels, value: m.GetCounter().GetValue()})
		}
	}
	return out
}

// startSummary begins a summary period at now.
func (r *Runner) startSummary(now time.Time) {
	r.summary = summaryState{at: now, counters: r.samples()}
}

// maybeSummarise logs the summary when its period is up, and starts the next.
func (r *Runner) maybeSummarise(now time.Time) {
	every := time.Duration(r.cfg.Log.SummaryEvery)
	if every <= 0 || r.summary.at.IsZero() || now.Sub(r.summary.at) < every {
		return
	}
	cur := r.samples()
	before := map[string]float64{}
	for _, s := range r.summary.counters {
		before[key(s)] = s.value
	}
	// sum adds up how much the counters named name grew in the period, among those whose labels match.
	sum := func(name string, match map[string]string) int {
		total := 0.0
		for _, s := range cur {
			if s.name != name || !matches(s.labels, match) {
				continue
			}
			total += max(0, s.value-before[key(s)]) // a counter only resets with the process
		}
		return int(total)
	}
	findings := map[string]int{}
	for _, s := range cur {
		if s.name == "detective_findings_total" {
			if n := int(max(0, s.value-before[key(s)])); n > 0 {
				findings[s.labels["verdict"]] += n
			}
		}
	}
	attrs := []any{
		"period", now.Sub(r.summary.at).Round(time.Second),
		"evaluations", sum("detective_evaluations_total", map[string]string{"result": "ok"}),
		"evaluations_failed", sum("detective_evaluations_total", map[string]string{"result": "error"}),
		"slowest_evaluation", r.summary.slowest.Round(time.Millisecond),
		"evaluation_errors", sum("detective_evaluation_errors_total", nil),
		"signals_opened", sum("detective_signals_opened_total", nil),
		"candidates_opened", sum("detective_candidates_opened_total", nil),
		"candidates_closed", r.summary.closed,
		"candidates_merged", sum("detective_candidates_merged_total", nil),
		"findings", findings,
		"would_notify", r.summary.wouldNotify,
		"notified", sum("detective_notifications_total", map[string]string{"result": "ok"}),
		"llm_requests", sum("detective_llm_requests_total", map[string]string{"result": "ok"}),
		"llm_errors", sum("detective_llm_requests_total", map[string]string{"result": "error"}),
		"llm_retries", sum("detective_llm_retries_total", nil),
		"llm_tokens", sum("detective_llm_tokens_total", nil),
		"queries", sum("detective_queries_total", map[string]string{"result": "ok"}),
		"query_errors", sum("detective_queries_total", map[string]string{"result": "error"}),
		"annotations_written", sum("detective_annotations_written_total", nil),
		"annotation_errors", sum("detective_annotation_errors_total", nil),
		"feedback", sum("detective_feedback_total", nil),
		"log_lines_read", sum("detective_log_lines_read_total", nil),
		"candidates_open", len(r.corr.Open()),
		"triage_pending", len(r.pending),
	}
	if r.intake != nil {
		attrs = append(attrs, "templates", r.intake.Templates(), "templates_unclassified", r.intake.Waiting())
	}
	r.log.Info("summary", attrs...)
	r.summary = summaryState{at: now, counters: cur}
}

func key(s sample) string {
	var b strings.Builder
	b.WriteString(s.name)
	for _, k := range slices.Sorted(maps.Keys(s.labels)) {
		b.WriteString("|" + k + "=" + s.labels[k])
	}
	return b.String()
}

func matches(labels, match map[string]string) bool {
	for k, v := range match {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// logHealth logs when health changes: WARN when it fails, NOTICE when it recovers. err is health's current answer.
func (r *Runner) logHealth(err error) {
	r.mu.Lock()
	changed := (err != nil) != r.unhealthy
	r.unhealthy = err != nil
	r.mu.Unlock()
	if !changed {
		return
	}
	if err != nil {
		r.log.Warn("health failing", "reason", err)
		return
	}
	r.log.Log(context.Background(), logging.LevelNotice, "health recovered")
}
