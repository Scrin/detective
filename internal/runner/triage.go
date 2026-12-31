package runner

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/tracing"
)

const (
	// settleFor is how long a triage waits after the last signal joined its candidate, so the signals that belong
	// together are judged together; settleUpTo caps the wait, from when the candidate opened or grew.
	settleFor  = 3 * time.Minute
	settleUpTo = 15 * time.Minute
	// retryTriage is how long a failed triage waits before it's tried again.
	retryTriage = 5 * time.Minute
	// rejudgeEvery spaces a candidate's judgements, unless a critical signal joined; maxJudgements caps them: the
	// first triage and three more.
	rejudgeEvery  = 30 * time.Minute
	maxJudgements = 4
	// untriagedAfter is how long a candidate critical on its own evidence waits for its first triage before it
	// notifies without one.
	untriagedAfter = 30 * time.Minute
)

// pendingTriage is a candidate waiting for triage, or for judging again after signals joined it.
type pendingTriage struct {
	// first is when the candidate opened, or when it grew for a judgement again. wanted is when its triage was meant
	// to start, after the waits planned for its signals to settle and between judgements: due, before any retry put
	// it back. How long a triage waits for the LLM counts from wanted.
	due, first, wanted time.Time
	inflight           bool
	// attempts counts triages started, for the log.
	attempts int
	// found links the triage's trace to the evaluation that opened the candidate.
	found trace.Link
	// signals is how many signals that hold a triage back (settling) the candidate had when due was last set, so a
	// join can put it back.
	signals int
	// again is set when the candidate has a finding already, and is judged again; recheck too when that's because
	// its alert has fired notify.alertmanager.rejudge_after since the last judgement (queueRechecks).
	again, recheck bool
}

// late is how long the triage has waited past the time it was meant to start; 0 before then.
func (p *pendingTriage) late(now time.Time) time.Duration { return max(0, now.Sub(p.wanted)) }

// seal stops candidate id taking new signals once its finding has had all its judgements, as a signal that joined
// would never be judged; see correlate.Candidate.Sealed.
func (r *Runner) seal(ctx context.Context, id string, judgements int) {
	if judgements >= maxJudgements && r.corr.Seal(id) {
		r.m.sealed.Inc()
		r.logs.triage.InfoContext(ctx, "candidate sealed", "candidate", id, "judgements", judgements)
	}
}

// startWorker sets up the LLM's work: template classification when there are log scopes, and triage.
func (r *Runner) startWorker(ctx context.Context, eps *conn.Endpoints, observe query.Observer) error {
	cfg := r.cfg
	client, err := llm.New(cfg.LLM, r.clk)
	if err != nil {
		return err
	}
	client.Log = r.logs.llm
	client.Observe = r.m.observeLLM
	client.Paced = r.m.paced
	red := r.red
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
	tools := &agent.Tools{Sources: r.sources, Scopes: cfg.Scopes, Alertmanagers: ams, Now: r.clk.Now, Location: cfg.Location, Redact: red}
	if r.logsQ != nil {
		tools.Lines = r.logsQ
	}
	if eps.Tempo != nil {
		tools.Tempo = tempo.New(eps.Tempo)
	}
	w.triager = agent.NewTriager(client, cfg.LLM, tools, red, card)
	w.triager.Log = r.logs.triage
	w.triager.Observer = r.m
	r.m.llmInfo.WithLabelValues(cfg.LLM.Model, cfg.LLM.ClassifyModel, w.triager.PromptName()).Set(1)
	r.m.zeroTriage(w.triager.PromptName(), tools.Definitions())
	r.setupInfo.Prompt = w.triager.PromptName()
	w.builder = &agent.Builder{
		Sources: r.sources, Alertmanagers: ams, Redact: red, Location: cfg.Location, Past: r.past, Log: r.logs.triage,
		Self: r.load, SelfBackends: agent.SelfBackends(cfg), Split: r.engine.Split, Boots: r.engine.Boots, Scopes: cfg.Scopes,
		Missing:    func(item string) { r.m.evidenceMissing.WithLabelValues(item).Inc() },
		KnownNoise: r.knownNoise,
	}
	w.packed = r.m.packed
	if r.logsQ != nil {
		w.builder.Lines = r.logsQ
	}
	if tools.Tempo != nil {
		w.builder.Traces = tools.Tempo
		spans := query.NewTraces(tools.Tempo)
		spans.Observe, spans.Log = observe, r.logs.query
		w.builder.Spans = spans
	}
	w.maxLLM = cfg.Notify.Alertmanager.LLMMaxSeverity
	r.work = w
	r.notifier = finding.NewNotifier(ams, cfg.Notify.Alertmanager)
	r.notifier.Links = r.alertLinks
	r.notifier.Posted = func(alertmanager string, err error) {
		r.m.posted(alertmanager, err)
		p := lastPost{at: r.clk.Now()}
		if err != nil {
			p.err = err.Error()
		}
		if r.amPosts == nil {
			r.amPosts = map[string]lastPost{}
		}
		r.amPosts[alertmanager] = p
	}
	// The worker's traces are its own, not the start's.
	go w.run(trace.ContextWithSpanContext(ctx, trace.SpanContext{}))
	r.logs.triage.Info("triaging candidates", "model", w.triager.Model(), "shadow", cfg.Notify.Shadow)
	return nil
}

