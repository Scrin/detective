// Package alerts takes the firing alerts that Alertmanager sends to Detective's webhook and makes them signals, to be
// investigated like any other: an alert on an entity with a candidate open joins it, one on a quiet entity opens a
// candidate of its own. It keeps the alerts it holds in the store, so a restart keeps what's firing, and ends them when
// Alertmanager says they're resolved, when its API no longer lists them, or when they've gone unheard too long.
package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
)

// Detective's own alerts, which are never taken: a route sending everything to Detective would otherwise loop.
const (
	FindingAlertName    = "DetectiveFinding"
	EnrichmentAlertName = "DetectiveEnrichment"
)

// DetectorName is the detector of the signals alerts make.
const DetectorName = "alert"

// Outcomes of an alert received, for Observer.Received.
const (
	OutcomeTaken   = "taken"   // held, as firing or as resolved
	OutcomeOwn     = "own"     // one of Detective's own alerts
	OutcomeIgnored = "ignored" // matched alerts.ignore
	OutcomeUnknown = "unknown" // resolved, but not held: never taken, or already ended
)

// Why a held alert ended, for Observer.Ended.
const (
	EndedResolved  = "resolved"  // Alertmanager sent it as resolved
	EndedGone      = "gone"      // an Alertmanager's API listed it, and none does any more
	EndedForgotten = "forgotten" // unheard for alerts.forget_after
)

// goneGrace is how long after an alert was last heard of its absence from Alertmanager's API is believed: the members
// of a cluster learn of an alert a moment apart.
const goneGrace = 5 * time.Minute

// ErrInvalid is a body that isn't a webhook notification.
var ErrInvalid = errors.New("not an Alertmanager webhook notification")

// Message is a webhook notification: Alertmanager's (version 4), or Grafana alerting's webhook contact point, which
// sends the same fields and more. Only these are relied on.
type Message struct {
	Version  string         `json:"version"`
	GroupKey string         `json:"groupKey"`
	Receiver string         `json:"receiver"`
	Status   string         `json:"status"`
	Alerts   []MessageAlert `json:"alerts"`
	// TruncatedAlerts is how many alerts Alertmanager left out for its max_alerts.
	TruncatedAlerts int `json:"truncatedAlerts"`
}

