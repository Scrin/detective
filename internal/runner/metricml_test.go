package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/metricml/remotewrite"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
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

// newMLState returns the models as startMetricML sets them up, on queueWorld's series fed from t0 to fed, and a clock
// the test moves.
func newMLState(t *testing.T, t0, fault, fed time.Time, mc config.MetricML) (*mlState, *time.Time) {
	t.Helper()
	now := fed
	clock := func() time.Time { return now }
	live, err := metricml.NewLive(metricml.LiveOptions{
		Step: time.Minute, Config: metricml.DefaultConfig(), Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}),
		Tiers: metricml.NewTiers(rollupOf(mc.Join, time.Duration(mc.CloseAfter)), rollupOf(mc.Open, time.Duration(mc.CloseAfter)), mc.MaxCandidatesPerDay),
		Push:  metricml.PushOptions{ClusterLabel: "zone", ReplicaLabel: "__replica__"}, Now: clock, Backfill: mc.Backfill > 0,
		ForgetAfter: time.Duration(mc.ForgetAfter),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !fed.After(t0) {
		return &mlState{
			live: live, m: newMLMetrics(prometheus.NewRegistry()), log: slog.New(slog.DiscardHandler), now: clock,
			decoders: make(chan struct{}, pushDecoders), started: fed, savedAt: fed,
		}, &now
	}
	if err := live.FeedHistory(t.Context(), queueWorld{t0: t0, fault: fault}, []string{`{job="app"}`}, t0, fed); err != nil {
		t.Fatal(err)
	}
	return &mlState{
		live: live, m: newMLMetrics(prometheus.NewRegistry()), log: slog.New(slog.DiscardHandler), now: clock,
		decoders: make(chan struct{}, pushDecoders), started: fed, savedAt: fed,
	}, &now
}

// queueValue is queueWorld's value at t.
func queueValue(t0, fault, t time.Time) float64 {
	day := float64(t.Sub(t0)) / float64(24*time.Hour)
	v := 100 + 20*math.Sin(2*math.Pi*day) + float64(t.Unix()%7)/3.5 - 1
	if !t.Before(fault) && t.Before(fault.Add(2*time.Hour)) {
		v += 150
	}
	return v
}

// pushQueue pushes queueWorld's sample of step, scraped 53 seconds before it, as Prometheus would.
func pushQueue(t *testing.T, ml *mlState, t0, fault, step time.Time) error {
	t.Helper()
	body := remotewrite.Encode(remotewrite.Request{Series: []remotewrite.Series{{
		Labels:  []remotewrite.Label{{Name: "__name__", Value: "queue_depth"}, {Name: "host", Value: "h1"}, {Name: "job", Value: "app"}, {Name: "__replica__", Value: "a"}},
		Samples: []remotewrite.Sample{{Value: queueValue(t0, fault, step), Timestamp: step.Add(-53 * time.Second).UnixMilli()}},
	}}})
	return ml.RemoteWrite(t.Context(), body)
}