// past gives the evidence pack the earlier findings for a problem: the latest a person gave feedback on, which newer
// ones don't push out, and the latest others.
func (r *Runner) past(ctx context.Context, c correlate.Candidate, judged, others int) ([]agent.Past, error) {
	same, now := correlate.Related(c.Fingerprint), r.clk.Now()
	// One more of each than wanted: c's own may be among them.
	marked, err := r.st.FindingsWithFeedback(ctx, same, now, judged+1)
	if err != nil {
		return nil, err
	}
	rest, err := r.st.FindingsWithoutFeedback(ctx, same, now, others+1)
	if err != nil {
		return nil, err
	}
	own := func(f finding.Finding) bool { return f.ID == c.ID }
	marked, rest = slices.DeleteFunc(marked, own), slices.DeleteFunc(rest, own)
	var out []agent.Past
	for _, f := range append(marked[:min(len(marked), judged)], rest[:min(len(rest), others)]...) {
		out = append(out, agent.Past{
			Start: f.Start, Detector: correlate.Detector(f.Fingerprint), Verdict: f.Verdict.Verdict, Severity: f.Verdict.Severity,
			Title: f.Verdict.Title, Feedback: f.Feedback, Note: f.FeedbackNote,
		})
	}
	return out, nil
}

// triage applies the verdicts that came back and hands the worker the candidates whose time has come.
func (r *Runner) triage(ctx context.Context, now time.Time, open, closed []correlate.Candidate) {
	if r.work == nil {
		return
	}
	// Before the verdicts: one that comes back as its candidate closes is about the candidate as it ended.
	for _, c := range append(slices.Clone(open), closed...) {
		r.lastSeen[c.ID] = c
	}
	for done := false; !done; {
		select {
		case t := <-r.work.triaged:
			r.applyVerdict(ctx, t, open, now)
		default:
			done = true
		}
	}
	r.watchGrowth(ctx, now, open)
	r.queueRechecks(ctx, now, open)
	r.releaseHeld(ctx, now, open)
	r.notifyUntriaged(ctx, now, open)
	for id, p := range r.pending {
		c, ok := r.lastSeen[id]
		if !ok || p.inflight || now.Before(p.due) {
			continue
		}
		job := triageJob{candidate: c, others: open, at: now, found: p.found}
		if p.again {
			again, n, err := r.again(ctx, c, p.recheck)
			if err != nil {
				r.storeFailed(ctx, "read", err, "candidate", id)
				continue
			}
			if again == nil {
				delete(r.pending, id)
				continue
			}
			job.again, job.judgement = again, n
		}
		p.inflight = true
		p.attempts++
		if p.attempts == 1 {
			r.m.triageWait.WithLabelValues(judgementKind(p)).Observe(now.Sub(p.first).Seconds())
		}
		r.logs.triage.DebugContext(ctx, "triage sent to the LLM worker", "candidate", id, "attempt", p.attempts, "signals", len(c.Signals),
			"judgement", max(job.judgement, 1))
		r.work.triage <- job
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

// watchGrowth keeps the triage of a candidate whose signals are still joining waiting, and queues a candidate
// that has a finding to be judged again when signals it didn't have joined it.
func (r *Runner) watchGrowth(ctx context.Context, now time.Time, open []correlate.Candidate) {
	for _, c := range open {
		f := r.findings[c.ID]
		if p := r.pending[c.ID]; p != nil {
			if !p.inflight {
				r.settle(p, c, f, now)
			}
			continue
		}
		if f == nil {
			continue
		}
		if len(f.Signals) == 0 {
			// A finding from before judgements recorded what they saw: take it as having seen what's there now.
			f.Signals = finding.SignalIDs(c)
			continue
		}
		added := addedSignals(c, f.Signals)
		if len(added) == 0 {
			continue
		}
		if f.CountedJudgements() >= maxJudgements {
			r.seal(ctx, c.ID, f.CountedJudgements())
			if r.capped[c.ID] != len(added) {
				r.capped[c.ID] = len(added)
				r.m.rejudgements.WithLabelValues("capped").Inc()
				r.logs.triage.InfoContext(ctx, "rejudgement capped", "candidate", c.ID, "finding", f.Short(), "judgements", f.Judgements(),
					"signals_added", len(added))
			}
			continue
		}
		due := now.Add(settleFor)
		critical := criticalAmong(c, added)
		// An alert that joined is judged after the usual settle, not rejudgeEvery: someone is waiting on it.
		if critical {
			due = now
		} else if next := f.JudgedAt.Add(rejudgeEvery); due.Before(next) && !slices.ContainsFunc(added, isAlertSignal) {
			due = next
		}
		link, _ := tracing.LinkTo(ctx)
		r.pending[c.ID] = &pendingTriage{due: due, first: now, wanted: due, found: link, signals: settling(c), again: true}
		r.logs.triage.DebugContext(ctx, "rejudgement queued", "candidate", c.ID, "finding", f.Short(), "signals_added", len(added),
			"critical", critical, "due", due.UTC())
	}
}

// queueRechecks queues a judgement again of each open finding whose alert has fired notify.alertmanager.rejudge_after
// since its last judgement, when none is coming already: is it still worth someone's attention? Judged otherwise, its
// alert is resolved (notify). In shadow mode, the alerts that would be firing are checked too.
func (r *Runner) queueRechecks(ctx context.Context, now time.Time, open []correlate.Candidate) {
	after := time.Duration(r.cfg.Notify.Alertmanager.RejudgeAfter)
	if after <= 0 {
		return
	}
	for _, c := range open {
		f := r.findings[c.ID]
		if f == nil || !f.Firing() || r.pending[c.ID] != nil {
			continue
		}
		last := f.JudgedAt
		if last.IsZero() {
			last = f.Start
		}
		if now.Sub(last) < after {
			continue
		}
		link, _ := tracing.LinkTo(ctx)
		r.pending[c.ID] = &pendingTriage{due: now, first: now, wanted: now, found: link, signals: settling(c), again: true, recheck: true}
		r.logs.triage.InfoContext(ctx, "recheck queued", "candidate", c.ID, "finding", f.Short(), "judged", last.UTC(),
			"judgement", f.Judgements()+1)
	}
}

// settling counts c's signals that put its triage back as they join: all but those that only join, such as the
// learned models' and alerts beyond alerts.max_per_day, which add evidence but don't hold a judgement back, so a
// candidate on a busy host is judged when its own signals have settled, not 15 minutes on.
func settling(c correlate.Candidate) int {
	n := 0
	for _, s := range c.Signals {
		if !s.JoinOnly {
			n++
		}
	}
	return n
}

// settle puts a waiting triage back while signals keep joining its candidate, up to settleUpTo after it opened or
// grew. A critical signal doesn't wait: a candidate judged for the first time keeps its due time, and one judged
// again goes now.
func (r *Runner) settle(p *pendingTriage, c correlate.Candidate, f *finding.Finding, now time.Time) {
	n := settling(c)
	if n == p.signals {
		return
	}
	p.signals = n
	switch {
	case p.again && f != nil && criticalAmong(c, addedSignals(c, f.Signals)):
		p.due, p.wanted = now, now
		return
	case !p.again && c.Critical:
		return
	}
	want := now.Add(settleFor)
	if limit := p.first.Add(settleUpTo); want.After(limit) {
		want = limit
	}
	if want.After(p.due) {
		p.due, p.wanted = want, want
	}
}

// again is what judging candidate c again needs, from its finding as stored, with the feedback given since: the
// earlier judgement's time and feedback, the signals that joined since, and the number the new judgement gets. It's
// nil when no signal joined after all, unless it's a recheck of an alert firing long.
func (r *Runner) again(ctx context.Context, c correlate.Candidate, recheck bool) (*agent.Again, int, error) {
	f, err := r.st.FindingOf(ctx, c.ID)
	if err != nil {
		return nil, 0, err
	}
	if len(f.Signals) == 0 {
		if mem := r.findings[c.ID]; mem != nil {
			f.Signals = mem.Signals
		}
	}
	added := addedSignals(c, f.Signals)
	if len(added) == 0 && !recheck {
		return nil, 0, nil
	}
	since := f.JudgedAt
	if since.IsZero() {
		since = f.Start
	}
	return &agent.Again{Since: since, Added: added, Feedback: f.Feedback, Note: f.FeedbackNote, Recheck: recheck}, f.Judgements() + 1, nil
}

// addedSignals are the IDs of c's signals that aren't among judged, each once.
func addedSignals(c correlate.Candidate, judged []string) []string {
	var out []string
	for _, id := range finding.SignalIDs(c) {
		if !slices.Contains(judged, id) {
			out = append(out, id)
		}
	}
	return out
}

// criticalAmong reports whether any of c's signals with one of ids is critical.
func criticalAmong(c correlate.Candidate, ids []string) bool {
	return slices.ContainsFunc(c.Signals, func(s detect.Signal) bool { return s.Critical && slices.Contains(ids, s.ID) })
}

// applyVerdict turns a triage into a finding: stored, shown on the candidate's annotation and, outside shadow mode,
// sent to Alertmanager when it's worth it. A judgement again replaces the finding's verdict and keeps the one before
// among its earlier judgements.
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
	r.llmResult("triage", t.err, now)
	r.lastTriage = &LastTriage{At: now, Seconds: t.took.Seconds(), ShortID: correlate.ShortID(id)}
	if t.err != nil {
		r.lastTriage.Error = t.err.Error()
	}
	observe(trace.ContextWithSpanContext(ctx, t.span), r.m.triageSeconds.WithLabelValues(judgementKind(p)), t.took)
	// The finding this judgement follows: an earlier judgement, or one made without the LLM while the candidate
	// was critical and untriaged. It's in the store when the candidate has ended since.
	prev := r.findings[id]
	if prev == nil {
		stored, err := r.st.FindingOf(ctx, id)
		switch {
		case err == nil:
			prev = &stored
		case p.again || !errors.Is(err, store.ErrNotFound):
			r.storeFailed(ctx, "read", err, "candidate", id)
			if p.again {
				delete(r.pending, id)
				return
			}
		}
	}
	if t.err != nil {
		if now.Sub(p.first) < finding.TriageWindow {
			p.due = now.Add(retryTriage)
			r.logs.triage.WarnContext(ctx, "triage", "candidate", id, "attempt", p.attempts, "err", t.err, "retry", p.due.UTC())
			return
		}
		r.logs.triage.ErrorContext(ctx, "triage given up", "candidate", id, "attempts", p.attempts, "waited", now.Sub(p.first).Round(time.Minute),
			"err", t.err, "judgement", max(t.judgement, 1))
		if prev != nil {
			// The earlier verdict stands; the signals it missed count as seen, so they aren't queued again at once.
			delete(r.pending, id)
			prev.Signals = finding.SignalIDs(t.candidate)
			if p.again {
				r.m.rejudgements.WithLabelValues("failed").Inc()
			}
			return
		}
		t.cs = &agent.Case{Candidate: id, Verdict: &agent.Verdict{
			Verdict: finding.VerdictUntriaged, Severity: "info", Confidence: "low", Title: t.candidate.Title, Summary: "The LLM couldn't be reached: " + t.err.Error(),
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
	f.Suppressed = r.quieted(c)
	r.lastTriage.Verdict, r.lastTriage.Severity = f.Verdict.Verdict, f.Verdict.Severity
	if t.span.IsValid() && t.span.IsSampled() {
		f.TraceID = t.span.TraceID().String()
	}
	f.Judgement, f.JudgedAt, f.Signals = 1, now, finding.SignalIDs(t.candidate)
	if prev != nil {
		f.Judgement = prev.Judgements() + 1
		f.Added = slices.DeleteFunc(slices.Clone(f.Signals), func(s string) bool { return slices.Contains(prev.Signals, s) })
		f.CarryAlert(*prev)
		f.Recheck, f.Rechecks = p.recheck, prev.Rechecks
		if p.recheck {
			f.Rechecks++
		}
	}
	notifiable := f.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity)
	if notifiable && (prev == nil || !prev.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity)) {
		r.summary.wouldNotify++
	}
	r.notify(ctx, &f, now)
	var err error
	if prev != nil {
		err = r.st.Rejudged(ctx, f, t.cs, now)
	} else {
		err = r.st.SaveFinding(ctx, f, t.cs, now)
	}
	kind := judgementKind(p)
	if p.again {
		r.m.rejudgements.WithLabelValues("done").Inc()
		if prev != nil {
			r.m.rejudged(prev.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity), notifiable)
		}
	} else {
		r.m.findings.WithLabelValues(f.Verdict.Verdict, f.Verdict.Severity).Inc()
	}
	r.m.judged(f, kind, r.cfg.Notify.Alertmanager.MinSeverity)
	if err != nil {
		r.storeFailed(ctx, "finding", err, "finding", f.Short())
	}
	r.seal(ctx, id, f.CountedJudgements())
	// A finding that notifies, or would outside shadow mode, is the significant kind.
	level := slog.LevelInfo
	if notifiable {
		level = logging.LevelNotice
	}
	attrs := []any{
		"id", f.Short(), "candidate", id, "verdict", f.Verdict.Verdict, "severity", f.Verdict.Severity,
		"confidence", f.Verdict.Confidence, "notified", f.Notified, "would_notify", notifiable, "title", f.Verdict.Title,
		"tool_calls", t.cs.ToolCalls, "problems", len(f.Problems), "llm_requests", t.cs.Usage.Requests,
		"tokens", t.cs.Usage.PromptTokens + t.cs.Usage.CompletionTokens, "triage_duration", t.took.Round(time.Second), "attempts", p.attempts,
		"judgement", f.Judgement,
	}
	if prev != nil {
		attrs = append(attrs, "signals_added", len(f.Added), "was_verdict", prev.Verdict.Verdict, "was_severity", prev.Verdict.Severity,
			"recheck", f.Recheck)
	}
	// The finding's log line belongs to its triage's trace.
	r.logs.triage.Log(trace.ContextWithSpanContext(ctx, t.span), level, "finding", attrs...)
	if c.Open() {
		r.findings[id] = &f
	}
	if a, ok := r.annIDs[id]; ok {
		r.annotateWith(ctx, c, a, &f)
	} else if w := r.unwritten[id]; w != nil {
		w.f = &f
	}
}

// judgementKind is the kind of p's judgement for metrics: first; again, after signals joined; or recheck, of an
// alert firing long.
func judgementKind(p *pendingTriage) string {
	switch {
	case p.recheck:
		return "recheck"
	case p.again:
		return "again"
	}
	return "first"
}

// notify sends finding f to Alertmanager when it qualifies, outside shadow mode: a finding whose alert is out has it
// moved to f's verdict; another is sent within max_per_day, again when its alert ended early. A send that fails is
// tried again each evaluation (sendUnsent). An alert that fires is resolved when f doesn't qualify, or isn't more
// severe than what a person marked noise. In shadow mode nothing new is sent, and f records the alert that would
// have been.
func (r *Runner) notify(ctx context.Context, f *finding.Finding, now time.Time) {
	decide := func(d string) { r.m.notifyDecisions.WithLabelValues(d).Inc() }
	// Its alert fires, or ended with its candidate: either way, it's moved to f's verdict.
	out := f.Notified && (f.AlertEnd.IsZero() || !f.End.IsZero())
	switch why := f.Unnotifiable(r.cfg.Notify.Alertmanager.MinSeverity); {
	case why != "":
		decide(why)
		if f.Firing() && f.Recheck {
			r.unalert(ctx, f, now, finding.AlertRechecked)
		} else if f.Firing() {
			r.unalert(ctx, f, now, finding.AlertRejudged)
		}
	case f.HeldForNoise():
		decide("noise")
		if f.Firing() {
			r.unalert(ctx, f, now, finding.AlertNoise)
		}
	case holdsAlerts(f) && !out && !f.Firing() && r.alertsCover(f):
		decide("enriched") // the person has an alert as urgent; its enrichment says what's behind it
	case r.cfg.Notify.Shadow:
		decide("shadow")
		r.corr.MarkNotified(f.ID) // as it would be live, so a shadow run folds candidates as a live one would
		v := f.Verdict
		f.Alerted = &v
		if !f.Firing() {
			f.AlertStart, f.AlertEnd, f.AlertEndReason = now, time.Time{}, ""
		}
	case out:
		decide("changed")
		r.realert(ctx, f, now)
	case !r.withinDailyLimit(now):
		decide("daily_cap")
		if !f.HeldByCap() {
			f.HeldBack = now // it notifies when the cap has room, if it still qualifies (sendCapped)
		}
		r.logs.notify.Log(ctx, logging.LevelNotice, "held back by the daily cap", "finding", f.Short(), "severity", f.Verdict.Severity,
			"max_per_day", r.cfg.Notify.Alertmanager.MaxPerDay)
	default:
		decide("notify")
		v := f.Verdict
		f.Alerted = &v // a new alert, from this verdict, whatever an alert that ended early carried
		f.HeldBack = time.Time{}
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(ctx, *f, now)}); err != nil {
			r.m.notifications.WithLabelValues("error").Inc()
			r.unsent[f.ID] = true
			r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err, "retry", "each evaluation")
			return
		}
		r.notified(ctx, f, now)
	}
}

