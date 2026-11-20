package runner

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	runtimemetrics "runtime/metrics"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/tracing"
)

// metricmlChunk is how much history one of the models' queries reads, at the warm start or after a pause.
const metricmlChunk = 6 * time.Hour

// mlState is the learned models in the live loop. The warm start runs in the background from the start, so the
// other detectors don't wait for it; the loop takes the models over once it has finished, through ready.
type mlState struct {
	live  *metricml.Live
	ready chan error
	// mu guards the models between the loop, which applies each evaluation's samples, and the displays, which read
	// them; and on, whether the warm start has handed them over.
	mu  sync.RWMutex
	on  bool
	m   *mlMetrics
	log *slog.Logger
	// last and lastTiers are what the models had done at the last evaluation, for the counters' increments.
	last      metricml.Totals
	lastTiers metricml.TierStats
	// save writes a checkpoint; savedAt is when the last was, saveAll whether the next saves every series, after
	// one failed; unsaved are the intervals a failed checkpoint didn't write.
	save    func(ctx context.Context, saved []metricml.Saved, ended []metricml.Ended) error
	savedAt time.Time
	saveAll bool
	unsaved []metricml.Ended
	// history is the models' own numbers, a point an evaluation, over the last day, for the Metric ML page.
	history []metricml.HistoryPoint
}

// historyFor is how long the models' own numbers are kept for the Metric ML page.
const historyFor = 24 * time.Hour

// checkpointEvery is how often the models' changed states are saved, besides at a stop.
const checkpointEvery = 10 * time.Minute

// startMetricML sets the models up and starts their warm start, when the configuration turns them on.
func (r *Runner) startMetricML(ctx context.Context, pc *prom.Client, observe query.Observer, mapping inventory.Mapping, scrape time.Duration, now time.Time) error {
	mc := r.cfg.MetricML
	if !mc.Enabled {
		return nil
	}
	log := r.logs.metricml
	q := query.NewMetrics(pc, 2)
	q.KeepName, q.Observe, q.Log = true, observe, r.logs.query
	types := map[string]string{}
	if md, err := pc.Metadata(ctx, "", ""); err != nil {
		log.WarnContext(ctx, "no metric metadata: series are typed by their names alone", "err", err)
	} else {
		for name, ms := range md {
			if len(ms) > 0 {
				types[name] = string(ms[0].Type)
			}
		}
	}
	step := scrape
	if step <= 0 {
		step = time.Minute
	}
	cfg := metricml.DefaultConfig()
	cfg.Workers = mc.Workers
	closeAfter := time.Duration(mc.CloseAfter)
	tiers := metricml.NewTiers(rollupOf(mc.Join, closeAfter), rollupOf(mc.Open, closeAfter), mc.MaxCandidatesPerDay)
	live, err := metricml.NewLive(q, metricml.LiveOptions{
		Selectors: mc.Selectors, Step: step, Chunk: metricmlChunk, Config: cfg, Mapping: mapping, Types: types, Tiers: tiers,
	})
	if err != nil {
		return err
	}
	ml := &mlState{live: live, ready: make(chan error, 1), m: newMLMetrics(r.reg), log: log, savedAt: now}
	ml.save = func(ctx context.Context, saved []metricml.Saved, ended []metricml.Ended) error {
		ss := make([]store.MetricMLSeries, len(saved))
		for i, s := range saved {
			ss[i] = store.MetricMLSeries{Key: s.Key, Data: s.Data}
		}
		ivs := make([]store.MetricMLInterval, len(ended))
		for i, e := range ended {
			ivs[i] = store.MetricMLInterval{Key: e.Key, From: e.From, To: e.To}
		}
		err := r.st.SaveMetricML(ctx, ss, ivs, r.clk.Now())
		if err != nil {
			r.storeFailed(ctx, store.OpMetricML, err)
		}
		return err
	}
	r.metricml = ml
	if r.api != nil {
		r.api.SetMetricML(ml)
	}
	to := now.Add(-time.Duration(r.cfg.Detect.Lag))
	warm := time.Duration(mc.WarmStart)
	from := to.Add(-warm)
	// The models an earlier run saved spare learning again: the start reads only from its last checkpoint, and at
	// least a training window, which the next trainings learn from.
	saved, ended, err := r.st.MetricML(ctx, to.Add(-warm), to.Add(-cfg.TrainWindow))
	restored := 0
	switch {
	case err != nil:
		r.storeFailed(ctx, store.OpMetricML, err)
	case len(saved) > 0:
		ss := make([]metricml.Saved, len(saved))
		newest := time.Time{}
		for i, s := range saved {
			ss[i] = metricml.Saved{Key: s.Key, Data: s.Data}
			newest = later(newest, s.SavedAt)
		}
		es := make([]metricml.Ended, len(ended))
		for i, e := range ended {
			es[i] = metricml.Ended{Key: e.Key, From: e.From, To: e.To}
		}
		restored = live.Restore(ss, es)
		if restored > 0 {
			from = later(from, newest)
			if lastWindow := to.Add(-cfg.TrainWindow); lastWindow.Before(from) {
				from = lastWindow
			}
		}
	}
	ml.m.restored.Set(float64(restored))
	hours := to.Sub(from).Hours()
	log.Log(ctx, logging.LevelNotice, "warm start", "hours", hours, "restored", restored, "selectors", len(mc.Selectors), "step", step)
	go func() {
		ctx, span := tracing.Start(ctx, "metricml warm start", trace.WithNewRoot(),
			trace.WithAttributes(attribute.Float64("detective.hours", hours), attribute.Int("detective.metricml.restored", restored)))
		started := time.Now()
		err := live.Warm(ctx, from, to)
		// What the warm start read is garbage now, several times the models' size: give it back at once rather than
		// as the runtime gets round to it.
		debug.FreeOSMemory()
		t := live.Totals()
		span.SetAttributes(attribute.Int("detective.metricml.series", t.Series), attribute.Int("detective.metricml.models", t.Models))
		tracing.End(span, &err)
		took := time.Since(started)
		ml.m.warmSeconds.Set(took.Seconds())
		if err != nil {
			log.WarnContext(ctx, "warm start failed: the models learn as they go", "err", err, "duration", took.Round(time.Second))
		} else {
			log.Log(ctx, logging.LevelNotice, "warm start done", "series", t.Series, "models", t.Models, "duration", took.Round(time.Second))
		}
		ml.ready <- err
	}()
	return nil
}

