package runner

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/store"
)

const (
	// settleFor is how long a new candidate waits before triage, so the signals that belong with it can join.
	settleFor = 3 * time.Minute
	// retryTriage is how long a failed triage waits before it's tried again.
	retryTriage = 5 * time.Minute
	// untriagedAfter is when a candidate the LLM couldn't triage is given up on, as untriaged.
	untriagedAfter = 6 * time.Hour
	// feedbackEvery is how often annotations are read for feedback tags.
	feedbackEvery = 5 * time.Minute
	// feedbackDays is how far back feedback tags are looked for.
	feedbackDays = 7
)

// pendingTriage is a candidate waiting for triage.
type pendingTriage struct {
	due, first time.Time
	inflight   bool
}

// startWorker sets up the LLM's work: template classification when there are log scopes, and triage.
func (r *Runner) startWorker(ctx context.Context, eps *conn.Endpoints) error {
	cfg := r.cfg
	client, err := llm.New(cfg.LLM, r.clk)
	if err != nil {
		return err
	}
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
	}
	tools := &agent.Tools{Sources: r.sources, Scopes: cfg.Scopes, Alertmanagers: ams, Now: r.clk.Now, Location: cfg.Location}
	if r.logsQ != nil {
		tools.Lines = r.logsQ
	}
	if eps.Tempo != nil {
		tools.Tempo = tempo.New(eps.Tempo)
	}
	w.triager = agent.NewTriager(client, cfg.LLM, tools, red, card)
	w.builder = &agent.Builder{Sources: r.sources, Alertmanagers: ams, Redact: red, Location: cfg.Location, Past: r.past}
	w.maxLLM = cfg.Notify.Alertmanager.LLMMaxSeverity
	r.work = w
	r.notifier = finding.NewNotifier(ams, cfg.Notify.Alertmanager)
	go w.run(ctx)
	r.log.Info("triaging candidates", "model", w.triager.Model(), "shadow", cfg.Notify.Shadow)
	return nil
}

// past gives the evidence pack the earlier findings for a problem.
func (r *Runner) past(ctx context.Context, fingerprint string, limit int) ([]agent.Past, error) {
	fs, err := r.st.PastFindings(ctx, fingerprint, r.clk.Now(), limit)
	if err != nil {
		return nil, err
	}
	out := make([]agent.Past, 0, len(fs))
	for _, f := range fs {
		out = append(out, agent.Past{Start: f.Start, Verdict: f.Verdict.Verdict, Severity: f.Verdict.Severity, Title: f.Verdict.Title, Feedback: f.Feedback})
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
		r.work.triage <- triageJob{candidate: c, others: open, at: now}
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
		if now.Sub(p.first) < untriagedAfter {
			p.due = now.Add(retryTriage)
			r.log.Warn("triage", "candidate", id, "err", t.err, "retry", p.due)
			return
		}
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
	if f.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity) && !r.cfg.Notify.Shadow && r.withinDailyLimit(now) {
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(f, now)}); err != nil {
			r.m.notifications.WithLabelValues("error").Inc()
			r.log.Warn("alertmanager", "finding", f.Short(), "err", err)
		} else {
			f.Notified = true
			r.notifiedOn = append(r.notifiedOn, now)
			r.m.notifications.WithLabelValues("ok").Inc()
		}
	}
	if err := r.st.SaveFinding(ctx, f, t.cs, now); err != nil {
		r.log.Warn("store", "finding", f.Short(), "err", err)
	}
	r.m.findings.WithLabelValues(f.Verdict.Verdict, f.Verdict.Severity).Inc()
	r.log.Info("finding", "id", f.Short(), "candidate", id, "verdict", f.Verdict.Verdict, "severity", f.Verdict.Severity,
		"confidence", f.Verdict.Confidence, "notified", f.Notified, "title", f.Verdict.Title, "tool_calls", t.cs.ToolCalls)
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
			alerts = append(alerts, r.notifier.Alert(*f, now))
		}
	}
	if err := r.notifier.Send(ctx, alerts); err != nil {
		r.log.Warn("alertmanager", "err", err)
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
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(*f, now)}); err != nil {
			r.log.Warn("alertmanager", "finding", f.Short(), "err", err)
		}
	}
	if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
		r.log.Warn("store", "finding", f.Short(), "err", err)
	}
}

// readFeedback records the feedback people gave by tagging a finding's annotation in Grafana.
func (r *Runner) readFeedback(ctx context.Context, now time.Time) {
	if r.grafana == nil || now.Sub(r.feedbackAt) < feedbackEvery {
		return
	}
	r.feedbackAt = now
	as, err := r.grafana.Annotations(ctx, now.AddDate(0, 0, -feedbackDays), now, 1000)
	if err != nil {
		r.log.Warn("feedback", "err", err)
		return
	}
	for _, a := range as {
		var given string
		for _, tag := range a.Tags {
			if fb, ok := strings.CutPrefix(tag, "detective:"); ok && slices.Contains(finding.Feedbacks, fb) {
				given = fb
			}
		}
		if given == "" {
			continue
		}
		id, err := r.st.CandidateByAnnotation(ctx, a.ID)
		if err != nil {
			continue
		}
		f, _, err := r.st.Finding(ctx, id)
		if err != nil || f.Feedback == given {
			continue
		}
		if err := r.st.SetFeedback(ctx, id, given, "from a Grafana tag", now); err == nil {
			r.m.feedback.WithLabelValues(given).Inc()
			r.log.Info("feedback", "finding", f.Short(), "feedback", given)
		}
	}
}

// api serves findings and feedback from the store, for /api.
type api struct{ r *Runner }

func (a api) Findings(ctx context.Context, since time.Duration) ([]finding.Finding, error) {
	now := a.r.clk.Now()
	return a.r.st.Findings(ctx, now.Add(-since), now.Add(time.Minute), 1000)
}

func (a api) Finding(ctx context.Context, id string) (finding.Finding, any, error) {
	f, cs, err := a.r.st.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return f, nil, server.ErrNotFound
	}
	return f, cs, err
}

func (a api) Feedback(ctx context.Context, id, feedback, note string) error {
	f, _, err := a.r.st.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return server.ErrNotFound
	}
	if err != nil {
		return err
	}
	a.r.m.feedback.WithLabelValues(feedback).Inc()
	return a.r.st.SetFeedback(ctx, f.ID, feedback, note, a.r.clk.Now())
}