// notified records that f's alert went out, and that its candidate isn't to be folded into another, which would end
// the alert.
func (r *Runner) notified(ctx context.Context, f *finding.Finding, now time.Time) {
	again := f.Notified
	f.Notified = true
	r.corr.MarkNotified(f.ID)
	v := f.Verdict
	f.Alerted = &v
	f.AlertStart, f.AlertEnd, f.AlertEndReason = now, time.Time{}, ""
	r.notifiedOn = append(r.notifiedOn, now)
	r.m.notifications.WithLabelValues("ok").Inc()
	r.logs.notify.Log(ctx, logging.LevelNotice, "notified", "finding", f.Short(), "severity", f.Verdict.Severity, "title", f.Verdict.Title,
		"judgement", f.Judgements(), "after", now.Sub(f.JudgedAt).Round(time.Minute), "again", again)
}

// unalert resolves f's firing alert while f goes on, for reason: f is a judgement again that doesn't notify
// (finding.AlertRejudged, or finding.AlertRechecked for a recheck), or was marked noise (finding.AlertNoise). In shadow mode f records the alert that would
// have been resolved. A resolve that fails isn't tried again: the alert is no longer sent, so it lapses within the
// hour.
func (r *Runner) unalert(ctx context.Context, f *finding.Finding, now time.Time, reason string) {
	f.AlertEnd, f.AlertEndReason = now, reason
	r.m.alertsResolved.WithLabelValues(reason).Inc()
	if !f.Notified {
		r.logs.notify.InfoContext(ctx, "notification resolved", "finding", f.Short(), "reason", reason, "shadow", true,
			"verdict", f.Verdict.Verdict, "severity", f.Verdict.Severity)
		return
	}
	if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Resolved(ctx, *f, now, reason)}); err != nil {
		r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err, "then", "the alert lapses within the hour")
		return
	}
	r.logs.notify.Log(ctx, logging.LevelNotice, "notification resolved", "finding", f.Short(), "reason", reason,
		"verdict", f.Verdict.Verdict, "severity", f.Verdict.Severity)
}