func rollupOf(c config.MetricMLConditions, closeAfter time.Duration) metricml.RollupConfig {
	return metricml.RollupConfig{
		Share: c.Share, MinAnomalous: c.MinAnomalous, Hold: time.Duration(c.Hold), EscapeAfter: time.Duration(c.SustainedFor),
		EscapeRatio: c.SustainedRatio, Established: time.Duration(c.Established), CloseAfter: closeAfter,
	}
}

// evaluate runs the models up to to, once the warm start has finished, adding their signals and read errors to res.
// It reads without the lock, so the displays wait only while the samples are applied.
func (ml *mlState) evaluate(ctx context.Context, to time.Time, res *detect.Result) {
	ml.mu.RLock()
	on := ml.on
	ml.mu.RUnlock()
	if !on {
		select {
		case err := <-ml.ready:
			_ = err // the warm start logged a failure; either way the models evaluate, learning as they go
			ml.mu.Lock()
			ml.on = true
			ml.mu.Unlock()
			ml.m.ready.Set(1)
		default:
			return
		}
	}
	ctx, span := tracing.Start(ctx, "metricml evaluate")
	defer span.End()
	started := time.Now()
	b, err := ml.live.Read(ctx, to)
	if err != nil {
		res.Errors = append(res.Errors, &detect.ReadError{Part: "metricml", Err: err})
		tracing.Fail(span, err)
	}
	ml.mu.Lock()
	mr := ml.live.Apply(b)
	t, ts := ml.live.Totals(), ml.live.TierStats()
	var saved []metricml.Saved
	var ended []metricml.Ended
	due := to.Sub(ml.savedAt) >= checkpointEvery
	if due {
		saved, ended = ml.live.Checkpoint(ml.saveAll)
	}
	ml.mu.Unlock()
	if due {
		ml.checkpoint(ctx, to, saved, ended)
	}
	res.Opened = append(res.Opened, mr.Opened...)
	res.Closed = append(res.Closed, mr.Closed...)
	took := time.Since(started)
	ml.m.evalSeconds.Set(took.Seconds())
	ml.record(to, t, ts, took)
	ml.m.observe(ml.last, t, ml.lastTiers, ts)
	ml.last, ml.lastTiers = t, ts
	span.SetAttributes(attribute.Int("detective.metricml.series", t.Series), attribute.Int("detective.metricml.anomalous", t.Anomalous),
		attribute.Int("detective.signals.opened", len(mr.Opened)), attribute.Int("detective.signals.closed", len(mr.Closed)))
	if ml.log.Enabled(ctx, slog.LevelDebug) {
		ml.log.DebugContext(ctx, "evaluated", "series", t.Series, "models", t.Models, "anomalous", t.Anomalous, "signals_open", ts.Open,
			"signals_promoted", ts.OpenPromoted, "opened", len(mr.Opened), "closed", len(mr.Closed), "duration", time.Since(started))
	}
	for _, s := range mr.Opened {
		tier := "join"
		if !s.JoinOnly {
			tier = "open"
		}
		ml.log.InfoContext(ctx, "signal", "tier", tier, "id", s.ID, "start", s.Start.UTC(), "summary", s.Summary)
	}
}

