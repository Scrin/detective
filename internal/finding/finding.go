// Package finding is what Detective reports: findings, their lifecycle, and where they go — Grafana annotations and
// Alertmanager.
package finding

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

// Feedback on a finding, from a person.
const (
	Useful     = "useful"
	Noise      = "noise"
	WrongCause = "wrong-cause"
)

// Feedbacks lists the feedback a finding can get.
var Feedbacks = []string{Useful, Noise, WrongCause}

// TriageWindow is how long after a candidate starts Detective keeps trying to triage it. When the LLM can't be
// reached for that long, the candidate gets an untriaged finding; a candidate older than this without a finding was
// never triaged.
const TriageWindow = 6 * time.Hour

// Finding is a triaged candidate.
type Finding struct {
	// ID is the candidate's.
	ID          string    `json:"id"`
	Fingerprint string    `json:"fingerprint"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end,omitzero"`
	// Entity holds the primary signal's entity labels, which Alertmanager routes on.
	Entity   map[string]string `json:"entity"`
	Verdict  agent.Verdict     `json:"verdict"`
	Model    string            `json:"model"`
	Prompt   string            `json:"prompt"`
	Problems []string          `json:"problems,omitempty"`
	// Notified is whether it went to Alertmanager.
	Notified     bool      `json:"notified,omitempty"`
	Feedback     string    `json:"feedback,omitempty"`
	FeedbackNote string    `json:"feedback_note,omitempty"`
	FeedbackAt   time.Time `json:"feedback_at,omitzero"`
	// TraceID is the triage's trace, when Detective's tracing is on.
	TraceID string `json:"trace_id,omitempty"`

	// Judgement counts the judgements of the candidate: 1 for its first triage, and one more each time it was judged
	// again because signals joined it. Findings from before judging again existed have 0, which means 1.
	Judgement int `json:"judgement,omitempty"`
	// JudgedAt is when this judgement was made; Signals are the IDs of the signals it saw, and Added those of them
	// that joined after the judgement before.
	JudgedAt time.Time `json:"judged_at,omitzero"`
	Signals  []string  `json:"signals,omitempty"`
	Added    []string  `json:"added,omitempty"`
	// Recheck is set on a judgement that checked an alert that had fired notify.alertmanager.rejudge_after since the
	// judgement before, rather than one that signals joining brought; Rechecks counts those among the candidate's
	// judgements, which don't count towards the limit on judging again.
	Recheck  bool `json:"recheck,omitempty"`
	Rechecks int  `json:"rechecks,omitempty"`
	// Alerted is the verdict its alert carries: that of the judgement that last notified, or moved the alert to its
	// severity. Missing on findings that notified at their first judgement before it was kept for every alert.
	Alerted *agent.Verdict `json:"alerted,omitempty"`
	// AlertStart is when its alert last went out as new: at its first notification, and again when it notified after
	// its alert had ended early. In shadow mode, when it would have. Zero when it never notified, and on findings from
	// before it was kept.
	AlertStart time.Time `json:"alert_start,omitzero"`
	// AlertEnd is when its alert was resolved while the finding went on, and AlertEndReason why (AlertRejudged,
	// AlertRechecked, AlertNoise); zero while the alert fires, and when it ends with the finding. In shadow mode, when it would have
	// been.
	AlertEnd       time.Time `json:"alert_end,omitzero"`
	AlertEndReason string    `json:"alert_end_reason,omitempty"`
	// NoiseSeverity is the severity of its alert when a person marked the finding noise, and NoiseJudgement the
	// judgement they marked: from then, the candidate notifies only when judged more severe. Empty when no finding of
	// the candidate that notified, or would have, was marked noise.
	NoiseSeverity  string `json:"noise_severity,omitempty"`
	NoiseJudgement int    `json:"noise_judgement,omitempty"`
	// HeldBack is when notify.alertmanager.max_per_day held its notification back: while it's held back, and after,
	// for the alert sent late once the cap had room. Zero when the cap never held its alert back.
	HeldBack time.Time `json:"held_back,omitzero"`
	// Suppressed is the quiet suppression rule that kept this judgement from notifying, if any.
	Suppressed *correlate.Suppression `json:"suppressed,omitempty"`
	// Enrichments are what was sent beside the alerts that joined the candidate, one for each alert rule.
	Enrichments []Enrichment `json:"enrichments,omitempty"`
}