// followFeedback acts on the feedback people give open findings, which the store holds: a finding that notified, or
// would have, or that the daily cap holds back, marked noise holds its candidate back at its alert's severity, and has
// its alert resolved; one whose
// noise becomes another label before it's judged again is let go, and its alert, resolved for the noise, fires
// again if its judgement still notifies.
func (r *Runner) followFeedback(ctx context.Context, now time.Time) {
	if len(r.findings) == 0 {
		return
	}
	feedback, err := r.st.OpenFeedback(ctx)
	if err != nil {
		r.storeFailed(ctx, "read", err, "what", "feedback")
		return
	}
	for _, f := range r.findings {
		noise := feedback[f.ID] == finding.Noise
		switch {
		case noise && (f.Alerting() || f.HeldByCap()) && f.NoiseJudgement != f.Judgements():
			f.NoiseSeverity, f.NoiseJudgement = f.AlertSeverity(), f.Judgements()
			r.logs.notify.DebugContext(ctx, "held for noise", "finding", f.Short(), "severity", f.NoiseSeverity)
			if f.Firing() {
				r.unalert(ctx, f, now, finding.AlertNoise)
			}
		case !noise && f.NoiseJudgement == f.Judgements():
			f.NoiseSeverity, f.NoiseJudgement = "", 0
			r.logs.notify.DebugContext(ctx, "noise undone", "finding", f.Short(), "feedback", feedback[f.ID])
			if f.AlertEndReason == finding.AlertNoise && f.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity) {
				// It fires again: resend sends it at this evaluation, as it does every alert that fires.
				f.AlertEnd, f.AlertEndReason = time.Time{}, ""
				r.logs.notify.Log(ctx, logging.LevelNotice, "notification restored", "finding", f.Short(), "feedback", feedback[f.ID],
					"shadow", !f.Notified)
			}
		default:
			continue
		}
		if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
			r.storeFailed(ctx, "finding", err, "finding", f.Short())
		}
	}
}

