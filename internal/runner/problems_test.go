package runner

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/memlimit"
	"github.com/Scrin/detective/internal/query"
)

// TestProblems lists what's wrong now, worst first, each with what to do and the metric to graph; and nothing when
// all is well.
func TestProblems(t *testing.T) {
	t0 := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	clk := clock.NewManual(t0)
	cfg := config.Default()
	cfg.CustomSignals = []config.Signal{{Name: "queue_depth"}}
	r := &Runner{
		cfg: &cfg, clk: clk, logs: newLoggers(nil), m: newMetrics(prometheus.NewRegistry()),
		failing: map[string]readFailure{}, unsent: map[string]bool{}, pending: map[string]*pendingTriage{},
	}
	r.log = slog.New(slog.DiscardHandler)
	if got := r.problems(t0); len(got) != 0 {
		t.Fatalf("all well: %+v", got)
	}

	r.storeFailed(t.Context(), "finding", errors.New("disk I/O error"))
	r.failing["logs of scope web"] = readFailure{since: t0.Add(-5 * time.Minute), err: "client error: 401"}
	r.llmResult("triage", &conn.HTTPError{StatusCode: 429}, t0.Add(-40*time.Minute))
	r.llmResult("triage", &conn.HTTPError{StatusCode: 503}, t0.Add(-10*time.Minute))
	// Late by 45 minutes, after a planned wait of 25 between judgements; another queued an hour ago, not due yet.
	r.pending["c@1"] = &pendingTriage{first: t0.Add(-70 * time.Minute), wanted: t0.Add(-45 * time.Minute)}
	r.pending["c@2"] = &pendingTriage{first: t0.Add(-60 * time.Minute), wanted: t0.Add(5 * time.Minute)}
	r.unsent["c@3"], r.unsentSince = true, t0.Add(-2*time.Minute)
	r.unwritten = map[string]*unwrittenAnnotation{"c@4": {since: t0.Add(-3 * time.Minute)}, "c@5": {since: t0.Add(-time.Minute)}}
	r.annotationsOff = t0.Add(-time.Hour)
	r.skipped = []detect.Skipped{
		{Name: "kube_restarts", Reason: "no kube_pod_container_status_restarts_total series"}, // a catalogue signal for another stack
		{Name: "queue_depth", Reason: "no queue_depth series"},
		{Name: "node_cpu", Reason: "can't check for node_cpu_seconds_total: timeout", Failed: true},
	}
	r.plainCredentials = []string{"The credential for loki at loki.example.com:3100 goes over plain HTTP: use an https:// URL, " +
		"or reach it over a private network."}

	got := r.problems(t0)
	var kinds []string
	for _, p := range got {
		kinds = append(kinds, p.Kind)
		if p.Text == "" || p.Kind != ProblemPlainCredential && p.Metric == "" {
			t.Errorf("%s: no text or metric: %+v", p.Kind, p)
		}
	}
	want := []string{
		ProblemStoreFailing, ProblemReadsFailing, ProblemLLMFailing, ProblemTriageBehind, ProblemNotificationsUnsent,
		ProblemAnnotationsUnwritten, ProblemAnnotationsOff, ProblemSignalSkipped, ProblemSignalSkipped, ProblemPlainCredential,
	}
	if strings.Join(kinds, " ") != strings.Join(want, " ") {
		t.Fatalf("kinds\n got %v\nwant %v", kinds, want)
	}
	if p := got[2]; !p.Since.Equal(t0.Add(-40*time.Minute)) || !strings.Contains(p.Text, "(server)") {
		t.Errorf("LLM failing since its first failure, with the last one's class: %+v", p)
	}
	if p := got[3]; !p.Since.Equal(t0.Add(-45*time.Minute)) || !strings.Contains(p.Text, "waited 45 minutes past its time") {
		t.Errorf("triage behind, from when the latest candidate was due, not its planned wait: %+v", p)
	}
	if p := got[5]; !p.Since.Equal(t0.Add(-3*time.Minute)) || !strings.Contains(p.Text, "2 annotations") {
		t.Errorf("annotations unwritten, since the oldest failure: %+v", p)
	}
	if !strings.Contains(got[7].Text, "queue_depth") || !strings.Contains(got[8].Text, "node_cpu") {
		t.Errorf("skipped: your signal, then one whose check failed; not a catalogue signal without series: %+v", got[7:9])
	}

	// A success ends the LLM's run of failures; a store failure is forgotten half an hour after the last.
	r.llmResult("template classification", nil, t0)
	later := t0.Add(storeFailingFor + time.Minute)
	for _, p := range r.problems(later) {
		if p.Kind == ProblemLLMFailing || p.Kind == ProblemStoreFailing {
			t.Errorf("still listed: %+v", p)
		}
	}
}

func TestMinutes(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Minute: "1 minute", 47 * time.Minute: "47 minutes", time.Hour: "1 hour", 80*time.Minute + 20*time.Second: "1 hour 20 minutes",
		3 * time.Hour: "3 hours",
	} {
		if got := minutes(d); got != want {
			t.Errorf("minutes(%v) = %q, want %q", d, got, want)
		}
	}
}