// Enrichment is what Detective sends beside the alerts of one rule that joined a finding's candidate: the finding's
// judgement, as an alert of its own (DetectiveEnrichment) with the labels the alerts share, so routes can send it
// beside them.
type Enrichment struct {
	// Alert is the rule's alertname; Labels, the labels its alerts on the candidate share but alertname and severity;
	// Signals, their signals' IDs.
	Alert   string            `json:"alert"`
	Labels  map[string]string `json:"labels"`
	Signals []string          `json:"signals"`
	// Start is when the first of the alerts began; End, when the last ended, zero while any fires.
	Start time.Time `json:"start"`
	End   time.Time `json:"end,omitzero"`
	// Judgement is the judgement it carries. Before is set when that judgement was made before the alerts joined, the
	// candidate having none left.
	Judgement int  `json:"judgement"`
	Before    bool `json:"before,omitempty"`
	// Status is what became of it (Enrichment*); SentAt, when it first went to Alertmanager.
	Status string    `json:"status"`
	SentAt time.Time `json:"sent_at,omitzero"`
}

// What became of an enrichment.
const (
	EnrichmentSent   = "sent"      // Alertmanager took it
	EnrichmentShadow = "shadow"    // notify.shadow: kept and shown, not sent
	EnrichmentCapped = "daily_cap" // not sent: over alerts.enrichment.max_per_day
	EnrichmentUnsent = "unsent"    // Alertmanager didn't take it: tried again each evaluation
)

// Enrichment returns f's enrichment of the alert rule named alert, nil when there's none.
func (f *Finding) Enrichment(alert string) *Enrichment {
	for i := range f.Enrichments {
		if f.Enrichments[i].Alert == alert {
			return &f.Enrichments[i]
		}
	}
	return nil
}

// Judgements returns how many times the candidate was judged, counting findings from before Judgement as one.
func (f Finding) Judgements() int { return max(f.Judgement, 1) }

// CountedJudgements returns the candidate's judgements that count towards the limit on judging again: all but the
// rechecks of an alert firing long.
func (f Finding) CountedJudgements() int { return f.Judgements() - f.Rechecks }

// Why a finding's alert ended while the finding went on, in AlertEndReason.
const (
	// AlertRejudged: a judgement again didn't notify.
	AlertRejudged = "rejudged"
	// AlertRechecked: the check of an alert that had fired notify.alertmanager.rejudge_after since the judgement before
	// didn't notify.
	AlertRechecked = "rechecked"
	// AlertNoise: a person marked the finding noise, or a judgement again wasn't more severe than the one they marked.
	AlertNoise = "noise"
)

// Firing reports whether f's alert is firing: f notified, or in shadow mode would have, its alert wasn't resolved
// early, and f goes on.
func (f Finding) Firing() bool {
	return f.Alerting() && f.AlertEnd.IsZero() && f.End.IsZero()
}

// HeldByCap reports whether notify.alertmanager.max_per_day holds f's notification back: it held it back, and no
// alert went out since.
func (f Finding) HeldByCap() bool { return !f.HeldBack.IsZero() && f.HeldBack.After(f.AlertStart) }

// Alerting reports whether f notified, or in shadow mode would have, whether its alert still fires or not.
func (f Finding) Alerting() bool { return f.Notified || !f.AlertStart.IsZero() }

// AlertSeverity is the severity of f's alert: that of the verdict it carries.
func (f Finding) AlertSeverity() string {
	if f.Alerted != nil {
		return f.Alerted.Severity
	}
	return f.Verdict.Severity
}