// sendUnsent tries again to send the findings whose notification failed, until it goes, or the finding ends or no
// longer qualifies.
func (r *Runner) sendUnsent(ctx context.Context, now time.Time) {
	for id := range r.unsent {
		f := r.findings[id]
		switch {
		case f == nil || f.Firing() || f.HeldForNoise() || !f.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity):
			delete(r.unsent, id)
			continue
		case !r.withinDailyLimit(now):
			delete(r.unsent, id)
			if !f.HeldByCap() {
				f.HeldBack = now
			}
			r.logs.notify.Log(ctx, logging.LevelNotice, "held back by the daily cap", "finding", f.Short(), "severity", f.Verdict.Severity,
				"max_per_day", r.cfg.Notify.Alertmanager.MaxPerDay)
			if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
				r.storeFailed(ctx, "finding", err, "finding", f.Short())
			}
			continue
		}
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(ctx, *f, now)}); err != nil {
			r.m.notifications.WithLabelValues("error").Inc()
			r.logs.notify.DebugContext(ctx, "notification not sent", "finding", f.Short(), "err", err)
			continue
		}
		delete(r.unsent, id)
		r.notified(ctx, f, now)
		if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
			r.storeFailed(ctx, "finding", err, "finding", f.Short())
		}
	}
}

