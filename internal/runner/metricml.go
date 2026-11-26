package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	runtimemetrics "runtime/metrics"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/metricml/remotewrite"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/tracing"
)

// mlState is the learned models in the live loop. They take their samples pushed, by remote_write; a start restores
// what an earlier run saved, and where its series stood at its stop, and reads no history.
type mlState struct {
	live *metricml.Live
	// started is when the models were set up; restored, the series whose models the start restored, and resumed,
	// those it put back where they stood at the last stop.
	started   time.Time
	restored  int
	resumed   int
	capPerDay int
	// mu guards the models between the loop, which steps them each evaluation, the pushes, which feed them, and the
	// displays, which read them; and stopping, set at a stop, from when pushes are refused.
	mu       sync.RWMutex
	stopping bool
	m        *mlMetrics
	log      *slog.Logger
	// last and lastTiers are what the models had done at the last evaluation, for the counters' increments.
	last      metricml.Totals
	lastTiers metricml.TierStats
	// save writes a checkpoint; savedAt is when the last was, saveAll whether the next saves every series, after
	// one failed; unsaved are the intervals a failed checkpoint didn't write. savePositions writes where the series
	// stand, at a stop.
	save          func(ctx context.Context, through time.Time, saved []metricml.Saved, ended []metricml.Ended) error
	savePositions func(ctx context.Context, ps []metricml.Position, at time.Time) error
	savedAt       time.Time
	saveAll       bool
	unsaved       []metricml.Ended
	// lastSave is when a checkpoint last went through, and savedSeries how many series' states they saved.
	lastSave    time.Time
	savedSeries int
	// candidates counts the closed candidates the models' signals took part in, by role: alone, led or joined.
	candidates map[string]int
	// keep is metricml.keep_intervals, 0 for good; prune deletes the intervals that ended before a time, a day after
	// prunedAt, the first evaluation's included.
	keep     time.Duration
	prune    func(ctx context.Context, before time.Time) (int64, error)
	prunedAt time.Time
	// history is the models' own numbers, a point an evaluation, over the last day, for the Metric ML page.
	history []metricml.HistoryPoint
	// changed is closed when the models change, as pushes are fed and at each evaluation, and replaced: the live
	// displays' streams wait on it (Changes).
	changesMu sync.Mutex
	changed   chan struct{}
	// now is the clock; decoders, the decodes that may run at once; taken, when a push last had a sample taken.
	now      func() time.Time
	decoders chan struct{}
	taken    time.Time
}

// Limits on pushes: a request's body as sent and decoded; how many decode at once, and how long one waits for its
// turn before it's told to come back.
const (
	maxPushBody    = 10 << 20
	maxPushDecoded = 64 << 20
	pushDecoders   = 2
	pushWait       = 10 * time.Second
	// pushSilent is how long push may take nothing before it's a problem, once the models have run as long.
	pushSilent = 5 * time.Minute
)

// historyFor is how long the models' own numbers are kept for the Metric ML page.
const historyFor = 24 * time.Hour

// checkpointEvery is how often the models' changed states are saved, besides at a stop.
const checkpointEvery = 10 * time.Minute

// pruneEvery is how often the intervals older than metricml.keep_intervals are deleted.
const pruneEvery = 24 * time.Hour

// startMetricML sets the models up, when the configuration turns them on: what an earlier run saved is restored, and
// they take pushes from then on.
func (r *Runner) startMetricML(ctx context.Context, pc *prom.Client, mapping inventory.Mapping, scrape time.Duration, now time.Time) error {
	mc := r.cfg.MetricML
	if !mc.Enabled {
		return nil
	}
	log := r.logs.metricml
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
	live, err := metricml.NewLive(metricml.LiveOptions{
		Step: step, Config: cfg, Mapping: mapping, Types: types, Tiers: tiers, Now: r.clk.Now,
		Push: metricml.PushOptions{
			ClusterLabel: mc.Push.ClusterLabel, ReplicaLabel: mc.Push.ReplicaLabel, Failover: time.Duration(mc.Push.Failover), MaxSeries: mc.Push.MaxSeries,
		},
	})
	if err != nil {
		return err
	}
	ml := &mlState{
		live: live, m: newMLMetrics(r.reg), log: log, savedAt: now, started: now, capPerDay: mc.MaxCandidatesPerDay,
		keep: time.Duration(mc.KeepIntervals), now: r.clk.Now, decoders: make(chan struct{}, pushDecoders),
	}
	r.storeMetricML(ml)
	r.restoreMetricML(ctx, ml, cfg, now)
	log.Log(ctx, logging.LevelNotice, "learned models set up", "restored", ml.restored, "resumed", ml.resumed, "step", step)
	r.metricml = ml
	if r.api != nil {
		r.api.SetMetricML(ml)
	}
	return nil
}