// TestMetricMLPush runs the models on pushed samples as the loop does, after their history, through a fault: a
// join-only signal that opens no candidate on its own; then, once its family has met the open conditions, the same
// signal promoted, which opens one; the metrics count each tier and the pushes; push taking nothing for five minutes
// is a problem; and a body that isn't remote_write is refused.
func TestMetricMLPush(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	fault := t0.Add(56 * time.Hour)
	mc := config.DefaultMetricML()
	mc.Open.SustainedFor, mc.Open.SustainedRatio = mc.Join.SustainedFor, 2
	ml, now := newMLState(t, t0, fault, fault.Add(-time.Hour), mc)
	ctx := t.Context()

	corr := correlate.New(time.UTC)
	var joinOnly, promoted, candidates int
	for step := fault.Add(-time.Hour + time.Minute); !step.After(fault.Add(3 * time.Hour)); step = step.Add(time.Minute) {
		*now = step.Add(-50 * time.Second)
		if err := pushQueue(t, ml, t0, fault, step); err != nil {
			t.Fatal(err)
		}
		*now = step
		var res detect.Result
		ml.evaluate(ctx, step, &res)
		for _, s := range res.Opened {
			if s.JoinOnly {
				joinOnly++
			} else {
				promoted++
			}
		}
		opened, _, _ := corr.Update(res, step)
		corr.Refresh(ml.active())
		candidates += len(opened)
		if joinOnly == 1 && promoted == 0 && len(opened) > 0 {
			t.Fatalf("a candidate opened by a join-only signal: %+v", opened[0])
		}
	}
	if joinOnly != 1 || promoted != 1 || candidates != 1 {
		t.Errorf("%d join-only and %d promoted signals, %d candidates: want the signal, then its promotion, which opens one", joinOnly, promoted, candidates)
	}
	for tier, want := range map[string]float64{"join": 1, "open": 1, "capped": 0} {
		if got := read(ml.m.signals.WithLabelValues(tier)); got != want {
			t.Errorf("detective_metricml_signals_total{tier=%q} = %v, want %v", tier, got, want)
		}
	}
	if read(ml.m.series) != 1 || read(ml.m.samples) == 0 {
		t.Error("the series and samples metrics weren't set")
	}
	if read(ml.m.pushSamples.WithLabelValues(metricml.PushAccepted)) < 200 || read(ml.m.pushSeries) != 1 || read(ml.m.pushBytes.WithLabelValues("decoded")) == 0 {
		t.Error("the push metrics weren't counted")
	}
	if ps := ml.problems(now.Add(4*time.Minute), time.Minute); slices.ContainsFunc(ps, func(p Problem) bool { return p.Kind == ProblemMetricMLPushSilent }) {
		t.Errorf("silent too soon: %+v", ps)
	}
	if ps := ml.problems(now.Add(6*time.Minute), time.Minute); !slices.ContainsFunc(ps, func(p Problem) bool { return p.Kind == ProblemMetricMLPushSilent }) {
		t.Errorf("problems %+v, want push silent after six minutes", ps)
	}
	if err := ml.RemoteWrite(ctx, []byte("not remote_write")); !errors.Is(err, server.ErrInvalid) {
		t.Errorf("a broken body: %v", err)
	}
}