// notifyUntriaged makes a finding for each open candidate that's critical on its own evidence and has waited
// untriagedAfter for its first triage, so a critical problem notifies while the LLM can't be reached. Its triage
// goes on, and its verdict follows this one as a judgement again does.
func (r *Runner) notifyUntriaged(ctx context.Context, now time.Time, open []correlate.Candidate) {
	for _, c := range open {
		p := r.pending[c.ID]
		if p == nil || p.again || !c.Critical || r.findings[c.ID] != nil || now.Sub(p.first) < untriagedAfter {
			continue
		}
		f := finding.Untriaged(c, now.Sub(p.first))
		f.Judgement, f.JudgedAt, f.Signals, f.Suppressed = 1, now, finding.SignalIDs(c), r.quieted(c)
		r.summary.wouldNotify++
		r.notify(ctx, &f, now)
		if err := r.st.SaveFinding(ctx, f, nil, now); err != nil {
			r.storeFailed(ctx, "finding", err, "finding", f.Short())
		}
		r.m.findings.WithLabelValues(f.Verdict.Verdict, f.Verdict.Severity).Inc()
		r.m.judged(f, "untriaged", r.cfg.Notify.Alertmanager.MinSeverity)
		r.logs.triage.Log(ctx, logging.LevelNotice, "finding", "id", f.Short(), "candidate", c.ID, "verdict", f.Verdict.Verdict,
			"severity", f.Verdict.Severity, "notified", f.Notified, "would_notify", true, "title", f.Verdict.Title, "judgement", 1,
			"waited", now.Sub(p.first).Round(time.Minute), "attempts", p.attempts)
		r.findings[c.ID] = &f
		if a, ok := r.annIDs[c.ID]; ok {
			r.annotateWith(ctx, c, a, &f)
		} else if w := r.unwritten[c.ID]; w != nil {
			w.f = &f
		}
	}
}

