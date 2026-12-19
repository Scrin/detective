package runner

import (
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
)

// TestStats builds the Status page's numbers from the runner's state and its metrics: the same counts /metrics has,
// each signal with its configuration and last evaluation, the triage queue, and each Alertmanager's last post.
func TestStats(t *testing.T) {
	t0 := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.LLM = &config.LLM{
		Model: "example-model", ClassifyModel: "example-small-model", Currency: "EUR",
		Prices: map[string]config.LLMPrice{"example-model": {Input: 1, Output: 2}},
	}
	reg := prometheus.NewRegistry()
	sigs := []config.Signal{
		{Name: "node_cpu", PromQL: "x", Detectors: []string{config.DetectorDeviation, config.DetectorShift}},
		{Name: "log_volume_web", LogQL: "y", Detectors: []string{config.DetectorDeviation}},
	}
	r := &Runner{
		cfg: &cfg, clk: clock.NewManual(t0), reg: reg, m: newMetrics(reg), log: slog.New(slog.DiscardHandler),
		engine:     detect.New(detect.Settings{Interval: time.Minute}, detect.Sources{Metrics: &checkSource{}, Logs: &checkSource{}}, inventory.NewMapping(config.Entities{Preset: "compose"}), sigs, nil),
		signalInfo: map[string]config.Signal{"node_cpu": sigs[0], "log_volume_web": sigs[1]},
		setupInfo:  Setup{Model: "example-model", Prompt: "triage/9", Sources: []SourceInfo{{Name: "prometheus", Host: "metrics.example.com"}}},
		pending: map[string]*pendingTriage{
			"a@1": {first: t0.Add(-20 * time.Minute), inflight: true},
			"b@1": {first: t0.Add(-5 * time.Minute)},
		},
		unsent:     map[string]bool{"c@1": true},
		notifiedOn: []time.Time{t0.Add(-25 * time.Hour), t0.Add(-time.Hour)},
		amPosts:    map[string]lastPost{"alertmanager[0]": {at: t0.Add(-time.Minute), err: "503 Service Unavailable"}},
		lastTriage: &LastTriage{At: t0.Add(-2 * time.Minute), Seconds: 31, ShortID: "1234abcd", Verdict: "expected", Severity: "info"},
		findings: map[string]*finding.Finding{
			"new@1":      {ID: "new@1", Start: t0.Add(-3 * time.Hour), Notified: true, AlertStart: t0.Add(-time.Hour), Verdict: agent.Verdict{Severity: "warning"}},
			"old@1":      {ID: "old@1", Start: t0.Add(-50 * time.Hour), Notified: true, Verdict: agent.Verdict{Severity: "critical"}},
			"resolved@1": {ID: "resolved@1", Start: t0, Notified: true, AlertStart: t0, AlertEnd: t0, AlertEndReason: finding.AlertNoise},
			"quiet@1":    {ID: "quiet@1", Start: t0},
		},
	}
	r.status.Annotations = "on"
	r.m.evaluations.WithLabelValues("ok").Add(58)
	r.m.evaluations.WithLabelValues("error").Add(2)
	r.m.queries.WithLabelValues("prometheus", "ok").Add(100)
	r.m.queries.WithLabelValues("loki", "error").Add(3)
	r.m.llmUsage("triage", agent.Usage{
		Requests: 4, Retries: 1, PromptTokens: 11000, CompletionTokens: 1000, CachedTokens: 6600,
		Cost: 0.013, Currency: "EUR", CostFrom: "prices",
	}, nil)
	r.m.llmUsage("classify", agent.Usage{Requests: 1, PromptTokens: 900, Unpriced: 1}, errors.New("refused"))
	r.m.observeLLM(t.Context(), "classify", time.Second, &conn.HTTPError{StatusCode: 503})
	r.m.paced("triage", 2*time.Second)
	r.m.paced("triage", 4*time.Second)
	r.m.posted("alertmanager[0]", nil)
	r.m.posted("alertmanager[0]", errors.New("503"))
	r.m.loggedLine("INFO", "runner")
	r.m.loggedLine("INFO", "detect")
	r.m.loggedLine("WARN", "llm")

	st := r.stats(t0, []detect.SignalStat{{Name: "node_cpu", Series: 12, Took: 1500 * time.Millisecond}})
	if e := st.Evaluation; e.OK != 58 || e.Failed != 2 || len(e.Queries) != 2 || e.Queries[0] != (BackendStats{Backend: "loki", Errors: 3}) ||
		e.Queries[1] != (BackendStats{Backend: "prometheus", OK: 100}) {
		t.Errorf("evaluation = %+v", e)
	}
	if len(st.Signals) != 2 || st.Signals[0].Name != "node_cpu" || st.Signals[0].Series != 12 || st.Signals[0].Seconds != 1.5 ||
		!slices.Equal(st.Signals[0].Detectors, []string{"deviation", "shift"}) || st.Signals[0].Source != "metrics" || st.Signals[1].Source != "logs" {
		t.Errorf("signals = %+v", st.Signals)
	}
	if tr := st.Triage; tr.Waiting != 2 || tr.Judging != 1 || !tr.Oldest.Equal(t0.Add(-20*time.Minute)) || tr.Last == nil || tr.Last.ShortID != "1234abcd" {
		t.Errorf("triage = %+v", tr)
	}
	// The classify model had no price, and its provider reported no cost: it's named.
	if l := st.LLM; len(l.Purposes) != 2 || l.Purposes[0] != (PurposeStats{Purpose: "classify", Errors: 1, Tokens: 900, PromptTokens: 900}) ||
		l.Purposes[1] != (PurposeStats{Purpose: "triage", OK: 4, Retries: 1, Tokens: 12000, PromptTokens: 11000, CachedTokens: 6600, Cost: 0.013}) ||
		l.Errors["server"] != 1 || l.Paced != 2 || l.PacingWait != 3 || l.Currency != "EUR" || !l.Priced || !slices.Equal(l.Unpriced, []string{"example-small-model"}) {
		t.Errorf("llm = %+v", l)
	}
	if d := st.Delivery; d.Unsent != 1 || d.LastDay != 1 || d.Annotations != "on" || len(d.Alertmanagers) != 1 ||
		d.Alertmanagers[0] != (AlertmanagerStats{Name: "alertmanager[0]", Posts: 2, Errors: 1, Last: t0.Add(-time.Minute), LastError: "503 Service Unavailable"}) {
		t.Errorf("delivery = %+v", d)
	}
	// The alerts firing, the longest first: one notified before its alert's start was kept fires since its start.
	if f := st.Delivery.Firing; len(f) != 2 || f[0] != (FiringAlert{Finding: correlate.ShortID("old@1"), Severity: "critical", Since: t0.Add(-50 * time.Hour)}) ||
		f[1] != (FiringAlert{Finding: correlate.ShortID("new@1"), Severity: "warning", Since: t0.Add(-time.Hour)}) {
		t.Errorf("firing = %+v", f)
	}
	if st.Logged["INFO"] != 2 || st.Logged["WARN"] != 1 || st.Setup.Prompt != "triage/9" {
		t.Errorf("logged %v, setup %+v", st.Logged, st.Setup)
	}
}