// TestStalledFirst puts stalled evaluations first in the status, which the loop can't report itself.
func TestStalledFirst(t *testing.T) {
	t0 := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	clk := clock.NewManual(t0)
	r := &Runner{clk: clk, set: detect.Settings{Interval: time.Minute}}
	r.status = Status{Phase: "running", LastEvaluation: t0, Problems: []Problem{{Kind: ProblemAnnotationsOff, Text: "x"}}}
	if s := r.snapshot().(Status); len(s.Problems) != 1 {
		t.Fatalf("evaluating: %+v", s.Problems)
	}
	clk.Set(t0.Add(11 * time.Minute))
	s := r.snapshot().(Status)
	if len(s.Problems) != 2 || s.Problems[0].Kind != ProblemStalled || !s.Problems[0].Since.Equal(t0) || len(r.status.Problems) != 1 {
		t.Errorf("stalled: %+v; the loop's own %+v", s.Problems, r.status.Problems)
	}
}

// checkSource answers a signal's requires check from present, or fails while down.
type checkSource struct {
	present map[string]bool
	down    bool
}

func (c *checkSource) Range(_ context.Context, q string, start, _ time.Time, _ time.Duration) ([]query.Series, error) {
	switch {
	case c.down:
		return nil, errors.New("connection refused")
	case !c.present[strings.TrimSuffix(strings.TrimPrefix(q, "count("), ")")]:
		return nil, nil
	}
	return []query.Series{{Points: []query.Point{{T: start, V: 1}}}}, nil
}

// TestRecheckSkipped checks a failed check again at the next evaluation, and a metric without series every 10
// minutes, and watches a signal once its metric is there: off the skipped gauge, the status and the problems.
func TestRecheckSkipped(t *testing.T) {
	t0 := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	clk := clock.NewManual(t0)
	cfg := config.Default()
	src := &checkSource{present: map[string]bool{}, down: true}
	sigs := []config.Signal{
		{Name: "mimir_discarded", PromQL: "x", Requires: "cortex_build_info", Detectors: []string{config.DetectorHealth}},
		{Name: "kube_restarts", PromQL: "y", Requires: "kube_pod_info", Detectors: []string{config.DetectorHealth}},
	}
	r := &Runner{
		cfg: &cfg, clk: clk, logs: newLoggers(nil), m: newMetrics(prometheus.NewRegistry()),
		engine: detect.New(detect.Settings{Interval: time.Minute}, detect.Sources{Metrics: src}, inventory.NewMapping(config.Entities{Preset: "compose"}), sigs, nil),
	}
	r.skipped, r.recheckedAt = r.engine.Prune(t.Context(), t0), t0
	for _, s := range r.skipped {
		r.m.skipped.WithLabelValues(s.Name).Set(1)
	}
	if got := r.problems(t0); len(got) != 2 || got[0].Kind != ProblemSignalSkipped {
		t.Fatalf("checks failed: %+v", got)
	}

	src.down, src.present["cortex_build_info"] = false, true
	clk.Set(t0.Add(time.Minute))
	r.recheckSkipped(t.Context())
	if got := series(r.m.skipped); len(got) != 1 || got[`signal="kube_restarts"`] != 1 {
		t.Errorf("skipped gauge after the backend came back: %v", got)
	}
	if s := r.snapshot().(Status); !slices.Equal(s.Signals, []string{"mimir_discarded"}) || len(s.Skipped) != 1 {
		t.Errorf("status: watching %v, skipped %+v", s.Signals, s.Skipped)
	}
	if got := r.problems(clk.Now()); len(got) != 0 {
		t.Errorf("a catalogue signal without series is no problem: %+v", got)
	}

	// No more failed checks: the next is 10 minutes after the last.
	src.present["kube_pod_info"] = true
	clk.Set(t0.Add(5 * time.Minute))
	r.recheckSkipped(t.Context())
	if len(r.skipped) != 1 {
		t.Errorf("checked again before 10 minutes: %+v", r.skipped)
	}
	clk.Set(t0.Add(11 * time.Minute))
	r.recheckSkipped(t.Context())
	if len(r.skipped) != 0 || len(series(r.m.skipped)) != 0 || len(r.engine.Names()) != 2 {
		t.Errorf("after 10 minutes: skipped %+v, watching %v", r.skipped, r.engine.Names())
	}
}

// TestMemoryHigh: the heap left after a collection past 80% of the soft limit is a problem that says how near and
// what to do; at or under it, or with no limit, it isn't.
func TestMemoryHigh(t *testing.T) {
	limit := memlimit.Limit{Bytes: 1000 << 20, Source: memlimit.FromContainer}
	if _, ok := memoryHigh(limit, 800<<20); ok {
		t.Error("at 80%: a problem, want none")
	}
	if _, ok := memoryHigh(memlimit.Limit{Source: memlimit.FromNone}, 1<<40); ok {
		t.Error("without a limit: a problem, want none")
	}
	p, ok := memoryHigh(limit, 900<<20)
	if !ok || p.Kind != ProblemMemoryHigh || p.Metric != "go_gc_heap_live_bytes" ||
		!strings.Contains(p.Text, "900 MB after a collection, 90% of its memory limit of 1000 MB (90% of the container's limit)") ||
		!strings.Contains(p.Text, "metricml.push.max_series") {
		t.Errorf("at 90%%: %+v", p)
	}
}