// realert moves the alert of finding f, which an earlier judgement notified, to f's verdict. A new severity is a
// new label set, so the alert with the old one is resolved first.
func (r *Runner) realert(ctx context.Context, f *finding.Finding, now time.Time) {
	was := r.notifier.Alert(ctx, *f, now)
	v := f.Verdict
	f.Alerted = &v
	alert := r.notifier.Alert(ctx, *f, now)
	alerts := []alertmanager.Alert{alert}
	if was.Labels["severity"] != alert.Labels["severity"] {
		was.EndsAt = now
		alerts = []alertmanager.Alert{was, alert}
	}
	if err := r.notifier.Send(ctx, alerts); err != nil {
		r.m.notifications.WithLabelValues("error").Inc()
		r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err)
		return
	}
	r.logs.notify.Log(ctx, logging.LevelNotice, "notification changed", "finding", f.Short(), "severity", f.Verdict.Severity,
		"was_severity", was.Labels["severity"], "title", f.Verdict.Title, "judgement", f.Judgement)
}

// withinDailyLimit reports whether another notification fits under max_per_day.
func (r *Runner) withinDailyLimit(now time.Time) bool {
	limit := r.cfg.Notify.Alertmanager.MaxPerDay
	r.notifiedOn = slices.DeleteFunc(r.notifiedOn, func(t time.Time) bool { return now.Sub(t) > 24*time.Hour })
	return limit <= 0 || len(r.notifiedOn) < limit
}