// TestMetricMLCheckpoints: every 10 minutes, the models' changed states are saved; when a save fails, the next saves
// every series and the intervals the failed one had; a stop refuses pushes from then on, saves what's left, and where
// every series stands.
func TestMetricMLCheckpoints(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	start := t0.Add(50 * time.Hour)
	ml, now := newMLState(t, t0, t0.Add(100*time.Hour), start, config.DefaultMetricML())
	var calls [][2]int
	var positions []metricml.Position
	fail := false
	var through time.Time
	ml.save = func(_ context.Context, th time.Time, saved []metricml.Saved, ended []metricml.Ended, _ []string) error {
		calls = append(calls, [2]int{len(saved), len(ended)})
		through = th
		if fail {
			return errors.New("the store is down")
		}
		return nil
	}
	ml.savePositions = func(_ context.Context, ps []metricml.Position, _ time.Time) error {
		positions = ps
		return nil
	}
	evaluate := func(minutes int) {
		for m := range minutes {
			*now = start.Add(time.Duration(m+1) * time.Minute)
			var res detect.Result
			ml.evaluate(t.Context(), *now, &res)
		}
	}
	evaluate(10)
	if len(calls) != 1 || calls[0][0] != 1 {
		t.Fatalf("after 10 minutes: saves %v, want one, of the series its history trained", calls)
	}
	if !through.Equal(start.Add(10 * time.Minute)) {
		t.Errorf("the checkpoint stepped through %v, want the last evaluation's %v", through, start.Add(10*time.Minute))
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
	if len(calls) != 4 || len(positions) != 1 {
		t.Errorf("a stop saved %v and %d positions, want a checkpoint and the series' position", calls, len(positions))
	}
	if read(ml.m.saved) != 2 {
		t.Errorf("detective_metricml_saved_series_total = %v, want 2: the failed save's series aren't counted", read(ml.m.saved))
	}
	if err := pushQueue(t, ml, t0, t0.Add(100*time.Hour), start.Add(12*time.Minute)); !errors.Is(err, server.ErrBusy) {
		t.Errorf("a push after the stop: %v, want it refused as busy, for Prometheus to send again", err)
	}
}

// TestMetricMLForgets: a series silent for metricml.forget_after while data comes is let go at an evaluation,
// counted, and its saved state deleted at the next checkpoint, or the one after when that fails; a day without any
// data lets go of nothing.
func TestMetricMLForgets(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	start := t0.Add(50 * time.Hour)
	ml, now := newMLState(t, t0, t0.Add(100*time.Hour), start, config.DefaultMetricML())
	var forgets [][]string
	fail := true
	ml.save = func(_ context.Context, _ time.Time, _ []metricml.Saved, _ []metricml.Ended, forget []string) error {
		forgets = append(forgets, forget)
		if fail {
			return errors.New("the store is down")
		}
		return nil
	}
	evaluate := func(at time.Time) {
		*now = at
		var res detect.Result
		ml.evaluate(t.Context(), at, &res)
	}
	// Another series, h2, pushed every 10 minutes from from up to to.
	push := func(from, to time.Time) {
		for at := from; at.Before(to); at = at.Add(10 * time.Minute) {
			*now = at
			body := remotewrite.Encode(remotewrite.Request{Series: []remotewrite.Series{{
				Labels:  []remotewrite.Label{{Name: "__name__", Value: "queue_depth"}, {Name: "host", Value: "h2"}, {Name: "job", Value: "app"}, {Name: "__replica__", Value: "a"}},
				Samples: []remotewrite.Sample{{Value: 5, Timestamp: at.UnixMilli()}},
			}}})
			if err := ml.RemoteWrite(t.Context(), body); err != nil {
				t.Fatal(err)
			}
		}
	}
	evaluate(start.Add(25 * time.Hour))
	if read(ml.m.forgotten.WithLabelValues("silent")) != 0 {
		t.Fatalf("25 hours without any data: %v let go, want none", read(ml.m.forgotten.WithLabelValues("silent")))
	}
	back := start.Add(26 * time.Hour)
	push(back, back.Add(23*time.Hour))
	evaluate(back.Add(23 * time.Hour))
	if read(ml.m.forgotten.WithLabelValues("silent")) != 0 {
		t.Fatalf("silent for 23 hours of h2's data: %v let go, want none", read(ml.m.forgotten.WithLabelValues("silent")))
	}
	push(back.Add(23*time.Hour), back.Add(25*time.Hour))
	evaluate(back.Add(25 * time.Hour))
	key := "queue_depth,host=h1,job=app"
	if read(ml.m.forgotten.WithLabelValues("silent")) != 1 || len(forgets) == 0 || !slices.Equal(forgets[len(forgets)-1], []string{key}) {
		t.Fatalf("silent for 25 hours of h2's data: %v let go, deletes %v; want h1, its state deleted", read(ml.m.forgotten.WithLabelValues("silent")), forgets)
	}
	fail = false
	n := len(forgets)
	evaluate(back.Add(25*time.Hour + 10*time.Minute))
	evaluate(back.Add(25*time.Hour + 20*time.Minute))
	if len(forgets) != n+2 || !slices.Equal(forgets[n], []string{key}) || len(forgets[n+1]) != 0 {
		t.Errorf("deletes after the failure %v: want the failed one tried again, then none", forgets[n:])
	}
}

// TestMetricMLProblems: evaluations taking more than half the interval are a problem.
func TestMetricMLProblems(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	ml, _ := newMLState(t, t0, t0, t0, config.DefaultMetricML())
	ml.taken = t0
	kinds := func(ps []Problem) []string {
		var ks []string
		for _, p := range ps {
			ks = append(ks, p.Kind)
		}
		return ks
	}
	if ps := ml.problems(t0.Add(time.Minute), time.Minute); len(ps) != 0 {
		t.Errorf("at the start: %v, want none", kinds(ps))
	}
	for i := range slowOver {
		ml.history = append(ml.history, metricml.HistoryPoint{At: t0.Add(time.Duration(i) * time.Minute), Seconds: 40})
	}
	if ps := ml.problems(t0.Add(time.Minute), time.Minute); len(ps) != 1 || ps[0].Kind != ProblemMetricMLSlow {
		t.Errorf("40 seconds an evaluation every minute: %v, want it slow", kinds(ps))
	}
	if ps := ml.problems(t0.Add(time.Minute), 2*time.Minute); len(ps) != 0 {
		t.Errorf("40 seconds an evaluation every 2 minutes: %v, want none", kinds(ps))
	}
}

// TestMetricMLBackfill: a series new to the models is queued at the next evaluation and takes what its history
// taught; the metrics and the Status page count it; failing reads are a problem until a read goes through, and so is
// a series waiting an hour longer than the queue at metricml.backfill_rate and backfill_query_rate should take.
func TestMetricMLBackfill(t *testing.T) {
	start := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	mc := config.DefaultMetricML()
	ml, _ := newMLState(t, start, start.Add(100*time.Hour), start, mc)
	c := clock.NewManual(start)
	ml.backfill = metricml.NewBackfill(queueWorld{t0: start, fault: start.Add(100 * time.Hour)}, metricml.BackfillOptions{
		History: time.Duration(mc.Backfill), Rate: mc.BackfillRate, QueryRate: mc.BackfillQueryRate, Step: time.Minute,
		Config: metricml.DefaultConfig(), Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}), Clock: c, Observe: ml.backfilled,
	})
	ctx := t.Context()

	if err := pushQueue(t, ml, start, start.Add(100*time.Hour), start); err != nil {
		t.Fatal(err)
	}
	ml.evaluate(ctx, start, &detect.Result{})
	if n, oldest := ml.backfill.Waiting(); n != 1 || !oldest.Equal(start) || read(ml.m.backfillWaiting) != 1 || read(ml.m.backfillRemaining) != 1.5 {
		t.Fatalf("%d waiting since %v, gauges %v and %vs left: want the pushed series queued, 1.5s left (3 queries at 2 a second)",
			n, oldest, read(ml.m.backfillWaiting), read(ml.m.backfillRemaining))
	}
	if !ml.backfill.Step(ctx, ml.adopt) {
		t.Fatal("nothing backfilled")
	}
	points := float64(time.Duration(mc.Backfill)/time.Minute + 1)
	if tot := ml.live.Totals(); tot.Models < 16 {
		t.Errorf("%d models after %s of history, want a ring nearly full", tot.Models, time.Duration(mc.Backfill))
	}
	if found, got, queries := read(ml.m.backfilled.WithLabelValues("found")), read(ml.m.backfillPoints), read(ml.m.backfillQueries); found != 1 || got != points || queries != 3 {
		t.Errorf("found %v, %v points in %v queries: want 1, %v in 3", found, got, queries, points)
	}
	if b := ml.stats().Backfill; b == nil || b.Waiting != 0 || b.Remaining != 0 || b.Found != 1 || b.Error != "" || read(ml.m.backfillRemaining) != 0 {
		t.Errorf("Status: %+v, %vs left: want none waiting, none left, one found", b, read(ml.m.backfillRemaining))
	}

	// Failing reads: a problem until one goes through.
	ml.backfilled(metricml.BackfillReport{Query: "q", Series: 3, Err: errors.New("the metrics store answered 503"), Waiting: 3})
	if ps := ml.backfillProblems(start); len(ps) != 1 || ps[0].Kind != ProblemMetricMLBackfillFailing || read(ml.m.backfilled.WithLabelValues("failed")) != 3 {
		t.Errorf("after a failed read: %+v, %v failed: want it failing, 3 failed", ps, read(ml.m.backfilled.WithLabelValues("failed")))
	}
	ml.backfilled(metricml.BackfillReport{Query: "q", Series: 3, Found: 3})
	if ps := ml.backfillProblems(start); len(ps) != 0 {
		t.Errorf("after a read went through: %+v, want none", ps)
	}

	// Behind: a series waiting more than an hour longer than reading it at the rates takes is a problem.
	added := c.Now()
	ml.backfill.Add([]metricml.NewSeries{{Key: "k", Query: `{__name__="queue_depth", job="web"}`}})
	pace := ml.backfill.Takes()
	if pace != 1500*time.Millisecond {
		t.Errorf("one series should take %s, want 1.5s: 3 queries at 2 a second", pace)
	}
	if ps := ml.backfillProblems(added.Add(pace + time.Hour)); len(ps) != 0 {
		t.Errorf("waiting an hour past its pace: %+v, want none yet", ps)
	}
	if ps := ml.backfillProblems(added.Add(pace + time.Hour + time.Minute)); len(ps) != 1 || ps[0].Kind != ProblemMetricMLBackfillBehind {
		t.Errorf("waiting longer: %+v, want it behind", ps)
	}
}