// HeldForNoise reports whether f is kept from notifying because a person marked the candidate noise at a severity
// f's verdict doesn't exceed.
func (f Finding) HeldForNoise() bool {
	return f.NoiseSeverity != "" && atLeast(config.Severity(f.NoiseSeverity), config.Severity(f.Verdict.Severity))
}

// CarryAlert takes over the state of prev's alert and enrichments, prev being the candidate's judgement before f.
func (f *Finding) CarryAlert(prev Finding) {
	f.Notified, f.Alerted = prev.Notified, prev.Alerted
	f.AlertStart, f.AlertEnd, f.AlertEndReason = prev.AlertStart, prev.AlertEnd, prev.AlertEndReason
	f.NoiseSeverity, f.NoiseJudgement, f.HeldBack = prev.NoiseSeverity, prev.NoiseJudgement, prev.HeldBack
	f.Enrichments = slices.Clone(prev.Enrichments)
	if prev.Notified && prev.Alerted == nil {
		v := prev.Verdict
		f.Alerted = &v
	}
}

// New makes the finding for candidate c from a verified verdict.
func New(c correlate.Candidate, cs *agent.Case) Finding {
	return Finding{
		ID: c.ID, Fingerprint: c.Fingerprint, Start: c.Start, End: c.End, Entity: c.Primary().Entity.Labels(),
		Verdict: *cs.Verdict, Model: cs.Model, Prompt: cs.Prompt, Problems: cs.Problems,
	}
}

