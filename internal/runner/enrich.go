package runner

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

// alertGroup is the alerts of one rule on a candidate: their signals, the labels they share but alertname and
// severity, when the first began, and when the last ended, zero while any fires.
type alertGroup struct {
	alert      string
	signals    []string
	labels     map[string]string
	start, end time.Time
}

// alertGroups returns c's alerts, one group for each rule, in the order they joined.
func alertGroups(c correlate.Candidate) []alertGroup {
	var out []alertGroup
	firing := map[string]bool{}
	for _, s := range c.Signals {
		if s.Detector != alerts.DetectorName {
			continue
		}
		i := slices.IndexFunc(out, func(g alertGroup) bool { return g.alert == s.Name })
		if i < 0 {
			ls := maps.Clone(s.Labels)
			delete(ls, "alertname")
			delete(ls, "severity")
			out = append(out, alertGroup{alert: s.Name, labels: ls, start: s.Start})
			i = len(out) - 1
		}
		g := &out[i]
		maps.DeleteFunc(g.labels, func(k, v string) bool { return s.Labels[k] != v })
		if s.Start.Before(g.start) {
			g.start = s.Start
		}
		if !slices.Contains(g.signals, s.ID) {
			g.signals = append(g.signals, s.ID)
		}
		if s.Active() {
			firing[s.Name] = true
		} else if s.End.After(g.end) {
			g.end = s.End
		}
	}
	for i := range out {
		if firing[out[i].alert] {
			out[i].end = time.Time{}
		}
	}
	return out
}

// isAlertSignal reports whether a signal's ID is an alert's.
func isAlertSignal(id string) bool { return strings.HasPrefix(id, alerts.DetectorName+"/") }

// holdsAlerts reports whether f's judgement saw an alert among its candidate's signals.
func holdsAlerts(f *finding.Finding) bool { return slices.ContainsFunc(f.Signals, isAlertSignal) }

// alertsCover reports whether an alert on f's candidate is as severe as f's verdict, so its enrichment can speak for
// f rather than an alert of f's own: the person already has an alert that urgent. An alert's severity is its severity
// label read as Detective's own (notify.alertmanager.severity_labels: critical, warning and info by default); one it
// can't read doesn't cover, nor does anything when the candidate can't be found.
func (r *Runner) alertsCover(f *finding.Finding) bool {
	c, ok := r.candidateOf(f.ID)
	if !ok {
		return false
	}
	want := config.Severity(f.Verdict.Severity)
	for _, s := range c.Signals {
		if s.Detector != alerts.DetectorName {
			continue
		}
		if sev, ok := r.severityOf(s.Labels["severity"]); ok && sev.AtLeast(want) {
			return true
		}
	}
	return false
}

// severityOf reads an alert's severity label as one of Detective's severities: the value notify.alertmanager's
// severity_labels gives it, or its name.
func (r *Runner) severityOf(label string) (config.Severity, bool) {
	if label == "" {
		return "", false
	}
	for _, sev := range config.Severities {
		if strings.EqualFold(label, r.cfg.Notify.Alertmanager.SeverityLabel(sev)) || strings.EqualFold(label, string(sev)) {
			return sev, true
		}
	}
	return "", false
}

// candidateOf returns the candidate of id, open or last seen.
func (r *Runner) candidateOf(id string) (correlate.Candidate, bool) {
	for _, c := range r.corr.Open() {
		if c.ID == id {
			return c, true
		}
	}
	c, ok := r.lastSeen[id]
	return c, ok
}

// enrich keeps the enrichments of the open candidates' alerts up to date at now. A rule's alerts get theirs from the
// first judgement that saw them all, or, when the candidate has no judgement left to see them, from its last one;
// it's sent again when a later judgement changes it, more of the rule's alerts join or one fires again, and resolved
// when they've all ended. A new one goes within alerts.enrichment.max_per_day; under notify.shadow none is sent.
func (r *Runner) enrich(ctx context.Context, now time.Time, open []correlate.Candidate) {
	if r.alerts == nil || r.notifier == nil {
		return
	}
	for _, c := range open {
		f := r.findings[c.ID]
		if f == nil || f.Verdict.Verdict == finding.VerdictUntriaged {
			continue
		}
		changed := false
		for _, g := range alertGroups(c) {
			if r.enrichGroup(ctx, c, f, g, now) {
				changed = true
			}
		}
		if changed {
			if err := r.st.SaveFinding(ctx, *f, nil, now); err != nil {
				r.storeFailed(ctx, "finding", err, "finding", f.Short())
			}
		}
	}
}

