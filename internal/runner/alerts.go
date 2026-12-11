package runner

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/tracing"
)

// keepEndedAlerts is how long alerts that ended stay in the store: the week the web UI's pages look back over.
const keepEndedAlerts = 7 * 24 * time.Hour

// alertsState is the alerts' intake and the Alertmanagers whose API says which alerts still fire.
type alertsState struct {
	intake *alerts.Intake
	ams    []*alertmanager.Client
}

// alertsMetrics are the intake's metrics: it's their Observer.
type alertsMetrics struct {
	received *prometheus.CounterVec
	ended    *prometheus.CounterVec
	signals  *prometheus.CounterVec
	firing   prometheus.Gauge
}

func newAlertsMetrics(reg *prometheus.Registry) *alertsMetrics {
	// The gauge without labels comes first: the metrics reference's test reads a metric's labels as the first list
	// after its name.
	m := &alertsMetrics{
		firing: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_alerts_firing", Help: "Alerts held as firing."}),
		received: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_alerts_received_total",
			Help: "Alerts in the webhook's notifications, by status (firing, resolved) and outcome: taken; own, Detective's own alerts; ignored, by alerts.ignore; unknown, a resolve of an alert not held.",
		}, []string{"status", "outcome"}),
		ended: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_alerts_ended_total",
			Help: "Alerts held as firing that ended, by why: resolved, as Alertmanager sent them; gone, from every Alertmanager's API; forgotten, unheard for alerts.forget_after.",
		}, []string{"why"}),
		signals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_alerts_signals_total",
			Help: "Signals the alerts made, by as: open, which may open a candidate of its own; join_only, beyond alerts.max_per_day, which only joins.",
		}, []string{"as"}),
	}
	reg.MustRegister(m.received, m.ended, m.signals, m.firing)
	for _, status := range []string{"firing", "resolved"} {
		for _, outcome := range []string{alerts.OutcomeTaken, alerts.OutcomeOwn, alerts.OutcomeIgnored} {
			m.received.WithLabelValues(status, outcome)
		}
	}
	m.received.WithLabelValues("resolved", alerts.OutcomeUnknown)
	for _, why := range []string{alerts.EndedResolved, alerts.EndedGone, alerts.EndedForgotten} {
		m.ended.WithLabelValues(why)
	}
	m.signals.WithLabelValues("open")
	m.signals.WithLabelValues("join_only")
	return m
}

func (m *alertsMetrics) Received(status, outcome string) {
	m.received.WithLabelValues(status, outcome).Inc()
}
func (m *alertsMetrics) Ended(why string) { m.ended.WithLabelValues(why).Inc() }
func (m *alertsMetrics) Firing(n int)     { m.firing.Set(float64(n)) }

func (m *alertsMetrics) Signal(joinOnly bool) {
	as := "open"
	if joinOnly {
		as = "join_only"
	}
	m.signals.WithLabelValues(as).Inc()
}

// startAlerts sets the alerts' intake up, with alerts.enabled: it takes back the alerts firing at the last stop, and
// the webhook's notifications go to it from then on.
func (r *Runner) startAlerts(ctx context.Context, eps *conn.Endpoints, mapping inventory.Mapping, now time.Time) error {
	cfg := r.cfg.Alerts
	if !cfg.Enabled {
		return nil
	}
	a := &alertsState{intake: alerts.New(cfg, mapping, r.st, newAlertsMetrics(r.reg), r.logs.alerts)}
	for _, ep := range eps.Alertmanagers {
		a.ams = append(a.ams, alertmanager.New(ep))
	}
	n, err := a.intake.Restore(ctx, now)
	if err != nil {
		return err
	}
	r.alerts = a
	r.api.SetAlerts(a.intake)
	r.logs.alerts.InfoContext(ctx, "alerts set up", "firing", n, "max_per_day", cfg.MaxPerDay, "ignore", len(cfg.Ignore),
		"checked_against", len(a.ams))
	return nil
}

// evaluate adds the alerts' signals to an evaluation up to to: first it ends the alerts no Alertmanager lists any
// more, when one answers.
func (a *alertsState) evaluate(ctx context.Context, r *Runner, to time.Time, res *detect.Result) {
	if a == nil {
		return
	}
	ctx, span := tracing.Start(ctx, "alerts evaluate")
	defer span.End()
	now := r.clk.Now()
	if len(a.ams) > 0 {
		listed, err := a.listed(ctx)
		if err != nil {
			res.Errors = append(res.Errors, &detect.ReadError{Part: "alertmanager alerts", Err: err})
		} else if err := a.intake.Reconcile(ctx, listed, now); err != nil {
			r.storeFailed(ctx, "alerts", err)
		}
	}
	opened, closed, err := a.intake.Evaluate(ctx, to, now)
	if err != nil {
		r.storeFailed(ctx, "alerts", err)
	}
	res.Opened = append(res.Opened, opened...)
	res.Closed = append(res.Closed, closed...)
	span.SetAttributes(attribute.Int("detective.signals.opened", len(opened)), attribute.Int("detective.signals.closed", len(closed)),
		attribute.Int("detective.alerts.firing", a.intake.Firing()))
}

// listed returns the fingerprints of the alerts the Alertmanagers that answer hold: an alert on any of a cluster's
// members still fires. It fails only when none answers.
func (a *alertsState) listed(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	var errs []error
	for _, am := range a.ams {
		as, err := am.Alerts(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, x := range as {
			out[x.Fingerprint] = true
		}
	}
	if len(errs) == len(a.ams) {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// active returns the signals of the alerts firing.
func (a *alertsState) active() []detect.Signal {
	if a == nil {
		return nil
	}
	return a.intake.Active()
}

// keepActive marks the alerts restored whose signals go on in resumed candidates.
func (a *alertsState) keepActive(keep func(detect.Signal) bool) []detect.Signal {
	if a == nil {
		return nil
	}
	return a.intake.KeepActive(keep)
}

// deleteEnded deletes the alerts that ended more than keepEndedAlerts before now.
func (a *alertsState) deleteEnded(ctx context.Context, r *Runner, now time.Time) {
	if a == nil {
		return
	}
	n, err := r.st.DeleteEndedAlerts(ctx, now.Add(-keepEndedAlerts))
	if err != nil {
		r.storeFailed(ctx, "alerts", err)
		return
	}
	if n > 0 {
		r.logs.alerts.DebugContext(ctx, "ended alerts deleted", "alerts", n)
	}
}
