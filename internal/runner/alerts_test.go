package runner

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
	"github.com/Scrin/detective/internal/webapi"
)

// alertsRunner is a runner with alerts on over st, at clk, set up as setup sets the intake up.
func alertsRunner(t *testing.T, st *store.Store, clk *clock.Manual) (*Runner, *prometheus.Registry) {
	t.Helper()
	cfg := config.Default()
	cfg.Location = time.UTC
	cfg.Alerts.Enabled = true
	cfg.Entities.Preset = "compose"
	set := detect.NewSettings(cfg.Detect, time.UTC, time.Minute)
	reg := prometheus.NewRegistry()
	r := &Runner{
		cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clk, st: st, set: set, reg: reg,
		m: newMetrics(prometheus.NewRegistry()), corr: correlate.New(time.UTC),
		engine: detect.New(set, detect.Sources{}, inventory.Mapping{}, nil, nil), load: query.NewLoad(time.Hour),
		annotated: map[string]annotated{}, annIDs: map[string]int64{}, findings: map[string]*finding.Finding{}, pending: map[string]*pendingTriage{},
		lastSeen: map[string]correlate.Candidate{},
		api:      &webapi.API{Store: st, Clock: clk, Config: &cfg, Alerts: true},
	}
	if err := r.startAlerts(context.Background(), &conn.Endpoints{}, inventory.NewMapping(cfg.Entities), clk.Now()); err != nil {
		t.Fatal(err)
	}
	return r, reg
}

func notification(status string, start, end time.Time) []byte {
	ends := ""
	if !end.IsZero() {
		ends = fmt.Sprintf(`,"endsAt":%q`, end.Format(time.RFC3339))
	}
	return fmt.Appendf(nil, `{"version":"4","receiver":"detective","groupKey":"g","status":%q,"alerts":[{"status":%q,
		"labels":{"alertname":"DiskFull","host":"db1","compose_project":"shop","container_name":"postgres","severity":"critical"},
		"annotations":{"summary":"the disk is full"},"startsAt":%q%s,"fingerprint":"f1"}]}`, status, status, start.Format(time.RFC3339), ends)
}

// TestAlertsIntoCandidates: an alert sent to the webhook becomes a signal at the next evaluation and opens a candidate
// on its entity; across a restart it goes on in that candidate rather than opening another; resolved, its signal
// ends.
func TestAlertsIntoCandidates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := clock.NewManual(t0)
	r, reg := alertsRunner(t, st, clk)
	if err := r.api.ReceiveAlerts(ctx, notification("firing", t0.Add(-2*time.Minute), time.Time{})); err != nil {
		t.Fatal(err)
	}
	clk.Set(t0.Add(time.Minute))
	r.tick(ctx, t0.Add(-time.Minute), t0)
	open := r.corr.Open()
	if len(open) != 1 || len(open[0].Signals) != 1 {
		t.Fatalf("open: %+v", open)
	}
	c, s := open[0], open[0].Signals[0]
	if s.Detector != alerts.DetectorName || s.Name != "DiskFull" || s.Entity.String() != "host=db1/compose_project=shop/container_name=postgres" ||
		!s.Start.Equal(t0.Add(-2*time.Minute)) {
		t.Errorf("signal: %+v", s)
	}
	if v := gauge(t, reg, "detective_alerts_firing"); v != 1 {
		t.Errorf("detective_alerts_firing = %v", v)
	}

	// A restart: the alert is taken back, and goes on in the resumed candidate.
	if err := st.SetCursor(ctx, "evaluated", t0); err != nil {
		t.Fatal(err)
	}
	again, _ := alertsRunner(t, st, clk)
	if err := again.resumeLeftOpen(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Set(t0.Add(2 * time.Minute))
	again.tick(ctx, t0, t0.Add(time.Minute))
	if open := again.corr.Open(); len(open) != 1 || open[0].ID != c.ID || len(open[0].Signals) != 1 || !open[0].Signals[0].Active() {
		t.Errorf("after the restart: %+v", open)
	}

	// Resolved: the signal ends at the next evaluation that reaches its end.
	if err := again.api.ReceiveAlerts(ctx, notification("resolved", t0.Add(-2*time.Minute), t0.Add(90*time.Second))); err != nil {
		t.Fatal(err)
	}
	clk.Set(t0.Add(3 * time.Minute))
	again.tick(ctx, t0.Add(time.Minute), t0.Add(2*time.Minute))
	if open := again.corr.Open(); len(open) != 1 || open[0].Signals[0].Active() || !open[0].Signals[0].End.Equal(t0.Add(90*time.Second)) {
		t.Errorf("resolved: %+v", open)
	}
	if again.alerts.intake.Firing() != 0 {
		t.Errorf("firing: %d", again.alerts.intake.Firing())
	}
}

// gauge is the value of the gauge name in reg.
func gauge(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name && len(mf.GetMetric()) == 1 {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("no gauge %s", name)
	return 0
}