// enrichGroup brings f's enrichment of g's alerts up to date, and reports whether it changed.
func (r *Runner) enrichGroup(ctx context.Context, c correlate.Candidate, f *finding.Finding, g alertGroup, now time.Time) bool {
	before := false
	if !subsetOf(g.signals, f.Signals) {
		if r.pending[c.ID] != nil || f.CountedJudgements() < maxJudgements {
			return false // a judgement that sees them is coming
		}
		before = true
	}
	e := f.Enrichment(g.alert)
	if e == nil {
		f.Enrichments = append(f.Enrichments, finding.Enrichment{Alert: g.alert})
		e = &f.Enrichments[len(f.Enrichments)-1]
	}
	if !g.end.IsZero() && !e.End.IsZero() && e.Status != finding.EnrichmentUnsent {
		return false // resolved, and a judgement since has nothing to add beside an alert that's over
	}
	// A later judgement gives one the cap held back another chance, and starts one from before notify.shadow changed
	// afresh.
	if e.Judgement != f.Judgement && (e.Status == finding.EnrichmentCapped || (e.Status == finding.EnrichmentShadow) != r.cfg.Notify.Shadow) {
		e.Status = ""
	}
	ending, again := !g.end.IsZero() && e.End.IsZero(), g.end.IsZero() && !e.End.IsZero()
	fresh := e.Status == "" || e.Status == finding.EnrichmentUnsent
	moved := e.Judgement != f.Judgement || !slices.Equal(e.Signals, g.signals) || !maps.Equal(e.Labels, g.labels)
	if !fresh && !moved && !ending && !again {
		return false
	}
	e.Labels, e.Signals, e.Start, e.Judgement, e.Before = g.labels, g.signals, g.start, f.Judgement, before
	if ending || again {
		e.End = g.end
	}
	switch {
	case fresh && r.cfg.Notify.Shadow:
		e.Status = finding.EnrichmentShadow
		r.corr.MarkNotified(f.ID) // as it would be live, so a shadow run folds candidates as a live one would
		r.m.enrichments.WithLabelValues("shadow").Inc()
		r.logs.notify.InfoContext(ctx, "enrichment kept", "finding", f.Short(), "alert", e.Alert, "verdict", f.Verdict.Verdict,
			"reason", "shadow", "judgement", f.Judgement)
	case e.Status == "" && !r.withinEnrichmentLimit(now):
		e.Status = finding.EnrichmentCapped
		r.m.enrichments.WithLabelValues("daily_cap").Inc()
		r.logs.notify.Log(ctx, logging.LevelNotice, "enrichment held back by the daily cap", "finding", f.Short(), "alert", g.alert,
			"max_per_day", r.cfg.Alerts.Enrichment.MaxPerDay)
	case e.Status == finding.EnrichmentShadow || e.Status == finding.EnrichmentCapped:
		if ending {
			r.logs.notify.InfoContext(ctx, "enrichment ended", "finding", f.Short(), "alert", e.Alert, "status", e.Status, "end", e.End.UTC())
		}
	default:
		r.sendEnrichment(ctx, f, e, fresh, now)
	}
	return true
}