// SignalIDs are the IDs of c's signals, each once, in the candidate's order.
func SignalIDs(c correlate.Candidate) []string {
	var ids []string
	for _, s := range c.Signals {
		if !slices.Contains(ids, s.ID) {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// Notifiable reports whether f should page or ping someone: an anomaly the model is at least fairly sure of, at
// min or above; or a candidate critical on its own evidence that the LLM hasn't judged yet (see Untriaged); and not
// quieted by a suppression rule.
func (f Finding) Notifiable(min config.Severity) bool {
	if f.Suppressed != nil {
		return false
	}
	if f.Verdict.Verdict == VerdictUntriaged && f.Verdict.Severity == string(config.SeverityCritical) {
		return true
	}
	return f.Verdict.Verdict == "anomaly" && f.Verdict.Confidence != "low" && atLeast(config.Severity(f.Verdict.Severity), min)
}

// Why a finding isn't notifiable, from Unnotifiable.
const (
	NotAnomaly       = "not_anomaly"
	LowConfidence    = "low_confidence"
	BelowMinSeverity = "below_min_severity"
	// Suppressed: a quiet suppression rule matches the finding's candidate.
	Suppressed = "suppressed"
)

// Unnotifiable says why f isn't notifiable at min, as one of the constants above, or "" when it is.
func (f Finding) Unnotifiable(min config.Severity) string {
	switch {
	case f.Suppressed != nil:
		return Suppressed
	case f.Notifiable(min):
		return ""
	case f.Verdict.Verdict != "anomaly":
		return NotAnomaly
	case f.Verdict.Confidence == "low":
		return LowConfidence
	}
	return BelowMinSeverity
}

// VerdictUntriaged is the verdict of a finding the LLM didn't judge: one it couldn't reach in time.
const VerdictUntriaged = "untriaged"

// Untriaged makes the finding for candidate c, critical on its own evidence, while the LLM hasn't judged it for
// waited: critical, so it notifies, with its title and a summary that say why. Its triage goes on, and replaces it.
func Untriaged(c correlate.Candidate, waited time.Duration) Finding {
	v := agent.Verdict{
		Verdict: VerdictUntriaged, Severity: string(config.SeverityCritical), Confidence: "high", Title: c.Title,
		Summary: fmt.Sprintf("Not triaged yet: the LLM hasn't judged it for %s, and a signal is critical on its own evidence. "+
			"Its triage goes on.", waited.Round(time.Minute)),
	}
	return New(c, &agent.Case{Candidate: c.ID, Verdict: &v})
}

func atLeast(s, min config.Severity) bool {
	order := []config.Severity{config.SeverityInfo, config.SeverityWarning, config.SeverityCritical}
	return slices.Index(order, s) >= slices.Index(order, min)
}

// Short is a short, stable identifier for f, for alert labels and the CLI.
func (f Finding) Short() string { return correlate.ShortID(f.ID) }

// Notifier sends findings to every configured Alertmanager, as Prometheus does.
type Notifier struct {
	ams []*alertmanager.Client
	cfg config.NotifyAlertmanager
	// Links, when set, returns links for a finding's alert, by annotation name: ExploreURL and FindingURL. The
	// finding's own page is also the alert's generatorURL.
	Links func(ctx context.Context, f Finding, now time.Time) map[string]string
	// Posted, when set, is told about each post to an Alertmanager: its name, such as alertmanager[0], and the error.
	Posted func(alertmanager string, err error)
}

// Annotations that link a finding's alert elsewhere.
const (
	// ExploreURL opens the finding's primary signal in Grafana's Explore.
	ExploreURL = "explore_url"
	// FindingURL opens the finding in Detective's web UI.
	FindingURL = "finding_url"
)

// NewNotifier returns a notifier for ams.
func NewNotifier(ams []*alertmanager.Client, cfg config.NotifyAlertmanager) *Notifier {
	return &Notifier{ams: ams, cfg: cfg}
}

// resendFor is how long Alertmanager keeps an alert firing after it was last sent. Open findings are sent again each
// evaluation, so it only matters when Detective stops: an hour rides out a restart or a slow deploy without a false
// "resolved" and a second "firing". A finding that ends is resolved at once.
const resendFor = time.Hour

// Alert is f as an alert, from the verdict that notified (Alerted) when there is one. Its labels identify f and
// change only when a later judgement notifies at another severity; what else changes goes in annotations, links
// among them.
func (n *Notifier) Alert(ctx context.Context, f Finding, now time.Time) alertmanager.Alert {
	v := f.Verdict
	if f.Alerted != nil {
		v = *f.Alerted
	}
	labels := map[string]string{"alertname": alerts.FindingAlertName, "severity": n.cfg.SeverityLabel(config.Severity(v.Severity)), "finding": f.Short()}
	maps.Copy(labels, f.Entity)
	maps.Copy(labels, n.cfg.ExtraLabels)
	desc := description(v)
	// An alert the daily cap held back says so, from when it's sent: being sent now, or sent since.
	var late time.Duration
	switch {
	case f.HeldByCap():
		late = now.Sub(f.HeldBack)
	case !f.HeldBack.IsZero():
		late = f.AlertStart.Sub(f.HeldBack)
	}
	if late > 0 {
		desc += " Sent late: notify.alertmanager.max_per_day held it back for " + strings.TrimSuffix(late.Round(time.Minute).String(), "0s") + "."
	}
	a := alertmanager.Alert{
		Labels: labels,
		Annotations: map[string]string{
			"summary":     plain(v.Title, 200),
			"description": plain(desc, 400),
		},
		StartsAt: f.Start,
		EndsAt:   now.Add(resendFor),
	}
	if !f.End.IsZero() {
		a.EndsAt = f.End
	}
	if f.TraceID != "" {
		a.Annotations["trace_id"] = f.TraceID
	}
	if n.Links != nil {
		for k, v := range n.Links(ctx, f, now) {
			if v != "" {
				a.Annotations[k] = v
			}
		}
		a.GeneratorURL = a.Annotations[FindingURL]
	}
	return a
}

// Resolved is f's alert resolved at now while f goes on, for reason (AlertRejudged, AlertRechecked, AlertNoise): its labels are those
// of the alert, from the verdict it carried, and its summary and description say why it ended, from f's judgement,
// so the message a receiver sends for the resolve explains itself.
func (n *Notifier) Resolved(ctx context.Context, f Finding, now time.Time, reason string) alertmanager.Alert {
	a := n.Alert(ctx, f, now)
	a.EndsAt = now
	v := f.Verdict
	if reason == AlertNoise {
		lead := "Marked noise in Detective"
		a.Annotations["summary"] = plain(lead+": "+v.Title, 200)
		a.Annotations["description"] = plain(lead+": it notifies again only if judged more severe than "+f.NoiseSeverity+". "+description(v), 400)
		return a
	}
	lead := "Judged again as "
	switch {
	case reason == AlertRechecked:
		lead = "Checked again as "
	case f.Alerted != nil && f.Alerted.Verdict == VerdictUntriaged:
		lead = "Triaged as "
	}
	lead += v.Verdict + ", " + v.Severity
	switch {
	case f.Suppressed != nil:
		lead = "Quieted by the suppression rule " + f.Suppressed.Rule
	case v.Verdict == "anomaly" && v.Confidence == "low":
		lead += ", of low confidence"
	}
	a.Annotations["summary"] = plain(lead+": "+v.Title, 200)
	a.Annotations["description"] = plain(lead+". "+description(v), 400)
	return a
}

// Enrichment is e, f's enrichment of an alert rule, as an alert: DetectiveEnrichment, with the labels its alerts share,
// the rule's name (alert), the finding's short ID and severity, from f's verdict; resolved when the alerts have ended.
func (n *Notifier) Enrichment(ctx context.Context, f Finding, e Enrichment, severity config.Severity, now time.Time) alertmanager.Alert {
	labels := maps.Clone(n.cfg.ExtraLabels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, e.Labels)
	labels["alertname"], labels["alert"], labels["finding"] = alerts.EnrichmentAlertName, e.Alert, f.Short()
	labels["severity"] = n.cfg.SeverityLabel(severity)
	v := f.Verdict
	summary, desc := v.Title, description(v)
	// What the judgement says of this alert leads, when it says something: the rest of the candidate follows.
	for _, note := range v.Alerts {
		if note.Alert == e.Alert {
			summary, desc = note.Text, note.Text+" The whole candidate: "+v.Title+". "+desc
			break
		}
	}
	if f.Notified {
		desc = "Detective notified this before the alert, as finding " + f.Short() + ". " + desc
	}
	if e.Before {
		desc += " Judged before this alert joined."
	}
	a := alertmanager.Alert{
		Labels: labels,
		Annotations: map[string]string{
			"summary": plain(summary, 200), "description": plain(desc, 400), "verdict": v.Verdict, "confidence": v.Confidence,
		},
		StartsAt: e.Start,
		EndsAt:   now.Add(resendFor),
	}
	if !e.End.IsZero() {
		a.EndsAt = e.End
	}
	if n.Links != nil {
		for k, v := range n.Links(ctx, f, now) {
			if v != "" {
				a.Annotations[k] = v
			}
		}
		a.GeneratorURL = a.Annotations[FindingURL]
	}
	return a
}

func description(v agent.Verdict) string {
	d := v.Summary
	if len(v.Causes) > 0 {
		d += " Probable cause: " + v.Causes[0].Text
	}
	return d
}

// Send sends alerts to every Alertmanager. It fails only when none took them.
func (n *Notifier) Send(ctx context.Context, alerts []alertmanager.Alert) error {
	if len(alerts) == 0 || len(n.ams) == 0 {
		return nil
	}
	var errs []error
	for _, am := range n.ams {
		err := am.Post(ctx, alerts)
		if n.Posted != nil {
			n.Posted(am.Name(), err)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == len(n.ams) {
		return fmt.Errorf("no Alertmanager took the alerts: %w", errors.Join(errs...))
	}
	return nil
}

// plain makes text safe for any receiver: markup characters out, one line, at most n characters.
func plain(s string, n int) string {
	return truncate(strings.Join(strings.Fields(stripMarkup(s)), " "), n)
}

// stripMarkup removes markup characters rather than escaping them, so no receiver shows them double-escaped.
func stripMarkup(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || r == '&' {
			return -1
		}
		return r
	}, s)
}