// TestBackfillFailuresLogged: reads that fail one after another, as while the metrics store is away, are one warning
// with the first error, the others at DEBUG, and one line with how many failed once a read goes through; the next
// outage warns again. Every failure is counted.
func TestBackfillFailuresLogged(t *testing.T) {
	var buf bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelDebug}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	ml, now := newMLState(t, start, start, start, config.DefaultMetricML())
	ml.log = log
	fail := func(query, err string) {
		ml.backfilled(metricml.BackfillReport{Query: query, Series: 2, Err: errors.New(err), Waiting: 3})
	}
	fail("a", "EOF")
	*now = now.Add(20 * time.Second)
	fail("b", "server error: 502")
	fail("c", "EOF")
	*now = now.Add(40 * time.Second)
	ml.backfilled(metricml.BackfillReport{Query: "a", Series: 2, Found: 2, Waiting: 2})
	*now = now.Add(time.Hour)
	fail("b", "server error: 500")
	ml.backfilled(metricml.BackfillReport{Query: "b", Series: 2, Found: 2, Waiting: 1})

	var got []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var line map[string]any
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		switch line["msg"] {
		case "backfill failed":
			got = append(got, fmt.Sprintf("%v %v: %v", line["level"], line["query"], line["err"]))
		case "backfill reads again":
			got = append(got, fmt.Sprintf("%v again after %v, %v failed", line["level"], line["failed_for"], line["failed_reads"]))
		}
	}
	want := []string{
		"WARN a: EOF", "DEBUG b: server error: 502", "DEBUG c: EOF", "INFO again after 1m0s, 3 failed",
		"WARN b: server error: 500", "INFO again after 0s, 1 failed",
	}
	if !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
	if n := read(ml.m.backfilled.WithLabelValues("failed")); n != 8 {
		t.Errorf("%v series counted as failed, want 8", n)
	}
}