// sendEnrichment sends e, first or again; one that fails first is tried again each evaluation, and one sent before
// keeps firing through the resends.
func (r *Runner) sendEnrichment(ctx context.Context, f *finding.Finding, e *finding.Enrichment, fresh bool, now time.Time) {
	a := r.notifier.Enrichment(ctx, *f, *e, r.cfg.Alerts.Enrichment.Severity, now)
	if err := r.notifier.Send(ctx, []alertmanager.Alert{a}); err != nil {
		r.m.enrichments.WithLabelValues("error").Inc()
		if fresh {
			if e.Status == "" {
				r.enrichedOn = append(r.enrichedOn, now) // it counts against the cap once, however often it's tried
			}
			e.Status = finding.EnrichmentUnsent
		}
		r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "alert", e.Alert, "err", err, "retry", "each evaluation")
		return
	}
	r.corr.MarkNotified(f.ID)
	switch {
	case fresh:
		if e.Status == "" {
			r.enrichedOn = append(r.enrichedOn, now)
		}
		e.Status, e.SentAt = finding.EnrichmentSent, now
		r.m.enrichments.WithLabelValues("sent").Inc()
		r.logs.notify.Log(ctx, logging.LevelNotice, "enrichment sent", "finding", f.Short(), "alert", e.Alert, "verdict", f.Verdict.Verdict,
			"title", f.Verdict.Title, "judgement", f.Judgement, "before", e.Before)
	case !e.End.IsZero():
		r.m.enrichments.WithLabelValues("resolved").Inc()
		r.logs.notify.Log(ctx, logging.LevelNotice, "enrichment resolved", "finding", f.Short(), "alert", e.Alert, "end", e.End.UTC())
	default:
		r.m.enrichments.WithLabelValues("updated").Inc()
		r.logs.notify.Log(ctx, logging.LevelNotice, "enrichment updated", "finding", f.Short(), "alert", e.Alert, "verdict", f.Verdict.Verdict,
			"title", f.Verdict.Title, "judgement", f.Judgement)
	}
}

// withinEnrichmentLimit reports whether another enrichment fits under alerts.enrichment.max_per_day.
func (r *Runner) withinEnrichmentLimit(now time.Time) bool {
	limit := r.cfg.Alerts.Enrichment.MaxPerDay
	r.enrichedOn = slices.DeleteFunc(r.enrichedOn, func(t time.Time) bool { return now.Sub(t) > 24*time.Hour })
	return limit <= 0 || len(r.enrichedOn) < limit
}

// resendEnrichments are the sent enrichments of the open findings whose alerts still fire, to send again so they
// keep firing.
func (r *Runner) resendEnrichments(ctx context.Context, now time.Time) []alertmanager.Alert {
	var out []alertmanager.Alert
	for _, f := range r.findings {
		for _, e := range f.Enrichments {
			if e.Status == finding.EnrichmentSent && e.End.IsZero() {
				out = append(out, r.notifier.Enrichment(ctx, *f, e, r.cfg.Alerts.Enrichment.Severity, now))
			}
		}
	}
	return out
}

// endEnrichments resolves f's sent enrichments still firing as its candidate ends at end, as when it's folded into
// another, which takes the alerts on.
func (r *Runner) endEnrichments(ctx context.Context, f *finding.Finding, end, now time.Time) {
	var out []alertmanager.Alert
	for i := range f.Enrichments {
		e := &f.Enrichments[i]
		if !e.End.IsZero() {
			continue
		}
		e.End = end
		switch {
		case e.Status == finding.EnrichmentSent && r.notifier != nil:
			out = append(out, r.notifier.Enrichment(ctx, *f, *e, r.cfg.Alerts.Enrichment.Severity, now))
		case e.Status == finding.EnrichmentShadow || e.Status == finding.EnrichmentCapped:
			r.logs.notify.InfoContext(ctx, "enrichment ended", "finding", f.Short(), "alert", e.Alert, "status", e.Status, "end", end.UTC())
		}
	}
	if len(out) == 0 {
		return
	}
	if err := r.notifier.Send(ctx, out); err != nil {
		r.logs.notify.WarnContext(ctx, "alertmanager", "finding", f.Short(), "err", err)
		return
	}
	r.m.enrichments.WithLabelValues("resolved").Add(float64(len(out)))
}

func subsetOf(a, b []string) bool {
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	return true
}

// AlertsStats is the alerts from Alertmanager's webhook, with alerts.enabled, for the Status page: how many fire now,
// and the enrichments sent over the last 24 hours against alerts.enrichment.max_per_day, 0 being no cap.
type AlertsStats struct {
	Firing         int `json:"firing"`
	Enrichments    int `json:"enrichments"`
	EnrichmentsMax int `json:"enrichments_max"`
}

func (r *Runner) alertsStats(now time.Time) *AlertsStats {
	if r.alerts == nil {
		return nil
	}
	r.enrichedOn = slices.DeleteFunc(r.enrichedOn, func(t time.Time) bool { return now.Sub(t) > 24*time.Hour })
	return &AlertsStats{Firing: r.alerts.intake.Firing(), Enrichments: len(r.enrichedOn), EnrichmentsMax: r.cfg.Alerts.Enrichment.MaxPerDay}
}
