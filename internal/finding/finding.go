// Package finding is what Detective reports: findings, their lifecycle, and where they go — Grafana annotations and
// Alertmanager.
package finding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/agent"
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
}

// New makes the finding for candidate c from a verified verdict.
func New(c correlate.Candidate, cs *agent.Case) Finding {
	p := c.Primary()
	entity := map[string]string{}
	for _, r := range []struct{ label, value string }{
		{p.Entity.Scope.Label, p.Entity.Scope.Value}, {p.Entity.Group.Label, p.Entity.Group.Value}, {p.Entity.Workload.Label, p.Entity.Workload.Value},
	} {
		if r.label != "" {
			entity[r.label] = r.value
		}
	}
	return Finding{
		ID: c.ID, Fingerprint: c.Fingerprint, Start: c.Start, End: c.End, Entity: entity,
		Verdict: *cs.Verdict, Model: cs.Model, Prompt: cs.Prompt, Problems: cs.Problems,
	}
}

// Notifiable reports whether f should page or ping someone: an anomaly the model is at least fairly sure of, at
// min or above.
func (f Finding) Notifiable(min config.Severity) bool {
	return f.Verdict.Verdict == "anomaly" && f.Verdict.Confidence != "low" && atLeast(config.Severity(f.Verdict.Severity), min)
}

func atLeast(s, min config.Severity) bool {
	order := []config.Severity{config.SeverityInfo, config.SeverityWarning, config.SeverityCritical}
	return slices.Index(order, s) >= slices.Index(order, min)
}

// Short is a short, stable identifier for f, for alert labels and the CLI.
func (f Finding) Short() string {
	h := sha256.Sum256([]byte(f.ID))
	return hex.EncodeToString(h[:4])
}

// Notifier sends findings to every configured Alertmanager, as Prometheus does.
type Notifier struct {
	ams []*alertmanager.Client
	cfg config.NotifyAlertmanager
}

// NewNotifier returns a notifier for ams.
func NewNotifier(ams []*alertmanager.Client, cfg config.NotifyAlertmanager) *Notifier {
	return &Notifier{ams: ams, cfg: cfg}
}

// resendFor is how long Alertmanager keeps an alert firing after it was last sent; open findings are sent again
// well within it.
const resendFor = 10 * time.Minute

// Alert is f as an alert. Its labels identify f and never change while it's open; what changes goes in annotations.
func (n *Notifier) Alert(f Finding, now time.Time) alertmanager.Alert {
	labels := map[string]string{"alertname": "DetectiveFinding", "severity": n.cfg.SeverityLabel(config.Severity(f.Verdict.Severity)), "finding": f.Short()}
	maps.Copy(labels, f.Entity)
	maps.Copy(labels, n.cfg.ExtraLabels)
	a := alertmanager.Alert{
		Labels: labels,
		Annotations: map[string]string{
			"summary":     plain(f.Verdict.Title, 200),
			"description": plain(description(f), 400),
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
	return a
}

func description(f Finding) string {
	d := f.Verdict.Summary
	if len(f.Verdict.Causes) > 0 {
		d += " Probable cause: " + f.Verdict.Causes[0].Text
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
		if err := am.Post(ctx, alerts); err != nil {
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