// storeMetricML gives the models the store to save to and prune.
func (r *Runner) storeMetricML(ml *mlState) {
	ml.prune = func(ctx context.Context, before time.Time) (int64, error) {
		n, err := r.st.DeleteMetricMLIntervals(ctx, before)
		if err != nil {
			r.storeFailed(ctx, store.OpMetricML, err)
		}
		return n, err
	}
	ml.save = func(ctx context.Context, through time.Time, saved []metricml.Saved, ended []metricml.Ended) error {
		ss := make([]store.MetricMLSeries, len(saved))
		for i, s := range saved {
			ss[i] = store.MetricMLSeries{Key: s.Key, Data: s.Data}
		}
		ivs := make([]store.MetricMLInterval, len(ended))
		for i, e := range ended {
			ivs[i] = store.MetricMLInterval{Key: e.Key, From: e.From, To: e.To}
		}
		err := r.st.SaveMetricML(ctx, ss, ivs, r.clk.Now(), through)
		if err != nil {
			r.storeFailed(ctx, store.OpMetricML, err)
		}
		return err
	}
	ml.savePositions = func(ctx context.Context, ps []metricml.Position, at time.Time) error {
		sp := make([]store.MetricMLPosition, len(ps))
		for i, p := range ps {
			sp[i] = store.MetricMLPosition{Key: p.Key, Data: p.Data}
		}
		err := r.st.SaveMetricMLPositions(ctx, sp, at)
		if err != nil {
			r.storeFailed(ctx, store.OpMetricML, err)
		}
		return err
	}
}

// restoreMetricML restores the models an earlier run saved, those of a full ring's span at most, with the intervals
// their training leaves out; and puts them back where they stood at its stop, from the positions it saved, which it
// takes once. Without positions, as after a crash, each series' run starts again at its next sample. A failed read
// starts the models without what it would have restored: the store's problem says so.
func (r *Runner) restoreMetricML(ctx context.Context, ml *mlState, cfg metricml.Config, now time.Time) {
	ring := time.Duration(cfg.Models) * cfg.TrainEvery
	saved, ended, err := r.st.MetricML(ctx, now.Add(-ring), now.Add(-cfg.TrainWindow))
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
		// How far the models had got at the checkpoint that saved them; a store from before the cursor gives the
		// newest save.
		through := newest
		if t, ok, err := r.st.Cursor(ctx, store.CursorMetricML); err != nil {
			r.storeFailed(ctx, store.OpMetricML, err)
		} else if ok {
			through = t
		}
		ml.restored = ml.live.Restore(ss, es, through)
	}
	// Taken whether or not models were restored, so a later start can't put back this stop's.
	ps, _, ok, err := r.st.TakeMetricMLPositions(ctx)
	switch {
	case err != nil:
		r.storeFailed(ctx, store.OpMetricML, err)
	case ok:
		mp := make([]metricml.Position, len(ps))
		for i, p := range ps {
			mp[i] = metricml.Position{Key: p.Key, Data: p.Data}
		}
		ml.resumed = ml.live.Resume(mp)
	}
	ml.m.restored.Set(float64(ml.restored))
	ml.m.resumed.Set(float64(ml.resumed))
	ml.m.ready.Set(1)
}

func rollupOf(c config.MetricMLConditions, closeAfter time.Duration) metricml.RollupConfig {
	return metricml.RollupConfig{
		Share: c.Share, MinAnomalous: c.MinAnomalous, Hold: time.Duration(c.Hold), EscapeAfter: time.Duration(c.SustainedFor),
		EscapeRatio: c.SustainedRatio, Established: time.Duration(c.Established), CloseAfter: closeAfter,
	}
}

