package config

import (
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"
)

// Alerts is the investigation of firing alerts that Alertmanager sends to the server's webhook (internal/alerts):
// which alerts are taken, how many a day may open a candidate of their own, and how long one not heard again stays
// firing. Off by default. Which alerts come at all is Alertmanager's routes' choice.
type Alerts struct {
	Enabled bool `yaml:"enabled"`
	// Ignore are Alertmanager-style matchers, such as alertname="Watchdog": an alert any of them matches isn't taken.
	// Detective's own alerts never are.
	Ignore []string `yaml:"ignore"`
	// MaxPerDay caps the alerts taken in 24 hours whose signals may open a candidate of their own; beyond it they only
	// join the candidates open on their entities. 0 means no cap.
	MaxPerDay int `yaml:"max_per_day"`
	// ForgetAfter is how long a firing alert may go unheard before it's taken to have ended, when no Alertmanager's
	// API has said so first. Alertmanager sends a firing alert's group again every repeat_interval, 4 hours by default.
	ForgetAfter model.Duration `yaml:"forget_after"`
	// Enrichment is what Detective sends beside the alerts it investigated.
	Enrichment AlertsEnrichment `yaml:"enrichment"`
}

// AlertsEnrichment is the DetectiveEnrichment alerts sent beside the alerts of each rule on a candidate, carrying its
// judgement: their severity label, so routes can send them to a chat rather than a pager, and a daily cap.
type AlertsEnrichment struct {
	Severity Severity `yaml:"severity"`
	// MaxPerDay caps the enrichments first sent in 24 hours; beyond it, a new one isn't sent. 0 means no cap.
	MaxPerDay int `yaml:"max_per_day"`
}

// minAlertsForgetAfter is the shortest alerts.forget_after: longer than Alertmanager's group_interval and a short
// outage of it, so only alerts it has stopped sending are let go.
const minAlertsForgetAfter = time.Hour

// DefaultAlerts returns the defaults: off; on, at most 20 alerts a day opening candidates of their own, an alert
// unheard for 25 hours, beyond the default repeat_interval several times, taken to have ended, and enrichments at
// info, at most 50 a day.
func DefaultAlerts() Alerts {
	return Alerts{MaxPerDay: 20, ForgetAfter: model.Duration(25 * time.Hour), Enrichment: AlertsEnrichment{Severity: SeverityInfo, MaxPerDay: 50}}
}

// IgnoreMatchers returns Ignore, parsed; Validate has checked that each parses.
func (a Alerts) IgnoreMatchers() []labels.Matchers {
	out := make([]labels.Matchers, 0, len(a.Ignore))
	for _, s := range a.Ignore {
		if ms, err := labels.ParseMatchers(s); err == nil {
			out = append(out, ms)
		}
	}
	return out
}

func (a Alerts) validate() error {
	for _, s := range a.Ignore {
		ms, err := labels.ParseMatchers(s)
		if err != nil {
			return fmt.Errorf("ignore: %q: %w; want Alertmanager's matchers, such as alertname=\"Watchdog\"", s, err)
		}
		if len(ms) == 0 {
			return fmt.Errorf("ignore: %q matches every alert", s)
		}
	}
	if a.MaxPerDay < 0 {
		return fmt.Errorf("max_per_day: %d is negative; 0 means no cap", a.MaxPerDay)
	}
	if err := a.Enrichment.Severity.Validate(); err != nil {
		return fmt.Errorf("enrichment.severity: %w", err)
	}
	if a.Enrichment.MaxPerDay < 0 {
		return fmt.Errorf("enrichment.max_per_day: %d is negative; 0 means no cap", a.Enrichment.MaxPerDay)
	}
	if time.Duration(a.ForgetAfter) < minAlertsForgetAfter {
		return fmt.Errorf("forget_after: %s is shorter than %s, which would end alerts Alertmanager is still sending", a.ForgetAfter,
			model.Duration(minAlertsForgetAfter))
	}
	return nil
}

// errAlertsAuthOff is what a credential for the alerts webhook says while alerts are off.
var errAlertsAuthOff = errors.New("only the alerts webhook takes it, and alerts.enabled is off")