// record adds a point to the history, what changed since ml.last, and drops the points older than a day.
func (ml *mlState) record(at time.Time, t metricml.Totals, ts metricml.TierStats, took time.Duration) {
	sample := []runtimemetrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	runtimemetrics.Read(sample)
	p := metricml.HistoryPoint{
		At: at, Series: t.Series, Anomalous: t.Anomalous, Lit: t.Lit, Samples: t.Scored - ml.last.Scored,
		KMeans: t.KMeans - ml.last.KMeans, Level: t.Level - ml.last.Level, Trained: t.Trained - ml.last.Trained,
		Join: ts.Open - ts.OpenPromoted, Open: ts.OpenPromoted, Seconds: took.Seconds(),
	}
	if sample[0].Value.Kind() == runtimemetrics.KindUint64 {
		p.HeapBytes = sample[0].Value.Uint64()
	}
	ml.mu.Lock()
	defer ml.mu.Unlock()
	cut := 0
	for cut < len(ml.history) && ml.history[cut].At.Before(at.Add(-historyFor)) {
		cut++
	}
	ml.history = append(ml.history[cut:], p)
}

// checkpoint writes what changed, outside the lock. After a failure the next checkpoint saves every series, and the
// intervals this one didn't write go with it.
func (ml *mlState) checkpoint(ctx context.Context, at time.Time, saved []metricml.Saved, ended []metricml.Ended) {
	if ml.save == nil {
		return // nowhere to save to
	}
	ended = append(ml.unsaved, ended...)
	if err := ml.save(ctx, saved, ended); err != nil {
		ml.saveAll, ml.unsaved = true, ended
		return
	}
	ml.savedAt, ml.saveAll, ml.unsaved = at, false, nil
	ml.m.saved.Add(float64(len(saved)))
	ml.log.DebugContext(ctx, "checkpoint", "series", len(saved), "intervals", len(ended))
}

// stop saves what changed since the last checkpoint, once the models evaluate.
func (ml *mlState) stop(ctx context.Context, at time.Time) {
	if ml == nil {
		return
	}
	ml.mu.Lock()
	if !ml.on {
		ml.mu.Unlock()
		return
	}
	saved, ended := ml.live.Checkpoint(ml.saveAll)
	ml.mu.Unlock()
	ml.checkpoint(ctx, at, saved, ended)
}

// active returns the models' open signals, once they evaluate.
func (ml *mlState) active() []detect.Signal {
	if ml == nil {
		return nil
	}
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	if !ml.on {
		return nil
	}
	return ml.live.Active()
}

// errWarming is what the displays get while the warm start runs.
var errWarming = fmt.Errorf("%w: the models are warming up: reading history to learn from", server.ErrUnavailable)

// Wall returns the LED wall: its frame, and its layout when version isn't the current one.
func (ml *mlState) Wall(version int) (metricml.WallView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	if !ml.on {
		return metricml.WallView{}, errWarming
	}
	return ml.live.Wall(version), nil
}

// Overview returns the models at a glance, with their own numbers over the last day.
func (ml *mlState) Overview() (metricml.OverviewView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	if !ml.on {
		return metricml.OverviewView{}, errWarming
	}
	v := ml.live.Overview()
	if len(ml.history) > 0 {
		v.History = slices.Clone(ml.history)
	}
	return v, nil
}

// SeriesDetail returns one series in detail.
func (ml *mlState) SeriesDetail(key string) (metricml.SeriesDetailView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	if !ml.on {
		return metricml.SeriesDetailView{}, errWarming
	}
	v, ok := ml.live.SeriesDetail(key)
	if !ok {
		return v, fmt.Errorf("%w: no series %s is modelled", server.ErrNotFound, key)
	}
	return v, nil
}

