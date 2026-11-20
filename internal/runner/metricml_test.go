package runner

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
)

// queueWorld serves one host's queue depth with a daily cycle, and a fault of +150 for two hours from fault.
type queueWorld struct{ t0, fault time.Time }

func (w queueWorld) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	s := query.Series{Labels: map[string]string{"__name__": "queue_depth", "host": "h1", "job": "app"}}
	for t := start; !t.After(end); t = t.Add(step) {
		day := float64(t.Sub(w.t0)) / float64(24*time.Hour)
		v := 100 + 20*math.Sin(2*math.Pi*day) + float64(t.Unix()%7)/3.5 - 1
		if !t.Before(w.fault) && t.Before(w.fault.Add(2*time.Hour)) {
			v += 150
		}
		s.Points = append(s.Points, query.Point{T: t, V: v})
	}
	return []query.Series{s}, nil
}

// read is a metric's value.
func read(m prometheus.Metric) float64 {
	var d dto.Metric
	_ = m.Write(&d)
	return value(&d)
}

// TestMetricMLEvaluate runs the models as the loop does, after a warm start, through a fault: nothing until the warm
// start is done; then a join-only signal that opens no candidate on its own; then, once its family has met the open
// conditions, the same signal promoted, which opens one; and the metrics count each tier.
func TestMetricMLEvaluate(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	fault := t0.Add(56 * time.Hour)
	mc := config.DefaultMetricML()
	mc.Open.SustainedFor, mc.Open.SustainedRatio = mc.Join.SustainedFor, 2
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	tiers := metricml.NewTiers(rollupOf(mc.Join, time.Duration(mc.CloseAfter)), rollupOf(mc.Open, time.Duration(mc.CloseAfter)), mc.MaxCandidatesPerDay)
	live, err := metricml.NewLive(queueWorld{t0: t0, fault: fault}, metricml.LiveOptions{
		Selectors: []string{`{job="app"}`}, Step: time.Minute, Chunk: metricmlChunk, Config: metricml.DefaultConfig(), Mapping: mapping, Tiers: tiers,
	})
	if err != nil {
		t.Fatal(err)
	}
	ml := &mlState{live: live, ready: make(chan warmResult, 1), m: newMLMetrics(prometheus.NewRegistry()), log: slog.New(slog.DiscardHandler)}
	ctx := t.Context()

	var res detect.Result
	ml.evaluate(ctx, fault, &res)
	if ml.on || len(res.Opened) != 0 {
		t.Fatal("evaluated before the warm start was done")
	}
	ml.ready <- warmResult{err: live.Warm(ctx, t0, fault.Add(-time.Hour))}

	corr := correlate.New(time.UTC)
	var joinOnly, candidates int
	for at := fault.Add(-time.Hour + time.Minute); !at.After(fault.Add(3 * time.Hour)); at = at.Add(time.Minute) {
		var res detect.Result
		ml.evaluate(ctx, at, &res)
		for _, s := range res.Opened {
			if s.JoinOnly {
				joinOnly++
			}
		}
		opened, _, _ := corr.Update(res, at)
		corr.Refresh(ml.active())
		candidates += len(opened)
		if joinOnly == 1 && candidates > 0 && opened != nil && opened[0].Signals[0].JoinOnly {
			t.Fatalf("a candidate opened by a join-only signal: %+v", opened[0])
		}
	}
	if joinOnly != 1 || candidates != 1 {
		t.Errorf("%d join-only signals and %d candidates, want one of each: the signal, then its promotion", joinOnly, candidates)
	}
	for tier, want := range map[string]float64{"join": 1, "open": 1, "capped": 0} {
		if got := read(ml.m.signals.WithLabelValues(tier)); got != want {
			t.Errorf("detective_metricml_signals_total{tier=%q} = %v, want %v", tier, got, want)
		}
	}
	if read(ml.m.ready) != 1 || read(ml.m.series) != 1 || read(ml.m.samples) == 0 {
		t.Error("the ready, series and samples metrics weren't set")
	}
}