// evaluate steps the models' tiers to now, on the samples pushed so far, adding their signals to res; to is the
// evaluation's time, which paces the checkpoints and pruning.
func (ml *mlState) evaluate(ctx context.Context, to time.Time, res *detect.Result) {
	ctx, span := tracing.Start(ctx, "metricml evaluate")
	defer span.End()
	started := time.Now()
	ml.mu.Lock()
	b, pc := ml.live.LetGo(ml.now())
	ml.live.Feed(b)
	mr := ml.live.StepTo(ml.now())
	t, ts := ml.live.Totals(), ml.live.TierStats()
	var saved []metricml.Saved
	var ended []metricml.Ended
	through := ml.live.Through()
	due := to.Sub(ml.savedAt) >= checkpointEvery
	if due {
		saved, ended = ml.live.Checkpoint(ml.saveAll)
	}
	ml.mu.Unlock()
	ml.countPush(pc)
	if due {
		ml.checkpoint(ctx, to, through, saved, ended)
	}
	if ml.keep > 0 && ml.prune != nil && to.Sub(ml.prunedAt) >= pruneEvery {
		// A failure waits for the next day too: it costs only space, and the store's problem says so meanwhile.
		ml.prunedAt = to
		if n, err := ml.prune(ctx, to.Add(-ml.keep)); err == nil {
			ml.log.DebugContext(ctx, "intervals deleted", "intervals", n, "before", to.Add(-ml.keep).UTC())
		}
	}
	res.Opened = append(res.Opened, mr.Opened...)
	res.Closed = append(res.Closed, mr.Closed...)
	took := time.Since(started)
	ml.m.evalSeconds.Set(took.Seconds())
	ml.record(to, t, ts, took)
	ml.m.observe(ml.last, t, ml.lastTiers, ts)
	ml.last, ml.lastTiers = t, ts
	ml.notify()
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

// RemoteWrite takes the body of a remote_write request: decoded with at most pushDecoders others at once, its
// samples go to the models as they come. At a stop it's refused, so Prometheus keeps it for the next run. See
// server.API.
func (ml *mlState) RemoteWrite(ctx context.Context, body []byte) error {
	ctx, span := tracing.Start(ctx, "metricml push", trace.WithSpanKind(trace.SpanKindInternal))
	defer span.End()
	wait := time.NewTimer(pushWait)
	defer wait.Stop()
	select {
	case ml.decoders <- struct{}{}:
		defer func() { <-ml.decoders }()
	case <-wait.C:
		return fmt.Errorf("%w: %d pushes are being decoded; Prometheus sends it again", server.ErrBusy, pushDecoders)
	case <-ctx.Done():
		return ctx.Err()
	}
	started := time.Now()
	ml.m.pushBytes.WithLabelValues("compressed").Add(float64(len(body)))
	req, n, err := remotewrite.Decode(body, maxPushDecoded)
	ml.m.pushBytes.WithLabelValues("decoded").Add(float64(n))
	switch {
	case errors.Is(err, remotewrite.ErrTooLarge):
		return fmt.Errorf("%w: %w; lower max_samples_per_send in Prometheus's queue_config", server.ErrTooLarge, err)
	case err != nil:
		tracing.Fail(span, err)
		return fmt.Errorf("%w: %w", server.ErrInvalid, err)
	}
	now := ml.now()
	ml.mu.Lock()
	if ml.stopping {
		ml.mu.Unlock()
		return fmt.Errorf("%w: Detective is stopping; Prometheus sends it again to the next run", server.ErrBusy)
	}
	batch, c := ml.live.Take(now, req)
	fed := len(batch) > 0
	ml.live.Feed(batch)
	if c.Samples[metricml.PushAccepted] > 0 {
		ml.taken = now
	}
	ml.mu.Unlock()
	if fed {
		ml.notify()
	}
	ml.countPush(c)
	ml.m.pushSeconds.Observe(time.Since(started).Seconds())
	span.SetAttributes(attribute.Int("detective.metricml.series", len(req.Series)), attribute.Int("detective.metricml.accepted", c.Samples[metricml.PushAccepted]))
	if ml.log.Enabled(ctx, slog.LevelDebug) {
		ml.log.DebugContext(ctx, "push", "series", len(req.Series), "bytes", len(body), "decoded", n, "samples", c.Samples,
			"failovers", c.Failovers, "duration", time.Since(started))
	}
	if c.Failovers > 0 {
		ml.log.InfoContext(ctx, "push replica elected", "failovers", c.Failovers)
	}
	return nil
}

// countPush adds a push's counts to the metrics.
func (ml *mlState) countPush(c metricml.PushCounts) {
	for result, n := range c.Samples {
		ml.m.pushSamples.WithLabelValues(result).Add(float64(n))
	}
	ml.m.pushFailovers.Add(float64(c.Failovers))
	ml.mu.RLock()
	ml.m.pushSeries.Set(float64(ml.live.PushSeries()))
	ml.mu.RUnlock()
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

// checkpoint writes what changed by through, how far the models have read, outside the lock. After a failure the
// next checkpoint saves every series, and the intervals this one didn't write go with it.
func (ml *mlState) checkpoint(ctx context.Context, at, through time.Time, saved []metricml.Saved, ended []metricml.Ended) {
	if ml.save == nil {
		return // nowhere to save to
	}
	ended = append(ml.unsaved, ended...)
	if err := ml.save(ctx, through, saved, ended); err != nil {
		ml.saveAll, ml.unsaved = true, ended
		return
	}
	ml.savedAt, ml.saveAll, ml.unsaved, ml.lastSave = at, false, nil, at
	ml.savedSeries += len(saved)
	ml.m.saved.Add(float64(len(saved)))
	ml.log.DebugContext(ctx, "checkpoint", "series", len(saved), "intervals", len(ended))
}

// closed counts a closed candidate by the part the models' signals played in it, if any.
func (ml *mlState) closed(c correlate.Candidate) {
	if ml == nil {
		return
	}
	if role := c.Role(metricml.DetectorName); role != "" {
		if ml.candidates == nil {
			ml.candidates = map[string]int{}
		}
		ml.candidates[role]++
		ml.m.candidates.WithLabelValues(role).Inc()
	}
}

// stop refuses pushes from now on, so Prometheus keeps them for the next run, then saves what changed since the last
// checkpoint and where every series stands, for the next start to go on from without a gap.
func (ml *mlState) stop(ctx context.Context, at time.Time) {
	if ml == nil {
		return
	}
	ml.mu.Lock()
	ml.stopping = true
	saved, ended := ml.live.Checkpoint(ml.saveAll)
	through := ml.live.Through()
	ps := ml.live.Positions()
	ml.mu.Unlock()
	ml.checkpoint(ctx, at, through, saved, ended)
	if ml.savePositions == nil {
		return
	}
	started := time.Now()
	if ml.savePositions(ctx, ps, at) != nil {
		return // the store's problem logged it; the next start's runs start again
	}
	size := 0
	for _, p := range ps {
		size += len(p.Data)
	}
	ml.log.Log(ctx, logging.LevelNotice, "positions saved", "series", len(ps), "bytes", size, "duration", time.Since(started).Round(time.Millisecond))
}

// active returns the models' open signals.
func (ml *mlState) active() []detect.Signal {
	if ml == nil {
		return nil
	}
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	return ml.live.Active()
}

// MetricMLStats is the learned models now, for the Status page's card.
type MetricMLStats struct {
	// Started is when the models were set up; Restored, the series whose models the start restored from the store,
	// and Resumed, those it put back where they stood at the last stop.
	Started   time.Time `json:"started"`
	Restored  int       `json:"restored"`
	Resumed   int       `json:"resumed"`
	Series    int       `json:"series"`
	Models    int       `json:"models"`
	Anomalous int       `json:"anomalous"`
	// Open is the signals open now, by tier: join and open. Raised counts them since the start: join, open (those
	// promoted) and capped (held back by CapPerDay; 0 is no cap).
	Open      map[string]int `json:"open"`
	Raised    map[string]int `json:"raised"`
	CapPerDay int            `json:"cap_per_day"`
	// Candidates counts the closed candidates their signals took part in since the start, by role: alone (only
	// theirs), led (one of theirs opened it) and joined (they joined another detector's).
	Candidates map[string]int `json:"candidates"`
	// Seconds is how long the models took at the last evaluation, reads included.
	Seconds float64 `json:"seconds"`
	// SavedAt is when a checkpoint last went through, and Saved the series' states saved since the start.
	SavedAt time.Time `json:"saved_at,omitzero"`
	Saved   int       `json:"saved"`
}

// stats returns the models now, for the Status page; nil without them. Only the loop calls it.
func (ml *mlState) stats() *MetricMLStats {
	if ml == nil {
		return nil
	}
	t, ts := ml.last, ml.lastTiers
	st := &MetricMLStats{
		Started: ml.started, Restored: ml.restored, Resumed: ml.resumed,
		Series: t.Series, Models: t.Models, Anomalous: t.Anomalous,
		Open:      map[string]int{"join": ts.Open - ts.OpenPromoted, "open": ts.OpenPromoted},
		Raised:    map[string]int{"join": ts.Opened, "open": ts.Promoted, "capped": ts.Capped},
		CapPerDay: ml.capPerDay, SavedAt: ml.lastSave, Saved: ml.savedSeries,
		Candidates: map[string]int{correlate.RoleAlone: 0, correlate.RoleLed: 0, correlate.RoleJoined: 0},
	}
	maps.Copy(st.Candidates, ml.candidates)
	if n := len(ml.history); n > 0 {
		st.Seconds = ml.history[n-1].Seconds
	}
	return st
}

// slowOver is how many of the last evaluations' times the slow problem takes the median of.
const slowOver = 10

// problems lists what's wrong with the models at now, for the Status page: evaluations taking more than half the
// interval, or push taking nothing.
func (ml *mlState) problems(now time.Time, interval time.Duration) []Problem {
	if ml == nil {
		return nil
	}
	var ps []Problem
	if n := len(ml.history); n >= slowOver {
		took := make([]float64, slowOver)
		for i, p := range ml.history[n-slowOver:] {
			took[i] = p.Seconds
		}
		slices.Sort(took)
		if median := (took[slowOver/2-1] + took[slowOver/2]) / 2; median > interval.Seconds()/2 {
			ps = append(ps, Problem{
				Kind: ProblemMetricMLSlow, Metric: "detective_metricml_evaluation_seconds",
				Text: fmt.Sprintf("The learned models take %.1f seconds an evaluation, more than half the %s between "+
					"evaluations, so evaluations may fall behind. Send them fewer series (Prometheus's write_relabel_configs, "+
					"or metricml.push.max_series), or give Detective more CPUs.",
					median, every(interval)),
			})
		}
	}
	if since := later(ml.taken, ml.started); now.Sub(since) > pushSilent {
		from := "the start"
		if !ml.taken.IsZero() {
			from = ml.taken.UTC().Format("2 Jan 15:04") + " UTC"
		}
		ps = append(ps, Problem{
			Kind: ProblemMetricMLPushSilent, Since: since, Metric: "detective_metricml_push_samples_total",
			Text: fmt.Sprintf("Push has taken no samples since %s, so the learned models learn nothing new and raise no "+
				"signals. Prometheus's remote_write to /api/v1/write may be failing (its prometheus_remote_storage_* metrics "+
				"say why), or its write_relabel_configs send no series.", from),
		})
	}
	return ps
}

// every writes an interval in words, such as 1 minute or 30 seconds.
func every(d time.Duration) string {
	if d%time.Minute != 0 {
		s := int(d.Round(time.Second).Seconds())
		return fmt.Sprintf("%d %s", s, plural(s, "second", "seconds"))
	}
	return minutes(d)
}

// Changes returns a channel closed at the models' next change: a push fed, or an evaluation.
func (ml *mlState) Changes() <-chan struct{} {
	ml.changesMu.Lock()
	defer ml.changesMu.Unlock()
	if ml.changed == nil {
		ml.changed = make(chan struct{})
	}
	return ml.changed
}

// notify tells whoever waits on Changes that the models changed.
func (ml *mlState) notify() {
	ml.changesMu.Lock()
	defer ml.changesMu.Unlock()
	if ml.changed != nil {
		close(ml.changed)
	}
	ml.changed = make(chan struct{})
}

// Wall returns the LED wall: its frame, and its layout when version isn't the current one.
func (ml *mlState) Wall(version int) (metricml.WallView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	return ml.live.Wall(version), nil
}

// Overview returns the models at a glance, with their own numbers over the last day.
func (ml *mlState) Overview() (metricml.OverviewView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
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
	v, ok := ml.live.SeriesDetail(key)
	if !ok {
		return v, fmt.Errorf("%w: no series %s is modelled", server.ErrNotFound, key)
	}
	return v, nil
}

// Jury returns the jury on the series at pixel in the layout version, or one autopilot picks.
func (ml *mlState) Jury(pin metricml.Pin) (metricml.JuryView, error) {
	ml.mu.RLock()
	defer ml.mu.RUnlock()
	j, ok := ml.live.Jury(pin)
	if !ok {
		return j, fmt.Errorf("%w: no series has been scored yet", server.ErrUnavailable)
	}
	return j, nil
}

type mlMetrics struct {
	ready, evalSeconds, series, models, anomalous, restored, resumed prometheus.Gauge
	samples, saved                                                   prometheus.Counter
	bits, trainings, retyped, signals, candidates                    *prometheus.CounterVec
	open                                                             *prometheus.GaugeVec
	pushSamples, pushBytes                                           *prometheus.CounterVec
	pushSeconds                                                      prometheus.Histogram
	pushSeries                                                       prometheus.Gauge
	pushFailovers                                                    prometheus.Counter
}

func newMLMetrics(reg *prometheus.Registry) *mlMetrics {
	g := func(name, help string) prometheus.Gauge {
		return prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
	}
	m := &mlMetrics{
		ready:       g("detective_metricml_ready", "1 once the start has restored the models and they take pushes."),
		evalSeconds: g("detective_metricml_evaluation_seconds", "How long the models took at the last evaluation."),
		series:      g("detective_metricml_series", "Series modelled."),
		models:      g("detective_metricml_models", "Models in all the series' rings."),
		anomalous:   g("detective_metricml_anomalous_series", "Series anomalous now."),
		restored:    g("detective_metricml_restored_series", "Series the start restored from the store, their models saved by an earlier run."),
		resumed:     g("detective_metricml_resumed_series", "Series the start put back where they stood at the last stop, their runs going on."),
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
		candidates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_candidates_total",
			Help: "Closed candidates the models' signals took part in, by role: alone (only theirs), led (one of theirs opened it) or joined (they joined another detector's).",
		}, []string{"role"}),
		open: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_metricml_open_signals", Help: "Signals open now, by tier: join or open.",
		}, []string{"tier"}),
		pushSamples: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_push_samples_total",
			Help: "Pushed samples by result: accepted, duplicate, out_of_order, stale_marker, other_replica, over_cap, unsupported or unpaired.",
		}, []string{"result"}),
		pushSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "detective_metricml_remote_write_seconds", Help: "How long a remote_write request took to decode and give to the models.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5},
		}),
		pushSeries: g("detective_metricml_push_series", "Pushed series taken now: those that sent a sample in the last 15 minutes."),
		pushFailovers: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "detective_metricml_push_failovers_total", Help: "Times another HA replica was taken, the elected one having gone silent.",
		}),
		pushBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_metricml_remote_write_bytes_total", Help: "Bytes of remote_write requests, by stage: compressed (as sent) or decoded.",
		}, []string{"stage"}),
	}
	reg.MustRegister(m.ready, m.evalSeconds, m.series, m.models, m.anomalous, m.restored, m.resumed, m.samples, m.saved, m.bits,
		m.trainings, m.retyped, m.signals, m.candidates, m.open, m.pushSamples, m.pushBytes, m.pushSeconds, m.pushSeries, m.pushFailovers)
	for _, r := range metricml.PushResults {
		m.pushSamples.WithLabelValues(r)
	}
	for _, s := range []string{"compressed", "decoded"} {
		m.pushBytes.WithLabelValues(s)
	}
	for _, role := range []string{correlate.RoleAlone, correlate.RoleLed, correlate.RoleJoined} {
		m.candidates.WithLabelValues(role)
	}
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