// MessageAlert is one alert of a notification.
type MessageAlert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// Parse reads a webhook notification. Each alert needs an alertname, a status of firing or resolved, and a start; one
// without a fingerprint gets one from its labels, as Alertmanager's own.
func Parse(body []byte) (Message, error) {
	var m Message
	if err := json.Unmarshal(body, &m); err != nil {
		return Message{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if m.Alerts == nil {
		return Message{}, fmt.Errorf("%w: no alerts list", ErrInvalid)
	}
	for i := range m.Alerts {
		a := &m.Alerts[i]
		switch {
		case a.Labels["alertname"] == "":
			return Message{}, fmt.Errorf("%w: alert %d has no alertname label", ErrInvalid, i)
		case a.Status != "firing" && a.Status != "resolved":
			return Message{}, fmt.Errorf("%w: alert %d's status is %q, not firing or resolved", ErrInvalid, i, a.Status)
		case a.StartsAt.IsZero():
			return Message{}, fmt.Errorf("%w: alert %d has no startsAt", ErrInvalid, i)
		}
		if a.Fingerprint == "" {
			a.Fingerprint = Fingerprint(a.Labels)
		}
	}
	return m, nil
}

// Fingerprint is Alertmanager's fingerprint of an alert's labels, for senders that leave it out.
func Fingerprint(ls map[string]string) string {
	set := make(model.LabelSet, len(ls))
	for k, v := range ls {
		set[model.LabelName(k)] = model.LabelValue(v)
	}
	return set.Fingerprint().String()
}

// Alert is an alert held: as last received, with when it was first and last heard of.
type Alert struct {
	Fingerprint  string
	Labels       map[string]string
	Annotations  map[string]string
	GeneratorURL string
	StartsAt     time.Time
	// EndsAt is zero while the alert fires.
	EndsAt   time.Time
	Received time.Time
	LastSeen time.Time
	GroupKey string
	Receiver string
	// JoinOnly is an alert taken beyond alerts.max_per_day: its signal only joins candidates open on its entity.
	JoinOnly bool
}

// Name is the alert's alertname.
func (a Alert) Name() string { return a.Labels["alertname"] }

// Store keeps the alerts held across restarts.
type Store interface {
	// SaveAlerts writes each alert as it stands, by fingerprint and start.
	SaveAlerts(ctx context.Context, as []Alert) error
	// Alerts returns the alerts firing, and those received since since that have ended.
	Alerts(ctx context.Context, since time.Time) ([]Alert, error)
}

// Observer is told what the intake does, for metrics. Its methods may be called with the intake's lock held.
type Observer interface {
	// Received counts an alert of a notification, firing or resolved, by its outcome (Outcome*).
	Received(status, outcome string)
	// Ended counts a held alert that ended, by why (Ended*).
	Ended(why string)
	// Signal counts a signal an alert made, and whether it only joins.
	Signal(joinOnly bool)
	// Firing is how many alerts are held as firing.
	Firing(n int)
}

// Intake holds the firing alerts and makes their signals. It's safe for concurrent use: the server's handler
// receives while the evaluation loop takes signals.
type Intake struct {
	cfg     config.Alerts
	ignore  []labels.Matchers
	mapping inventory.Mapping
	store   Store
	obs     Observer
	log     *slog.Logger

	mu     sync.Mutex
	firing map[string]*held
	// ending are the signals of alerts that ended since the last evaluation, which closes them.
	ending []detect.Signal
	// taken are when alerts that may open candidates were taken, over the last 24 hours, for the cap.
	taken []time.Time
}

// held is an alert firing, whether its signal has gone out, and whether an Alertmanager's API has listed it: only
// then can its absence from them end it. An alert from Grafana's own alerting, or from an Alertmanager Detective
// doesn't read, is never listed.
type held struct {
	Alert
	opened, listed bool
}

// New returns an intake for cfg. obs and log may be nil.
func New(cfg config.Alerts, mapping inventory.Mapping, st Store, obs Observer, log *slog.Logger) *Intake {
	if obs == nil {
		obs = noObserver{}
	}
	return &Intake{
		cfg: cfg, ignore: cfg.IgnoreMatchers(), mapping: mapping, store: st, obs: obs, log: logging.Or(log),
		firing: map[string]*held{},
	}
}

// Restore takes back the alerts firing at the last stop, and counts those taken over the day before now against the
// cap. Their signals go out at the next evaluation, but those KeepActive keeps.
func (in *Intake) Restore(ctx context.Context, now time.Time) (int, error) {
	as, err := in.store.Alerts(ctx, now.Add(-24*time.Hour))
	if err != nil {
		return 0, err
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, a := range as {
		if !a.JoinOnly && now.Sub(a.Received) < 24*time.Hour {
			in.taken = append(in.taken, a.Received)
		}
		if a.EndsAt.IsZero() {
			in.firing[a.Fingerprint] = &held{Alert: a}
		}
	}
	slices.SortFunc(in.taken, time.Time.Compare)
	in.obs.Firing(len(in.firing))
	return len(in.firing), nil
}

// KeepActive marks the restored alerts whose signals keep reports as going on in their candidates, so they aren't
// sent again as new, and returns those signals.
func (in *Intake) KeepActive(keep func(detect.Signal) bool) []detect.Signal {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []detect.Signal
	for _, h := range in.sorted() {
		if s := in.signal(h.Alert); keep(s) {
			h.opened = true
			out = append(out, s)
		}
	}
	return out
}

// Receive takes a notification's alerts at now: a firing one is held, a resolved one ends the alert held. It writes
// what changed to the store, and fails when it can't, so Alertmanager sends the notification again.
func (in *Intake) Receive(ctx context.Context, m Message, now time.Time) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	var changed []Alert
	for _, ma := range m.Alerts {
		outcome := in.take(ctx, ma, m, now, &changed)
		in.obs.Received(ma.Status, outcome)
		if in.log.Enabled(ctx, slog.LevelDebug) {
			in.log.DebugContext(ctx, "alert received", "alert", ma.Labels["alertname"], "status", ma.Status, "fingerprint", ma.Fingerprint,
				"outcome", outcome, "receiver", m.Receiver)
		}
	}
	if m.TruncatedAlerts > 0 {
		in.log.WarnContext(ctx, "alerts left out", "truncated", m.TruncatedAlerts, "receiver", m.Receiver,
			"hint", "raise max_alerts in the receiver's webhook_config, or 0 for no limit")
	}
	in.obs.Firing(len(in.firing))
	if len(changed) == 0 {
		return nil
	}
	return in.store.SaveAlerts(ctx, changed)
}

// take holds or ends one alert of a notification, adding what changed to changed, and says what became of it.
func (in *Intake) take(ctx context.Context, ma MessageAlert, m Message, now time.Time, changed *[]Alert) string {
	switch name := ma.Labels["alertname"]; {
	case name == FindingAlertName || name == EnrichmentAlertName:
		return OutcomeOwn
	case slices.ContainsFunc(in.ignore, func(ms labels.Matchers) bool { return matches(ms, ma.Labels) }):
		return OutcomeIgnored
	}
	h := in.firing[ma.Fingerprint]
	if ma.Status == "resolved" {
		if h == nil || ma.StartsAt.Before(h.StartsAt) {
			return OutcomeUnknown // never held, or an earlier episode's
		}
		end := ma.EndsAt
		if end.IsZero() || end.After(now) {
			end = now
		}
		in.end(h, end, EndedResolved)
		*changed = append(*changed, h.Alert)
		return OutcomeTaken
	}
	if h != nil && ma.StartsAt.After(h.StartsAt) {
		// The same labels firing again after a resolve that never came: the earlier episode ends where this begins.
		in.end(h, ma.StartsAt, EndedResolved)
		*changed = append(*changed, h.Alert)
		h = nil
	}
	if h == nil {
		h = &held{Alert: Alert{Fingerprint: ma.Fingerprint, Labels: maps.Clone(ma.Labels), StartsAt: ma.StartsAt, Received: now}}
		h.JoinOnly = in.capped(now)
		if !h.JoinOnly {
			in.taken = append(in.taken, now)
		}
		in.firing[ma.Fingerprint] = h
		in.log.InfoContext(ctx, "alert taken", "alert", h.Name(), "fingerprint", h.Fingerprint, "since", h.StartsAt.UTC(),
			"join_only", h.JoinOnly, "receiver", m.Receiver)
	}
	h.Annotations = maps.Clone(ma.Annotations)
	h.GeneratorURL, h.LastSeen, h.GroupKey, h.Receiver = ma.GeneratorURL, now, m.GroupKey, m.Receiver
	*changed = append(*changed, h.Alert)
	return OutcomeTaken
}

// capped reports whether alerts.max_per_day alerts that may open candidates were taken in the 24 hours before now.
func (in *Intake) capped(now time.Time) bool {
	in.taken = slices.DeleteFunc(in.taken, func(t time.Time) bool { return now.Sub(t) >= 24*time.Hour })
	return in.cfg.MaxPerDay > 0 && len(in.taken) >= in.cfg.MaxPerDay
}

// end ends a held alert at end: it's no longer held, and its signal, if it went out, closes at the next evaluation.
func (in *Intake) end(h *held, end time.Time, why string) {
	h.EndsAt = end
	delete(in.firing, h.Fingerprint)
	if h.opened {
		in.ending = append(in.ending, in.signal(h.Alert))
	}
	in.obs.Ended(why)
}

// Reconcile ends the alerts held as firing that the Alertmanagers listed before and no longer do, listed being the
// fingerprints of those they hold, read at now. Alerts they never listed, such as Grafana's own, are left to their
// resolve and to alerts.forget_after. Only alerts last heard of more than goneGrace before are ended: a cluster's
// members learn of an alert a moment apart.
func (in *Intake) Reconcile(ctx context.Context, listed map[string]bool, now time.Time) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	var changed []Alert
	for _, h := range in.sorted() {
		if listed[h.Fingerprint] {
			h.listed = true
			continue
		}
		if h.listed && now.Sub(h.LastSeen) > goneGrace {
			in.end(h, now, EndedGone)
			changed = append(changed, h.Alert)
		}
	}
	in.obs.Firing(len(in.firing))
	if len(changed) == 0 {
		return nil
	}
	in.log.DebugContext(ctx, "alerts gone from alertmanager", "alerts", len(changed))
	return in.store.SaveAlerts(ctx, changed)
}

// Evaluate returns the signals of an evaluation up to to: those of the alerts taken that started by then, and those
// of the alerts that ended by then; first it ends the alerts unheard for alerts.forget_after at now. An evaluation
// runs behind the clock, so an alert just taken can start, or end, after its to: its signal waits for the next.
func (in *Intake) Evaluate(ctx context.Context, to, now time.Time) (opened, closed []detect.Signal, err error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	var changed []Alert
	for _, h := range in.sorted() {
		if now.Sub(h.LastSeen) >= time.Duration(in.cfg.ForgetAfter) {
			in.end(h, now, EndedForgotten)
			changed = append(changed, h.Alert)
		}
	}
	for _, h := range in.sorted() {
		if !h.opened && !h.StartsAt.After(to) {
			h.opened = true
			opened = append(opened, in.signal(h.Alert))
			in.obs.Signal(h.JoinOnly)
		}
	}
	var later []detect.Signal
	for _, s := range in.ending {
		if s.End.After(to) {
			later = append(later, s)
		} else {
			closed = append(closed, s)
		}
	}
	in.ending = later
	in.obs.Firing(len(in.firing))
	if len(changed) > 0 {
		err = in.store.SaveAlerts(ctx, changed)
	}
	return opened, closed, err
}

// Active returns the signals of the alerts firing whose signals have gone out.
func (in *Intake) Active() []detect.Signal {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []detect.Signal
	for _, h := range in.sorted() {
		if h.opened {
			out = append(out, in.signal(h.Alert))
		}
	}
	return out
}

// Firing returns how many alerts are held as firing.
func (in *Intake) Firing() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.firing)
}

