package runner

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/tempo"
)

const (
	// settleFor is how long a new candidate waits before triage, so the signals that belong with it can join.
	settleFor = 3 * time.Minute
	// retryTriage is how long a failed triage waits before it's tried again.
	retryTriage = 5 * time.Minute
)

// pendingTriage is a candidate waiting for triage.
type pendingTriage struct {
	due, first time.Time
	inflight   bool
	// attempts counts triages started, for the log.
	attempts int
	// found links the triage's trace to the evaluation that opened the candidate.
	found trace.Link
}

// startWorker sets up the LLM's work: template classification when there are log scopes, and triage.
func (r *Runner) startWorker(ctx context.Context, eps *conn.Endpoints) error {
	cfg := r.cfg
	client, err := llm.New(cfg.LLM, r.clk)
	if err != nil {
		return err
	}
	client.Log = r.logs.llm
	client.Observe = r.m.observeLLM
	red, err := redact.ForScopes(cfg.Scopes)
	if err != nil {
		return err
	}
	card := ""
	if cfg.SystemCard != "" {
		b, err := os.ReadFile(cfg.SystemCard)
		if err != nil {
			return err
		}
		card = string(b)
	}
	var ams []*alertmanager.Client
	for _, ep := range eps.Alertmanagers {
		ams = append(ams, alertmanager.New(ep))
	}
	w := newWorker()
	if r.intake != nil {
		w.classifier = agent.NewClassifier(client, cfg.LLM, red)
		w.classifier.Log = r.logs.classify
	}
	tools := &agent.Tools{Sources: r.sources, Scopes: cfg.Scopes, Alertmanagers: ams, Now: r.clk.Now, Location: cfg.Location}
	if r.logsQ != nil {
		tools.Lines = r.logsQ
	}
	if eps.Tempo != nil {
		tools.Tempo = tempo.New(eps.Tempo)
	}
	w.triager = agent.NewTriager(client, cfg.LLM, tools, red, card)
	w.triager.Log = r.logs.triage
	w.builder = &agent.Builder{
		Sources: r.sources, Alertmanagers: ams, Redact: red, Location: cfg.Location, Past: r.past, Log: r.logs.triage,
		Self: r.load, SelfBackends: selfBackends(cfg), Split: r.engine.Split, Scopes: cfg.Scopes,
	}
	if r.logsQ != nil {
		w.builder.Lines = r.logsQ
	}
	w.maxLLM = cfg.Notify.Alertmanager.LLMMaxSeverity
	r.work = w
	r.notifier = finding.NewNotifier(ams, cfg.Notify.Alertmanager)
	r.notifier.Links = r.alertLinks
	// The worker's traces are its own, not the start's.
	go w.run(trace.ContextWithSpanContext(ctx, trace.SpanContext{}))
	r.logs.triage.Info("triaging candidates", "model", w.triager.Model(), "shadow", cfg.Notify.Shadow)
	return nil
}

// selfBackends describes the backends Detective queries, for the evidence of its own load: what each is and where.
func selfBackends(cfg *config.Config) map[string]string {
	out := map[string]string{}
	for name, s := range map[string]*config.Source{query.BackendPrometheus: cfg.Sources.Prometheus, query.BackendLoki: cfg.Sources.Loki} {
		what := map[string]string{query.BackendPrometheus: "the metrics store", query.BackendLoki: "Loki"}[name]
		switch {
		case s == nil:
			continue
		case s.ViaGrafana() && cfg.Sources.Grafana != nil:
			out[name] = what + " through Grafana at " + host(cfg.Sources.Grafana.URL)
		default:
			out[name] = what + " at " + host(s.URL)
		}
	}
	return out
}