// Jury returns the jury on the series at pixel in the layout version, or one autopilot picks.
func (ml *mlState) Jury(version, pixel int) (metricml.JuryView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	if !ml.on {
		return metricml.JuryView{}, errWarming
	}
	j, ok := ml.live.Jury(version, pixel)
	if !ok {
		return j, fmt.Errorf("%w: no series has been scored yet", server.ErrUnavailable)
	}
	return j, nil
}

type mlMetrics struct {
	ready, warmSeconds, evalSeconds, series, models, anomalous, restored prometheus.Gauge
	samples, saved                                                       prometheus.Counter
	bits, trainings, retyped, signals                                    *prometheus.CounterVec
	open                                                                 *prometheus.GaugeVec
}

func newMLMetrics(reg *prometheus.Registry) *mlMetrics {
	g := func(name, help string) prometheus.Gauge {
		return prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
	}
	m := &mlMetrics{
		ready:       g("detective_metricml_ready", "1 once the models' warm start has finished and they evaluate."),
		warmSeconds: g("detective_metricml_warm_start_seconds", "How long the models' warm start took."),
		evalSeconds: g("detective_metricml_evaluation_seconds", "How long the models took at the last evaluation, reads included."),
		series:      g("detective_metricml_series", "Series modelled."),
		models:      g("detective_metricml_models", "Models in all the series' rings."),
		anomalous:   g("detective_metricml_anomalous_series", "Series anomalous now."),
		restored:    g("detective_metricml_restored_series", "Series the start restored from the store, their models saved by an earlier run."),
		saved: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "detective_metricml_saved_series_total", Help: "Series' states saved to the store, at the checkpoints and at a stop.",
		}),
		samples: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "detective_metricml_samples_scored_total", Help: "Samples the models scored.",
		}),
		bits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_bits_total", Help: "Samples the models found unusual, by bit: kmeans (shape) or level.",
		}, []string{"bit"}),
		trainings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_trainings_total", Help: "Trainings by outcome: trained, kept_old, too_few or absorbed.",
		}, []string{"outcome"}),
		retyped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_retyped_total", Help: "Series retyped by how they behaved: to rate (a counter typed as a gauge) or back to gauge.",
		}, []string{"to"}),
		signals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_signals_total", Help: "Signals by tier: join (opened, joining only), open (promoted) or capped (held back by the daily cap).",
		}, []string{"tier"}),
		open: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_metricml_open_signals", Help: "Signals open now, by tier: join or open.",
		}, []string{"tier"}),
	}
	reg.MustRegister(m.ready, m.warmSeconds, m.evalSeconds, m.series, m.models, m.anomalous, m.restored, m.samples, m.saved, m.bits,
		m.trainings, m.retyped, m.signals, m.open)
	return m
}

// observe sets the gauges to t and ts, and adds what changed since was and wasTiers to the counters.
func (m *mlMetrics) observe(was, t metricml.Totals, wasTiers, ts metricml.TierStats) {
	m.series.Set(float64(t.Series))
	m.models.Set(float64(t.Models))
	m.anomalous.Set(float64(t.Anomalous))
	add := func(c prometheus.Counter, now, before int) {
		if now > before {
			c.Add(float64(now - before))
		}
	}
	add(m.samples, t.Scored, was.Scored)
	add(m.bits.WithLabelValues("kmeans"), t.KMeans, was.KMeans)
	add(m.bits.WithLabelValues("level"), t.Level, was.Level)
	add(m.trainings.WithLabelValues("trained"), t.Trained-t.Absorbed, was.Trained-was.Absorbed)
	add(m.trainings.WithLabelValues("absorbed"), t.Absorbed, was.Absorbed)
	add(m.trainings.WithLabelValues("kept_old"), t.KeptOld, was.KeptOld)
	add(m.trainings.WithLabelValues("too_few"), t.TooFew, was.TooFew)
	add(m.retyped.WithLabelValues("rate"), t.Retyped, was.Retyped)
	add(m.retyped.WithLabelValues("gauge"), t.Reverted, was.Reverted)
	add(m.signals.WithLabelValues("join"), ts.Opened, wasTiers.Opened)
	add(m.signals.WithLabelValues("open"), ts.Promoted, wasTiers.Promoted)
	add(m.signals.WithLabelValues("capped"), ts.Capped, wasTiers.Capped)
	m.open.WithLabelValues("join").Set(float64(ts.Open - ts.OpenPromoted))
	m.open.WithLabelValues("open").Set(float64(ts.OpenPromoted))
}