// sorted returns the alerts held, by start and fingerprint, so signals go out in a stable order.
func (in *Intake) sorted() []*held {
	hs := slices.Collect(maps.Values(in.firing))
	slices.SortFunc(hs, func(a, b *held) int {
		return cmpTime(a.StartsAt, b.StartsAt, strings.Compare(a.Fingerprint, b.Fingerprint))
	})
	return hs
}

func cmpTime(a, b time.Time, tie int) int {
	if c := a.Compare(b); c != 0 {
		return c
	}
	return tie
}

// summaryMax is the most characters of an alert's own summary and description a signal's summary carries.
const summaryMax = 400

// signal is the signal of a; see Signal.
func (in *Intake) signal(a Alert) detect.Signal { return Signal(in.mapping, a) }

// Signal is the signal of a: its entity from its labels, as a series' would be; one whose labels name no entity is
// its alertname's, so it opens a candidate of its own, or joins one of the same alert.
func Signal(mapping inventory.Mapping, a Alert) detect.Signal {
	ent := mapping.Resolve(inventory.SourceAlerts, a.Labels)
	if ent.Scope.Value == "" && ent.Group.Value == "" && ent.Workload.Value == "" {
		ent.Workload = inventory.Ref{Label: "alertname", Value: a.Name()}
	}
	text := "the alert " + a.Name() + " is firing"
	var said []string
	for _, k := range []string{"summary", "description", "message"} {
		if d := strings.TrimSpace(a.Annotations[k]); d != "" && !slices.Contains(said, d) {
			said = append(said, d)
		}
	}
	if len(said) > 0 {
		text += ": " + oneLine(strings.Join(said, " — "), summaryMax)
	}
	return detect.Signal{
		ID: DetectorName + "/" + a.Name() + "/" + a.Fingerprint, Detector: DetectorName, Name: a.Name(), Entity: ent,
		Labels: maps.Clone(a.Labels), Start: a.StartsAt, End: a.EndsAt, Summary: text, JoinOnly: a.JoinOnly,
	}
}

// oneLine is s on one line, at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// matches reports whether every matcher in ms matches ls, a label absent being the empty string, as in Alertmanager.
func matches(ms labels.Matchers, ls map[string]string) bool {
	for _, m := range ms {
		if !m.Matches(ls[m.Name]) {
			return false
		}
	}
	return true
}

type noObserver struct{}

func (noObserver) Received(string, string) {}
func (noObserver) Ended(string)            {}
func (noObserver) Signal(bool)             {}
func (noObserver) Firing(int)              {}