// TestMetricMLCheckpoints: every 10 minutes of data, the models' changed states are saved; when a save fails, the
// next saves every series and the intervals the failed one had; a stop saves what's left.
func TestMetricMLCheckpoints(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	mc := config.DefaultMetricML()
	tiers := metricml.NewTiers(rollupOf(mc.Join, time.Duration(mc.CloseAfter)), rollupOf(mc.Open, time.Duration(mc.CloseAfter)), 10)
	live, err := metricml.NewLive(queueWorld{t0: t0, fault: t0.Add(100 * time.Hour)}, metricml.LiveOptions{
		Selectors: []string{`{job="app"}`}, Step: time.Minute, Chunk: metricmlChunk, Config: metricml.DefaultConfig(),
		Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}), Tiers: tiers,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := t0.Add(50 * time.Hour)
	if err := live.Warm(t.Context(), t0, start); err != nil {
		t.Fatal(err)
	}
	var calls [][2]int
	fail := false
	ml := &mlState{live: live, ready: make(chan warmResult, 1), m: newMLMetrics(prometheus.NewRegistry()), log: slog.New(slog.DiscardHandler), savedAt: start}
	var through time.Time
	ml.save = func(_ context.Context, th time.Time, saved []metricml.Saved, ended []metricml.Ended) error {
		calls = append(calls, [2]int{len(saved), len(ended)})
		through = th
		if fail {
			return errors.New("the store is down")
		}
		return nil
	}
	ml.ready <- warmResult{}
	evaluate := func(minutes int) {
		for m := range minutes {
			var res detect.Result
			ml.evaluate(t.Context(), start.Add(time.Duration(m+1)*time.Minute), &res)
		}
	}
	evaluate(10)
	if len(calls) != 1 || calls[0][0] != 1 {
		t.Fatalf("after 10 minutes: saves %v, want one, of the series the warm start trained", calls)
	}
	if !through.Equal(start.Add(10 * time.Minute)) {
		t.Errorf("the checkpoint read through %v, want the last evaluation's %v", through, start.Add(10*time.Minute))
	}
	fail = true
	start = start.Add(10 * time.Minute)
	evaluate(10)
	fail = false
	start = start.Add(10 * time.Minute)
	evaluate(10)
	if len(calls) != 3 || calls[2][0] != 1 || ml.saveAll || ml.unsaved != nil {
		t.Errorf("saves %v, saveAll %v: want the one after the failure to save every series", calls, ml.saveAll)
	}
	ml.stop(t.Context(), start.Add(11*time.Minute))
	if len(calls) != 4 {
		t.Errorf("a stop didn't save: %v", calls)
	}
	if read(ml.m.saved) != 2 {
		t.Errorf("detective_metricml_saved_series_total = %v, want 2: the failed save's series aren't counted", read(ml.m.saved))
	}
}

// TestMetricMLProblems: a warm start that runs long is a problem; so is one that failed, until the models have
// learned from as much as a warm start reads; and so are evaluations taking more than half the interval.
func TestMetricMLProblems(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	mc := config.DefaultMetricML()
	live, err := metricml.NewLive(queueWorld{t0: t0.Add(-100 * time.Hour), fault: t0.Add(100 * time.Hour)}, metricml.LiveOptions{
		Selectors: []string{`{job="app"}`}, Step: time.Minute, Chunk: metricmlChunk, Config: metricml.DefaultConfig(),
		Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}), Tiers: metricml.NewTiers(rollupOf(mc.Join, 0), rollupOf(mc.Open, 0), 10),
	})
	if err != nil {
		t.Fatal(err)
	}
	ml := &mlState{
		live: live, ready: make(chan warmResult, 1), m: newMLMetrics(prometheus.NewRegistry()), log: slog.New(slog.DiscardHandler),
		warmStarted: t0, warmHours: 54, warmFor: 54 * time.Hour, savedAt: t0,
	}
	kinds := func(ps []Problem) []string {
		var ks []string
		for _, p := range ps {
			ks = append(ks, p.Kind)
		}
		return ks
	}
	if ps := ml.problems(t0.Add(10*time.Minute), time.Minute); len(ps) != 0 {
		t.Errorf("10 minutes into the warm start: %v, want none", kinds(ps))
	}
	if ps := ml.problems(t0.Add(31*time.Minute), time.Minute); len(ps) != 1 || ps[0].Kind != ProblemMetricMLWarming || !ps[0].Since.Equal(t0) {
		t.Errorf("31 minutes into the warm start: %+v, want it warming since the start", ps)
	}

	failed := t0.Add(40 * time.Minute)
	ml.ready <- warmResult{err: errors.New("the metrics store answered 503"), took: 40 * time.Minute, at: failed}
	var res detect.Result
	ml.evaluate(t.Context(), failed, &res)
	ps := ml.problems(failed.Add(time.Minute), time.Minute)
	if len(ps) != 1 || ps[0].Kind != ProblemMetricMLWarmFailed || !ps[0].Since.Equal(failed) || !strings.Contains(ps[0].Text, "503") {
		t.Errorf("after the warm start failed: %+v, want that problem, since then, with its error", ps)
	}
	if st := ml.stats(); !st.Ready || st.WarmError == "" || st.WarmSeconds != 2400 {
		t.Errorf("stats %+v: want ready, with the warm start's error and its 40 minutes", st)
	}
	if read(ml.m.warmFailed) != 1 {
		t.Error("detective_metricml_warm_start_failed isn't 1 after the warm start failed")
	}
	ml.evaluate(t.Context(), failed.Add(54*time.Hour), &res)
	if ps := ml.problems(failed.Add(54*time.Hour), time.Minute); len(ps) != 0 || read(ml.m.warmFailed) != 0 {
		t.Errorf("54 hours after the failure: %v and the gauge at %v, want it forgotten", kinds(ps), read(ml.m.warmFailed))
	}

	ml.history = nil
	for i := range slowOver {
		ml.history = append(ml.history, metricml.HistoryPoint{At: t0.Add(time.Duration(i) * time.Minute), Seconds: 40})
	}
	if ps := ml.problems(failed.Add(55*time.Hour), time.Minute); len(ps) != 1 || ps[0].Kind != ProblemMetricMLSlow {
		t.Errorf("40 seconds an evaluation every minute: %v, want it slow", kinds(ps))
	}
	if ps := ml.problems(failed.Add(55*time.Hour), 2*time.Minute); len(ps) != 0 {
		t.Errorf("40 seconds an evaluation every 2 minutes: %v, want none", kinds(ps))
	}
}