// sendCapped sends the alerts of the open findings notify.alertmanager.max_per_day held back, while it has room, the
// most severe first, then those held longest: each that still qualifies, isn't marked noise, and has no alert of the
// person's own as severe beside it.
func (r *Runner) sendCapped(ctx context.Context, now time.Time) {
	var held []*finding.Finding
	for id, f := range r.findings {
		if !f.HeldByCap() || f.Firing() || r.unsent[id] || !f.Notifiable(r.cfg.Notify.Alertmanager.MinSeverity) || f.HeldForNoise() {
			continue
		}
		if covered := holdsAlerts(f) && r.alertsCover(f); !covered {
			held = append(held, f)
		}
	}
	slices.SortFunc(held, func(a, b *finding.Finding) int {
		if c := cmp.Compare(severityRank(b.Verdict.Severity), severityRank(a.Verdict.Severity)); c != 0 {
			return c
		}
		if c := a.HeldBack.Compare(b.HeldBack); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, f := range held {
		if !r.withinDailyLimit(now) {
			return
		}
		r.m.notifyDecisions.WithLabelValues("cap_freed").Inc()
		v := f.Verdict
		f.Alerted = &v
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(ctx, *f, now)}); err != nil {
			r.m.notifications.WithLabelValues("error").Inc()
			r.unsent[f.ID] = true
			r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err, "retry", "each evaluation")
			continue
		}
		r.logs.notify.Log(ctx, logging.LevelNotice, "held-back finding notified", "finding", f.Short(), "held_for",
			now.Sub(f.HeldBack).Round(time.Minute))
		r.notified(ctx, f, now)
		if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
			r.storeFailed(ctx, "finding", err, "finding", f.Short())
		}
	}
}

// severityRank orders severities from info, the lowest, up; one it doesn't know is below them.
func severityRank(s string) int {
	return slices.Index([]config.Severity{config.SeverityInfo, config.SeverityWarning, config.SeverityCritical}, config.Severity(s))
}

// resend keeps the alerts of open findings firing in Alertmanager, until they're resolved.
func (r *Runner) resend(ctx context.Context, now time.Time) {
	var alerts []alertmanager.Alert
	for _, f := range r.findings {
		if f.Notified && f.Firing() {
			alerts = append(alerts, r.notifier.Alert(ctx, *f, now))
		}
	}
	alerts = append(alerts, r.resendEnrichments(ctx, now)...)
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
	delete(r.capped, id)
	delete(r.unsent, id)
	f := r.findings[id]
	if f == nil {
		return
	}
	firing := f.Firing()
	delete(r.findings, id)
	f.End = end
	r.endEnrichments(ctx, f, end, now)
	if firing {
		r.m.alertsResolved.WithLabelValues("ended").Inc()
	}
	if firing && f.Notified {
		if err := r.notifier.Send(ctx, []alertmanager.Alert{r.notifier.Alert(ctx, *f, now)}); err != nil {
			r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err)
		} else {
			r.logs.notify.Log(ctx, logging.LevelNotice, "notification resolved", "finding", f.Short(), "reason", "ended", "end", end.UTC())
		}
	}
	if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
		r.storeFailed(ctx, "finding", err, "finding", f.Short())
	}
}