// host is a URL's host, or the URL when it has none.
func host(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// past gives the evidence pack the earlier findings for a problem.
func (r *Runner) past(ctx context.Context, fingerprint string, limit int) ([]agent.Past, error) {
	fs, err := r.st.PastFindings(ctx, correlate.Related(fingerprint), r.clk.Now(), limit)
	if err != nil {
		return nil, err
	}
	out := make([]agent.Past, 0, len(fs))
	for _, f := range fs {
		out = append(out, agent.Past{
			Start: f.Start, Detector: correlate.Detector(f.Fingerprint), Verdict: f.Verdict.Verdict, Severity: f.Verdict.Severity,
			Title: f.Verdict.Title, Feedback: f.Feedback,
		})
	}
	return out, nil
}

// triage applies the verdicts that came back and hands the worker the candidates whose time has come.
func (r *Runner) triage(ctx context.Context, now time.Time, open, closed []correlate.Candidate) {
	if r.work == nil {
		return
	}
	for done := false; !done; {
		select {
		case t := <-r.work.triaged:
			r.applyVerdict(ctx, t, open, now)
		default:
			done = true
		}
	}
	known := map[string]correlate.Candidate{}
	for _, c := range append(slices.Clone(open), closed...) {
		known[c.ID] = c
	}
	for id, p := range r.pending {
		c, ok := known[id]
		if !ok {
			c, ok = r.lastSeen[id]
		}
		if !ok || p.inflight || now.Before(p.due) {
			continue
		}
		p.inflight = true
		p.attempts++
		r.logs.triage.DebugContext(ctx, "triage sent to the LLM worker", "candidate", id, "attempt", p.attempts, "signals", len(c.Signals))
		r.work.triage <- triageJob{candidate: c, others: open, at: now, found: p.found}
	}
	for _, c := range append(slices.Clone(open), closed...) {
		r.lastSeen[c.ID] = c
	}
	// Keep snapshots only of candidates still open or waiting for triage.
	isOpen := map[string]bool{}
	for _, c := range open {
		isOpen[c.ID] = true
	}
	for id := range r.lastSeen {
		if r.pending[id] == nil && !isOpen[id] {
			delete(r.lastSeen, id)
		}
	}
}

// applyVerdict turns a triage into a finding: stored, shown on the candidate's annotation and, outside shadow mode,
// sent to Alertmanager when it's worth it.
func (r *Runner) applyVerdict(ctx context.Context, t triaged, open []correlate.Candidate, now time.Time) {
	id := t.candidate.ID
	p := r.pending[id]
	if p == nil {
		return
	}
	p.inflight = false
	usage := agent.Usage{}
	if t.cs != nil {
		usage = t.cs.Usage
	}
	r.m.llmUsage("triage", usage, t.err)
	if t.err != nil {
		if now.Sub(p.first) < finding.TriageWindow {
			p.due = now.Add(retryTriage)
			r.logs.triage.WarnContext(ctx, "triage", "candidate", id, "attempt", p.attempts, "err", t.err, "retry", p.due.UTC())
			return
		}
		r.logs.triage.ErrorContext(ctx, "triage given up", "candidate", id, "attempts", p.attempts, "waited", now.Sub(p.first).Round(time.Minute),
			"err", t.err)
		t.cs = &agent.Case{Candidate: id, Verdict: &agent.Verdict{
			Verdict: "untriaged", Severity: "info", Confidence: "low", Title: t.candidate.Title, Summary: "The LLM couldn't be reached: " + t.err.Error(),
		}}
	}
	delete(r.pending, id)
	c := t.candidate
	if i := slices.IndexFunc(open, func(o correlate.Candidate) bool { return o.ID == id }); i >= 0 {
		c = open[i]
	} else if last, ok := r.lastSeen[id]; ok {
		c = last
	}
	f := finding.New(c, t.cs)
	if t.span.IsValid() && t.span.IsSampled() {
		f.TraceID = t.span.TraceID().String()
	}
	notifiable := f.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity)
	if notifiable {
		r.summary.wouldNotify++
	}
	switch {
	case !notifiable || r.cfg.Notify.Shadow:
	case !r.withinDailyLimit(now):
		r.logs.notify.Log(ctx, logging.LevelNotice, "held back by the daily cap", "finding", f.Short(), "severity", f.Verdict.Severity,
			"max_per_day", r.cfg.Notify.Alertmanager.MaxPerDay)
	default:
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(ctx, f, now)}); err != nil {
			r.m.notifications.WithLabelValues("error").Inc()
			r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err)
		} else {
			f.Notified = true
			r.notifiedOn = append(r.notifiedOn, now)
			r.m.notifications.WithLabelValues("ok").Inc()
			r.logs.notify.Log(ctx, logging.LevelNotice, "notified", "finding", f.Short(), "severity", f.Verdict.Severity, "title", f.Verdict.Title)
		}
	}
	if err := r.st.SaveFinding(ctx, f, t.cs, now); err != nil {
		r.logs.store.WarnContext(ctx, "store", "finding", f.Short(), "err", err)
	}
	r.m.findings.WithLabelValues(f.Verdict.Verdict, f.Verdict.Severity).Inc()
	// A finding that notifies, or would outside shadow mode, is the significant kind.
	level := slog.LevelInfo
	if notifiable {
		level = logging.LevelNotice
	}
	// The finding's log line belongs to its triage's trace.
	r.logs.triage.Log(trace.ContextWithSpanContext(ctx, t.span), level, "finding", "id", f.Short(), "candidate", id, "verdict", f.Verdict.Verdict, "severity", f.Verdict.Severity,
		"confidence", f.Verdict.Confidence, "notified", f.Notified, "would_notify", notifiable, "title", f.Verdict.Title,
		"tool_calls", t.cs.ToolCalls, "problems", len(f.Problems), "llm_requests", t.cs.Usage.Requests,
		"tokens", t.cs.Usage.PromptTokens+t.cs.Usage.CompletionTokens, "triage_duration", t.took.Round(time.Second), "attempts", p.attempts)
	if c.Open() {
		r.findings[id] = &f
	}
	if a, ok := r.annIDs[id]; ok {
		r.annotateWith(ctx, c, a, &f)
	}
}

// withinDailyLimit reports whether another notification fits under max_per_day.
func (r *Runner) withinDailyLimit(now time.Time) bool {
	limit := r.cfg.Notify.Alertmanager.MaxPerDay
	r.notifiedOn = slices.DeleteFunc(r.notifiedOn, func(t time.Time) bool { return now.Sub(t) > 24*time.Hour })
	return limit <= 0 || len(r.notifiedOn) < limit
}

// resend keeps notified open findings firing in Alertmanager.
func (r *Runner) resend(ctx context.Context, now time.Time) {
	var alerts []alertmanager.Alert
	for _, f := range r.findings {
		if f.Notified {
			alerts = append(alerts, r.notifier.Alert(ctx, *f, now))
		}
	}
	if err := r.notifier.Send(ctx, alerts); err != nil {
		r.logs.notify.WarnContext(ctx, "alertmanager", "err", err)
		return
	}
	if len(alerts) > 0 {
		r.logs.notify.DebugContext(ctx, "notifications resent", "findings", len(alerts))
	}
}

// endFinding resolves the finding of a candidate that closed or was folded into another.
func (r *Runner) endFinding(ctx context.Context, id string, end, now time.Time) {
	f := r.findings[id]
	if f == nil {
		return
	}
	delete(r.findings, id)
	f.End = end
	if f.Notified {
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(ctx, *f, now)}); err != nil {
			r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err)
		} else {
			r.logs.notify.Log(ctx, logging.LevelNotice, "notification resolved", "finding", f.Short(), "end", end.UTC())
		}
	}
	if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
		r.logs.store.WarnContext(ctx, "store", "finding", f.Short(), "err", err)
	}
}