// TestMetricMLClosed: a closed candidate counts by the part the models' signals played in it, for the metric and the
// Status page; one without them doesn't count.
func TestMetricMLClosed(t *testing.T) {
	ml := &mlState{m: newMLMetrics(prometheus.NewRegistry())}
	mlSig := detect.Signal{ID: "metricml/x", Detector: metricml.DetectorName}
	dev := detect.Signal{ID: "deviation/x", Detector: "deviation"}
	for _, c := range []correlate.Candidate{
		{Signals: []detect.Signal{mlSig}},
		{Signals: []detect.Signal{dev, mlSig}},
		{Signals: []detect.Signal{dev, mlSig}},
		{Signals: []detect.Signal{dev}},
	} {
		ml.closed(c)
	}
	for role, want := range map[string]float64{correlate.RoleAlone: 1, correlate.RoleLed: 0, correlate.RoleJoined: 2} {
		if got := read(ml.m.candidates.WithLabelValues(role)); got != want {
			t.Errorf("detective_metricml_candidates_total{role=%q} = %v, want %v", role, got, want)
		}
	}
	if st := ml.stats(); st.Candidates[correlate.RoleJoined] != 2 || st.Candidates[correlate.RoleLed] != 0 {
		t.Errorf("stats' candidates = %v", st.Candidates)
	}
}

// TestMetricMLPrune: the intervals older than keep_intervals are deleted at the first evaluation, then once a day.
func TestMetricMLPrune(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	mc := config.DefaultMetricML()
	live, err := metricml.NewLive(queueWorld{t0: t0.Add(-100 * time.Hour), fault: t0.Add(100 * time.Hour)}, metricml.LiveOptions{
		Selectors: []string{`{job="app"}`}, Step: time.Minute, Chunk: metricmlChunk, Config: metricml.DefaultConfig(),
		Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}), Tiers: metricml.NewTiers(rollupOf(mc.Join, 0), rollupOf(mc.Open, 0), 10),
	})
	if err != nil {
		t.Fatal(err)
	}
	ml := &mlState{
		live: live, ready: make(chan warmResult, 1), m: newMLMetrics(prometheus.NewRegistry()), log: slog.New(slog.DiscardHandler),
		savedAt: t0, keep: time.Duration(mc.KeepIntervals),
	}
	var befores []time.Time
	ml.prune = func(_ context.Context, before time.Time) (int64, error) {
		befores = append(befores, before)
		return 0, nil
	}
	ml.ready <- warmResult{}
	for _, at := range []time.Time{t0, t0.Add(time.Minute), t0.Add(23 * time.Hour), t0.Add(24 * time.Hour)} {
		var res detect.Result
		ml.evaluate(t.Context(), at, &res)
	}
	if len(befores) != 2 || !befores[0].Equal(t0.Add(-30*24*time.Hour)) || !befores[1].Equal(t0.Add(-29*24*time.Hour)) {
		t.Errorf("pruned before %v: want 30 days before the first evaluation, and again a day later", befores)
	}
}