// TestMetricMLRestart: a stop saves the models, where each series stands, where the cap stands and each cluster's
// replica; the next start restores them all and takes the positions once, so the series' run goes on; a start after
// that, as after a crash, finds no positions.
func TestMetricMLRestart(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	fault := t0.Add(100 * time.Hour)
	stop := t0.Add(60 * time.Hour)
	r := &Runner{st: st, clk: clock.NewManual(stop), logs: newLoggers(nil), m: newMetrics(prometheus.NewRegistry())}
	mc := config.DefaultMetricML()
	ml, _ := newMLState(t, t0, fault, stop, mc)
	r.storeMetricML(ml)
	ml.saveAll = true
	// Where the daily cap stood: two promotions in the last day, one a day and a half ago, a signal promoted and one
	// held back.
	held := metricml.TierState{
		Promotions: []time.Time{stop.Add(-36 * time.Hour), stop.Add(-3 * time.Hour), stop.Add(-time.Hour)},
		Promoted:   []string{"metricml/queue_depth/host=h1/job=app"}, Capped: []string{"metricml/queue_depth/host=h2/job=app"},
	}
	ml.live.RestoreTiers(held, stop)
	// The HA replica each cluster's pushes were taken from.
	elected := map[string]string{"zone-a": "replica-b", "zone-b": "replica-a"}
	ml.live.RestoreElected(elected)
	ml.stop(ctx, stop)

	var promotions, replicas int
	start := func() *mlState {
		next, _ := newMLState(t, t0, fault, stop, mc)
		r.restoreMetricML(ctx, next, metricml.DefaultConfig(), stop.Add(2*time.Minute))
		promotions = r.restoreTiers(ctx, next, stop.Add(2*time.Minute))
		replicas = r.restoreElected(ctx, next)
		return next
	}
	next := start()
	if next.restored != 1 || next.resumed != 1 || read(next.m.resumed) != 1 {
		t.Fatalf("restored %d, resumed %d: want the series, and where it stood", next.restored, next.resumed)
	}
	if got := next.live.TierState(); promotions != 2 || !slices.Equal(got.Promoted, held.Promoted) || !slices.Equal(got.Capped, held.Capped) {
		t.Errorf("the cap after the restart: %d promotions, %+v; want the last day's two, and the promoted and capped signals", promotions, got)
	}
	if got := next.live.Elected(); replicas != 2 || !maps.Equal(got, elected) {
		t.Errorf("the replicas after the restart: %d, %v; want both clusters' as they were", replicas, got)
	}
	if again := start(); again.restored != 1 || again.resumed != 0 {
		t.Errorf("a start after that: restored %d, resumed %d; want the models, and no positions", again.restored, again.resumed)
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
	ml, now := newMLState(t, t0, t0, t0, mc)
	ml.keep = time.Duration(mc.KeepIntervals)
	var befores []time.Time
	ml.prune = func(_ context.Context, before time.Time) (int64, error) {
		befores = append(befores, before)
		return 0, nil
	}
	for _, at := range []time.Time{t0, t0.Add(time.Minute), t0.Add(23 * time.Hour), t0.Add(24 * time.Hour)} {
		*now = at
		var res detect.Result
		ml.evaluate(t.Context(), at, &res)
	}
	if len(befores) != 2 || !befores[0].Equal(t0.Add(-7*24*time.Hour)) || !befores[1].Equal(t0.Add(-6*24*time.Hour)) {
		t.Errorf("pruned before %v: want 7 days before the first evaluation, and again a day later", befores)
	}
}

// TestMetricMLChangeOn: the tiers find the change a signal followed among this evaluation's changes, not yet
// correlated, and among those the correlator kept; a change on another workload of the host isn't it.
func TestMetricMLChangeOn(t *testing.T) {
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	on := func(workload string) inventory.Entity {
		return inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}, Workload: inventory.Ref{Label: "container_name", Value: workload}}
	}
	kept := detect.Change{At: at, Kind: detect.ChangeRestart, Name: "start", Entity: on("api")}
	fresh := detect.Change{At: at.Add(time.Hour), Kind: detect.ChangeVersion, Name: "image", Entity: on("worker")}
	corr := correlate.New(time.UTC)
	corr.Update(detect.Result{Changes: []detect.Change{kept}}, at)
	ml := &mlState{changes: corr.Changes, fresh: []detect.Change{fresh}}
	if ch, ok := ml.changeOn(on("api"), at.Add(-time.Minute), at.Add(time.Minute)); !ok || ch.Kind != detect.ChangeRestart {
		t.Errorf("the api's restart, kept by the correlator: %+v, %v", ch, ok)
	}
	if ch, ok := ml.changeOn(on("worker"), at.Add(59*time.Minute), at.Add(61*time.Minute)); !ok || ch.Kind != detect.ChangeVersion {
		t.Errorf("the worker's new image, of this evaluation: %+v, %v", ch, ok)
	}
	if ch, ok := ml.changeOn(on("db"), at.Add(-time.Hour), at.Add(2*time.Hour)); ok {
		t.Errorf("the db found another workload's change: %+v", ch)
	}
}

// TestNewCorrelator: with the learned models on, the correlator keeps a change until the open conditions could have
// promoted a signal that followed it, however long they take; off, for ChangeWindow.
func TestNewCorrelator(t *testing.T) {
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	cfg := &config.Config{Location: time.UTC, MetricML: config.DefaultMetricML()}
	cfg.MetricML.Open.SustainedFor, cfg.MetricML.Open.Hold = model.Duration(6*time.Hour), model.Duration(time.Hour)
	for _, on := range []bool{true, false} {
		cfg.MetricML.Enabled = on
		corr := newCorrelator(cfg)
		corr.Update(detect.Result{Changes: []detect.Change{{At: at, Kind: detect.ChangeRestart, Name: "start"}}}, at)
		corr.Update(detect.Result{}, at.Add(metricml.ChangeLead+7*time.Hour))
		if got := len(corr.Changes()) == 1; got != on {
			t.Errorf("models on %v: the change is kept %v after the longest the conditions take", on, got)
		}
	}
}
