package runner

import (
	"context"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/logging"
)

// suppression is the suppression rule holding candidate c back now, if any.
func (r *Runner) suppression(c correlate.Candidate) *correlate.Suppression {
	return r.rules.Candidate(c, r.clk.Now())
}

// marked returns c with its suppression now, for the store and its annotation.
func (r *Runner) marked(c correlate.Candidate) correlate.Candidate {
	c.Suppressed = r.suppression(c)
	return c
}

// quieted is the quiet suppression of c, which its finding carries so it never notifies; nil otherwise.
func (r *Runner) quieted(c correlate.Candidate) *correlate.Suppression {
	if s := r.suppression(c); s != nil && s.Action == config.SuppressQuiet {
		return s
	}
	return nil
}

// hold records that candidate c is held back by s, counting and logging it the first time, and reports whether c
// skips triage.
func (r *Runner) hold(ctx context.Context, c correlate.Candidate, s *correlate.Suppression) bool {
	if s == nil {
		return false
	}
	if was := r.held[c.ID]; was == nil || *was != *s {
		r.held[c.ID] = s
		r.m.suppressed.WithLabelValues(s.Rule, s.Action).Inc()
		r.logs.correlate.InfoContext(ctx, "candidate suppressed", "candidate", c.ID, "rule", s.Rule, "action", s.Action, "title", c.Title)
	}
	return s.Action == config.SuppressSkipTriage
}

// markOrdinary marks the open candidates with what the trial rule for ordinary bursts would do with them, when it's on.
func (r *Runner) markOrdinary(ctx context.Context, now time.Time) {
	if r.cfg.Detect.OrdinaryBursts != config.OrdinaryMark {
		return
	}
	for _, c := range r.corr.MarkOrdinary(now, settleFor, func(s detect.Signal) (detect.Precedent, bool) { return r.engine.Precedent(s, now) }) {
		r.logs.correlate.DebugContext(ctx, "ordinary burst marked", "candidate", c.ID, "outcome", c.Ordinary.Outcome(), "why", c.Ordinary.Why)
	}
}

// releaseHeld queues the triage of each open candidate that skipped it under a rule that no longer holds it back: a
// signal no rule matches joined it, or the rule ended. One that's still held stays out of triage.
func (r *Runner) releaseHeld(ctx context.Context, now time.Time, open []correlate.Candidate) {
	for _, c := range open {
		was := r.held[c.ID]
		if was == nil || was.Action != config.SuppressSkipTriage {
			continue
		}
		s := r.suppression(c)
		if s != nil && s.Action == config.SuppressSkipTriage {
			continue
		}
		delete(r.held, c.ID)
		r.hold(ctx, c, s)
		if r.pending[c.ID] == nil && r.findings[c.ID] == nil {
			r.pending[c.ID] = &pendingTriage{due: now.Add(settleFor), first: now, signals: settling(c)}
			r.logs.correlate.InfoContext(ctx, "suppression lifted", "candidate", c.ID, "rule", was.Rule, "title", c.Title)
		}
	}
}

// forget drops what's held of the candidates that closed.
func (r *Runner) forget(closed []correlate.Candidate) {
	for _, c := range closed {
		delete(r.held, c.ID)
	}
}

// knownNoise says, for the evidence pack, why a suppression rule matches signal s by itself, if one does: an
// alongside rule doesn't, as people judged the problem it joined, not it.
func (r *Runner) knownNoise(s detect.Signal) (string, bool) {
	if rule := r.rules.Signal(s, r.clk.Now()); rule != nil {
		return rule.Reason, true
	}
	return "", false
}

// logRules says at start which suppression rules work, and names each that has ended, to renew or remove.
func (r *Runner) logRules(ctx context.Context) {
	if r.rules.Len() == 0 {
		return
	}
	now := r.clk.Now()
	ended := r.rules.Expired(now)
	r.logs.correlate.InfoContext(ctx, "suppression rules", "rules", r.rules.Len(), "ended", len(ended))
	for _, rule := range ended {
		r.logs.correlate.Log(ctx, logging.LevelNotice, "suppression rule ended", "rule", rule.Name, "ended", rule.End.UTC())
	}
}
