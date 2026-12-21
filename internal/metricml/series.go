package metricml

import (
	"iter"
	"math"
	"math/bits"
	"slices"
	"time"
	"unique"

	"github.com/Scrin/detective/internal/inventory"
)

// window holds a series' modelled values of the last training window, oldest first, in a ring of slots a step
// apart: a slot's time is implied by its place, and a step without a value holds NaN, which a modelled value never is.
// The step is the greatest common divisor of the gaps between the values, in whole seconds, so a series scraped every
// 5 minutes takes a fifth of the slots of one scraped every minute; a value off that grid lays the ring out again at
// the smaller step. The ring holds a training window and one slot more, 8 bytes each: 361 at a minute's step.
type window struct {
	step time.Duration
	// xs is the ring: xs[head] is the oldest slot in use, at first, and used slots follow it, the newest last, which
	// holds a value, as the oldest does.
	xs    []float64
	head  int
	used  int
	first time.Time
	// count is how many slots hold a value.
	count int
}

// push adds the value x at t and drops the values before from. It reports whether it took x: a value at or before the
// newest is left out, as its slot is taken or behind, such as a sample the backfill already put in from history.
func (w *window) push(t time.Time, x float64, from time.Time) bool {
	t = t.Truncate(time.Second)
	span := t.Sub(from)
	if w.used > 0 {
		if !t.After(w.first.Add(time.Duration(w.used-1) * w.step)) {
			return false
		}
		if gap := t.Sub(w.first); w.step == 0 || gap%w.step != 0 {
			// Times are whole seconds, so a step under one means a gap that isn't, as only a time past what a
			// Duration holds gives: start the ring again at t rather than lay it out at a step no window could hold.
			if step := gcd(w.step, gap); step >= time.Second {
				w.layout(step, span)
			} else {
				w.reset()
			}
		}
	}
	w.add(t, x)
	return true
}

// gcd is the greatest common divisor of a and b, 0 counting as none.
func gcd(a, b time.Duration) time.Duration {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// add puts x at t, on the ring's grid, after the newest value.
func (w *window) add(t time.Time, x float64) {
	if w.used > 0 {
		ahead := int(t.Sub(w.first)/w.step) - (w.used - 1)
		if ahead < len(w.xs) {
			for range ahead - 1 {
				w.append(math.NaN())
			}
			w.append(x)
			for math.IsNaN(w.xs[w.head]) {
				w.drop()
			}
			return
		}
		// Past all it holds: the ring starts again at t.
		w.reset()
	}
	if len(w.xs) == 0 {
		w.xs = make([]float64, 1)
	}
	w.xs[0], w.head, w.used, w.first, w.count = x, 0, 1, t, 1
}

// append fills the slot after the newest, dropping the oldest when the ring is full.
func (w *window) append(x float64) {
	if w.used == len(w.xs) {
		w.drop()
	}
	w.xs[(w.head+w.used)%len(w.xs)] = x
	w.used++
	if !math.IsNaN(x) {
		w.count++
	}
}

// drop frees the oldest slot.
func (w *window) drop() {
	if !math.IsNaN(w.xs[w.head]) {
		w.count--
	}
	w.head = (w.head + 1) % len(w.xs)
	w.first = w.first.Add(w.step)
	w.used--
}

// layout lays the ring out again at step, keeping its values: a training window of span, and a slot more.
func (w *window) layout(step, span time.Duration) {
	type value struct {
		t time.Time
		x float64
	}
	kept := make([]value, 0, w.count)
	for t, x := range w.all() {
		kept = append(kept, value{t, x})
	}
	n := max(int(span/step)+1, 1)
	if cap(w.xs) >= n {
		w.xs = w.xs[:n]
	} else {
		w.xs = make([]float64, n)
	}
	w.step = step
	w.reset()
	for _, v := range kept {
		w.add(v.t, v.x)
	}
}

// all yields the values and their times, oldest first.
func (w *window) all() iter.Seq2[time.Time, float64] {
	return func(yield func(time.Time, float64) bool) {
		for i := range w.used {
			if x := w.xs[(w.head+i)%len(w.xs)]; !math.IsNaN(x) && !yield(w.first.Add(time.Duration(i)*w.step), x) {
				return
			}
		}
	}
}

// tail returns the newest n values, or as many as there are, oldest first.
func (w *window) tail(n int) []float64 {
	out := make([]float64, 0, min(n, w.count))
	skip := w.count - n
	for _, x := range w.all() {
		if skip > 0 {
			skip--
			continue
		}
		out = append(out, x)
	}
	return out
}

// len is how many values the window holds.
func (w *window) len() int { return w.count }

// oldest is the time of the oldest value; zero when there's none.
func (w *window) oldest() time.Time {
	if w.used == 0 {
		return time.Time{}
	}
	return w.first
}

// reset empties the window, keeping its layout.
func (w *window) reset() { w.head, w.used, w.count = 0, 0, 0 }

// interval is a span a series was anomalous in, which its training leaves out.
type interval struct{ from, to instant }

// series is one modelled series: how its raw values become modelled ones, its recent values, its ring of models
// and its recent verdicts.
type series struct {
	key string
	// family is the metric's name in its labels: one string, shared.
	family string
	labels labels
	kind   Kind
	// fed is the detector's feed that last gave it a sample, for the jury's autopilot to find the newest.
	fed    uint32
	entity unique.Handle[inventory.Entity]
	// group is its entity and family, the key Groups gathers series by; shard, the detector's shard it's in.
	group unique.Handle[string]
	shard int
	seed  uint64
	first instant

	// The transform's previous raw sample, and the scrape step as the smallest gap seen.
	prevT    instant
	prevV    float64
	prevC    float64
	havePrev bool
	// activeAt is where its source's data clock stood at its newest sample, in seconds, in the padding after
	// havePrev: how long it has been silent while the source sent (forget.go).
	activeAt uint32
	step     time.Duration

	// recent are the newest values of the current unbroken run, at most history of them; win, the values of the last
	// training window.
	recent []float64
	win    window

	models    []Model
	lastTrain instant
	// recorded is how far the checkpoint a restart restored this series from had read: the intervals that ended by
	// then are saved and restored, so the samples it reads again don't record them twice. Zero for a series that
	// wasn't restored, which records all of its own.
	recorded instant
	nextTry  instant
	// keptOld counts the trainings in a row that kept the old models because most of the window was anomalous;
	// trainings, every training's outcome, for the detector's totals.
	keptOld   int
	absorbed  int
	trainings struct{ trained, keptOld, tooFew int }
	// rises and falls count a gauge's or retyped series' changes since the last training, which retypes a gauge that
	// rose and hardly fell as a counter, and reverts one that falls often (retypeCheck); negative rules a series out
	// as a counter for good.
	rises, falls      int
	negative          bool
	retyped, reverted bool

	// state is the series' state under Netdata's rule, which training follows; tr, its newest ruling and state under
	// the trimmed rule, counted beside it where that rule is scored (replays).
	state     hysteresis
	tr        *trimState
	intervals []interval
	constant  bool

	last  verdict
	stats SeriesStats
	// tapeKM and tapeLV are the newest scored samples' k-means and level bits, newest lowest, for the jury's tape;
	// taped, how many of them there are, up to 64.
	tapeKM, tapeLV uint64
	taped          int
	// dirty is set when what's saved of the series changed since the last checkpoint; saved is when its state was last
	// saved, by the store's clock, in seconds since the epoch, in the padding after dirty, 0 for never; ended holds the
	// anomaly intervals that ended since the last checkpoint.
	dirty bool
	saved uint32
	ended []interval
}

// verdict is what the newest sample scored, under Netdata's rule.
type verdict struct {
	t      instant
	x      float64
	scored bool
	ruling
}

// trimState is a series' newest ruling and its state under the trimmed rule.
type trimState struct {
	last  ruling
	state hysteresis
}

// ruling is a sample's bits and ratios under one rule.
type ruling struct {
	kmeans  bool
	level   bool
	kmRatio float64
	lvRatio float64
}

// hysteresis turns one rule's bits into a state: Hits of the newest Of bits, the newest among them, make a series
// anomalous, from the oldest of those bits on.
type hysteresis struct {
	// times are the newest bits' samples' times, newest first, and bits the bits, newest lowest.
	times     [8]instant
	since     instant
	bits      uint8
	anomalous bool
}

// push adds the bit of the sample at t and reports whether that ended an anomalous run, which lasted from since.
func (h *hysteresis) push(t instant, bit bool, hits, of int) (ended bool) {
	h.bits <<= 1
	if bit {
		h.bits |= 1
	}
	h.bits &= uint8(1<<of - 1)
	copy(h.times[1:], h.times[:len(h.times)-1])
	h.times[0] = t
	anomalous := h.bits&1 == 1 && bits.OnesCount8(h.bits) >= hits
	switch {
	case anomalous && !h.anomalous:
		// The run started at its oldest set bit, a few samples before the hysteresis let it count: under Netdata's
		// rule, training leaves out the values from there on.
		h.anomalous, h.since = true, t
		for i := of - 1; i >= 0; i-- {
			if h.bits&(1<<i) != 0 && h.times[i] != 0 {
				h.since = h.times[i]
				break
			}
		}
	case !anomalous && h.anomalous:
		h.anomalous = false
		return true
	}
	return false
}

// SeriesStats counts a series' samples from the detector's CountFrom on: bits and anomalous samples under
// Netdata's rule, and the same under the trimmed rule.
type SeriesStats struct {
	Scored           int `json:"scored"`
	KMeans           int `json:"kmeans"`
	Level            int `json:"level"`
	Anomalous        int `json:"anomalous"`
	TrimmedKMeans    int `json:"trimmed_kmeans"`
	TrimmedLevel     int `json:"trimmed_level"`
	TrimmedAnomalous int `json:"trimmed_anomalous"`
}

// calm is the state of a series not scored under a rule: never anomalous. Only read.
var calm hysteresis

// under returns the newest sample's ruling and the state under rule.
func (s *series) under(rule Rule) (ruling, *hysteresis) {
	if rule == RuleTrimmed {
		if s.tr == nil {
			return ruling{}, &calm
		}
		return s.tr.last, &s.tr.state
	}
	return s.last.ruling, &s.state
}

// unscored records the newest value, at t, as not scored, under either rule.
func (s *series) unscored(t instant, x float64) {
	s.last = verdict{t: t, x: x}
	if s.tr != nil {
		s.tr.last = ruling{}
	}
}

// observe takes one raw sample: a value, and for a mean the count beside the sum.
func (s *series) observe(d *Detector, t time.Time, v, c float64) {
	if s.havePrev {
		gap := time.Duration(instantOf(t) - s.prevT)
		if gap <= 0 {
			return // a duplicate, or out of order
		}
		if s.step == 0 || gap < s.step {
			s.step = gap
		}
		if gap > 3*s.step {
			// A gap: the run of values starts again, and a rate or mean isn't taken across it.
			s.recent = s.recent[:0]
			s.havePrev = false
		}
	}
	x, ok := s.transform(t, v, c, d.cfg.FreshAge.Seconds())
	if !ok || math.IsNaN(x) || math.IsInf(x, 0) {
		return
	}
	if !s.win.push(t, x, t.Add(-d.cfg.TrainWindow)) {
		return // the window has a value this late already, from the series' history
	}
	if len(s.recent) == history {
		copy(s.recent, s.recent[1:])
		s.recent = s.recent[:history-1]
	}
	s.recent = append(s.recent, x)
	if len(s.recent) == history {
		s.score(d, t, x, newest(s.recent))
	} else {
		s.unscored(instantOf(t), x)
	}
	if s.due(d, t) {
		s.train(d, t)
	}
}

// transform turns a raw sample into the modelled value: the value, a rate, a mean or an age. An age under fresh
// seconds reads as 0 (Config.FreshAge).
func (s *series) transform(t time.Time, v, c, fresh float64) (float64, bool) {
	prevT, prevV, prevC, had := s.prevT, s.prevV, s.prevC, s.havePrev
	s.prevT, s.prevV, s.prevC, s.havePrev = instantOf(t), v, c, true
	switch s.kind {
	case KindGauge:
		switch {
		case v < 0:
			s.negative = true // counters never are
		case !had:
		case v > prevV:
			s.rises++
		case v < prevV:
			s.falls++
		}
		return v, true
	case KindAge:
		switch {
		case v > 1e11: // epoch milliseconds
			v /= 1000
		case v < 1e9: // not an epoch time, such as 0 for never
			return v, true
		}
		if age := float64(t.UnixMilli())/1000 - v; age >= fresh {
			return age, true
		}
		return 0, true
	case KindRate:
		if !had {
			return 0, false
		}
		dt := time.Duration(s.prevT - prevT).Seconds()
		if v < prevV {
			s.falls++
			return v / dt, true // a reset: counting started again from 0
		}
		return (v - prevV) / dt, true
	case KindMean:
		if !had || c < prevC {
			return 0, false
		}
		dc := c - prevC
		if dc == 0 {
			return 0, false // nothing observed this interval: no mean
		}
		return (v - prevV) / dc, true
	}
	return 0, false
}

// score scores feature vector v of value x against the models, under both rules.
func (s *series) score(d *Detector, t time.Time, x float64, v vec) {
	cfg := &d.cfg
	ti := instantOf(t)
	if len(s.models) < cfg.MinModels {
		s.unscored(ti, x)
		return
	}
	nd, trim := s.judge(cfg, x, v, s.levelMode(t, x))
	s.last = verdict{t: ti, x: x, scored: true, ruling: nd}
	s.tapeKM, s.tapeLV = s.tapeKM<<1, s.tapeLV<<1
	if nd.kmeans {
		s.tapeKM |= 1
	}
	if nd.level {
		s.tapeLV |= 1
	}
	s.taped = min(s.taped+1, 64)
	if s.state.push(ti, nd.kmeans || nd.level, cfg.Hits, cfg.Of) && ti > s.recorded {
		s.intervals = append(s.intervals, interval{from: s.state.since, to: ti})
		s.ended = append(s.ended, interval{from: s.state.since, to: ti})
	}
	if cfg.Trimmed {
		if s.tr == nil {
			s.tr = &trimState{}
		}
		s.tr.last = trim
		s.tr.state.push(ti, trim.kmeans || trim.level, cfg.Hits, cfg.Of)
	}
	// Only intervals that can still overlap a training window are kept in memory.
	keep := 0
	for keep < len(s.intervals) && s.intervals[keep].to < ti-instant(cfg.TrainWindow) {
		keep++
	}
	s.intervals = s.intervals[keep:]

	if !t.Before(d.countFrom) {
		s.stats.Scored++
		if nd.kmeans {
			s.stats.KMeans++
		}
		if nd.level {
			s.stats.Level++
		}
		if s.state.anomalous {
			s.stats.Anomalous++
		}
		if s.tr != nil {
			if trim.kmeans {
				s.stats.TrimmedKMeans++
			}
			if trim.level {
				s.stats.TrimmedLevel++
			}
			if s.tr.state.anomalous {
				s.stats.TrimmedAnomalous++
			}
		}
	}
}

// levelMode is how a value is checked against its models' ranges.
type levelMode uint8

const (
	levelBoth  levelMode = iota // below or above the range is unusual
	levelAbove                  // only above it: an age, where younger means a more recent refresh
	levelNone                   // not at all: a timestamp that hasn't been refreshed in the models' span
)

// levelMode is how x, the value at t, is checked against the models' ranges. An age is unusual only for being older
// than its models saw: a younger one means the timestamp was refreshed more recently, as when a restart refreshes
// them all at once. And a timestamp last refreshed before the oldest model's window has no usual age to compare
// with: it grows past every range, so it isn't judged by its level.
func (s *series) levelMode(t time.Time, x float64) levelMode {
	if s.kind != KindAge {
		return levelBoth
	}
	if refreshed := float64(t.UnixMilli())/1000 - x; len(s.models) > 0 && refreshed < float64(s.models[0].from) {
		return levelNone
	}
	return levelAbove
}

// judge rules on x and its vector v under Netdata's rule and the trimmed rule: the k-means bit when every model
// that doesn't abstain finds v unusual, and the level bit, as lv says, when x is outside every model's range, once
// the ring covers LevelMinSpan. Each model's distance to v is measured once, for both.
func (s *series) judge(cfg *Config, x float64, v vec, lv levelMode) (nd, trim ruling) {
	levels := lv != levelNone && time.Duration(s.models[len(s.models)-1].to-s.models[0].from)*time.Second >= cfg.LevelMinSpan
	var out [2]ruling
	voters := 0
	for i := range out {
		out[i].kmRatio = math.Inf(1)
		if levels {
			out[i].lvRatio = math.Inf(1)
		}
	}
	rules := Rules
	if !cfg.Trimmed {
		rules = Rules[:1]
	}
	for i := range s.models {
		m := &s.models[i]
		d := m.nearest(v)
		for i, rule := range rules {
			if r, ok := m.shapeRatio(d, cfg.BitThreshold, rule); ok {
				out[i].kmRatio = min(out[i].kmRatio, r)
				if i == 0 {
					voters++ // a model abstains under both rules or neither
				}
			}
			if levels {
				out[i].lvRatio = min(out[i].lvRatio, m.levelRatio(x, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK, rule, lv == levelAbove))
			}
		}
	}
	for i := range out {
		if voters == 0 {
			out[i].kmRatio = 0
		}
		out[i].kmeans = voters >= cfg.MinModels && out[i].kmRatio >= 1
		out[i].level = out[i].lvRatio >= 1
		out[i].kmRatio = min(out[i].kmRatio, ratioCap)
	}
	return out[0], out[1]
}

// due reports whether the series should get a new model: its first as soon as it has the values for one, then one
// at each of its slots (nextSlot), every TrainEvery.
func (s *series) due(d *Detector, t time.Time) bool {
	ti := instantOf(t)
	if ti < s.nextTry {
		return false
	}
	if len(s.models) == 0 {
		return s.win.len() >= d.cfg.MinTrainVectors+history
	}
	return ti >= s.nextSlot(s.lastTrain, d.cfg.TrainEvery)
}

// nextSlot is the first of the series' slots at least half of every after after: when a series with models trains
// next. The slots are every apart, at a phase of the series' own from its key's hash, so the series train spread over
// the cycle, and a checkpoint saves a share of them, rather than all at once. Without the slots, a restart lines them
// up: every window refills, and each series due meanwhile retries on the same grid and trains with the others,
// keeping that phase for good. In step, a series trains every every; one out of step moves to its slot once.
func (s *series) nextSlot(after instant, every time.Duration) instant {
	if every <= 0 {
		return after
	}
	e := instant(every)
	off := instant(s.seed%uint64(every/time.Second)) * instant(time.Second) //nolint:gosec // less than every, an int64
	t := after + e/2 - off
	return (t+e-1)/e*e + off
}

// train fits a new model on the training window, leaving out the spans the series was anomalous in once it has
// MaskFrom models. When most of the window was anomalous it keeps the old models, unless that has gone on for
// RebaselineAfter: then the new normal is learned (absorbed), and the series stops being anomalous for it.
func (s *series) train(d *Detector, t time.Time) {
	cfg := &d.cfg
	s.dirty = true
	if s.retypeCheck() {
		return
	}
	rebaseline := s.keptOld > 0 && time.Duration(s.keptOld)*cfg.TrainEvery >= cfg.RebaselineAfter
	young := len(s.models) < cfg.MaskFrom
	masked := func(t time.Time) bool {
		if rebaseline || young {
			return false
		}
		at := instantOf(t)
		if s.state.anomalous && at >= s.state.since {
			return true
		}
		for _, iv := range s.intervals {
			if at >= iv.from && at < iv.to {
				return true
			}
		}
		return false
	}
	var vs []vec
	var run, values []float64
	lo, hi, integer, nMasked := math.Inf(1), math.Inf(-1), true, 0
	var prev time.Time
	flush := func() {
		vs = append(vs, features(run)...)
		run = run[:0]
	}
	for at, x := range s.win.all() {
		if masked(at) {
			nMasked++
			flush()
			prev = time.Time{}
			continue
		}
		if !prev.IsZero() && at.Sub(prev) > 3*s.step {
			flush()
		}
		run = append(run, x)
		if cfg.Trimmed {
			values = append(values, x)
		}
		lo, hi = math.Min(lo, x), math.Max(hi, x)
		integer = integer && x == math.Trunc(x)
		prev = at
	}
	flush()
	if 2*nMasked > s.win.len() {
		s.keptOld++
		s.lastTrain = instantOf(t)
		s.trainings.keptOld++
		return
	}
	if len(vs) < cfg.MinTrainVectors {
		// Too few values in unbroken runs, after gaps or masking: try again a while later; a series with models at its
		// next slot, so that a restart, which leaves every window to fill again, doesn't line the series up.
		s.nextTry = instantOf(t.Add(cfg.TrainEvery / 6))
		if len(s.models) > 0 {
			s.nextTry = s.nextSlot(instantOf(t), cfg.TrainEvery)
		}
		s.trainings.tooFew++
		return
	}
	if len(vs) > cfg.MaxTrainVectors {
		picked := make([]vec, cfg.MaxTrainVectors)
		for i := range picked {
			picked[i] = vs[i*len(vs)/cfg.MaxTrainVectors]
		}
		vs = picked
	}
	first := s.win.oldest()
	centres, minDist, maxDist, trimDist := train(vs, cfg.MaxIterations, s.seed^uint64(t.Unix())) //nolint:gosec // a seed: wrapping doesn't matter
	m := Model{from: first.Unix(), to: t.Unix(), MinDist: float32(minDist), MaxDist: float32(maxDist), Lo: lo, Hi: hi, Integer: integer}
	for c := range centres {
		for j := range dims {
			m.Centres[c][j] = float32(centres[c][j])
		}
	}
	if cfg.Trimmed {
		slices.Sort(values)
		trimLo, trimHi := trimRange(values)
		m.trim = &trimmed{dist: float32(trimDist), lo: trimLo, hi: trimHi}
	}
	s.keep(m, cfg.Models)
	s.lastTrain, s.keptOld, s.constant = instantOf(t), 0, lo == hi
	s.trainings.trained++
	if rebaseline {
		s.absorbed++
	}
}

// keep adds m to the ring of models, the oldest first, dropping the oldest past n. The ring's slice is allocated once,
// at n, and the models shift down in it, so it doesn't grow past n as a slice cut from the front would.
func (s *series) keep(m Model, n int) {
	if len(s.models) >= n {
		k := len(s.models) - n + 1
		copy(s.models, s.models[k:])
		s.models = s.models[:n-1]
	}
	if cap(s.models) < n {
		ring := make([]Model, len(s.models), n)
		copy(ring, s.models)
		s.models = ring
	}
	s.models = append(s.models, m)
}

// retypeCheck retypes a gauge that rose at least 3 times and fell at most once since the last training as a
// counter its exporter typed as a gauge: its value would leave every range it was trained on, so its rate is
// modelled instead, from the next sample on; a counter idle when first watched is caught at a later training. A
// retyped series that fell 3 times or more is a gauge after all, such as a cache that only filled while it was first
// watched: it's reverted, for good. How often a series falls tells them apart, not how far: a counter falls only
// when its process restarts, and not always to near 0, since its first value after the restart counts from then.
// It reports whether it retyped the series, which then starts learning again.
func (s *series) retypeCheck() bool {
	rises, falls := s.rises, s.falls
	s.rises, s.falls = 0, 0
	switch {
	case s.kind == KindGauge && !s.negative && !s.reverted && rises >= 3 && falls <= 1:
		s.retype(KindRate)
		s.retyped = true
		return true
	case s.kind == KindRate && s.retyped && falls >= 3:
		s.retype(KindGauge)
		s.reverted = true
		return true
	}
	return false
}

// retype models the series as kind from now on: what it learned as the other kind is dropped, and it starts again.
func (s *series) retype(kind Kind) {
	s.kind = kind
	s.win.reset()
	s.recent, s.models, s.intervals = s.recent[:0], s.models[:0], nil
	s.state = hysteresis{}
	if s.tr != nil {
		s.tr.state = hysteresis{}
	}
	s.keptOld, s.nextTry = 0, 0
	s.unscored(s.last.t, s.last.x)
}

// fresh reports whether the series had a sample recently enough at t to count.
func (s *series) fresh(t time.Time) bool {
	return s.last.t != 0 && time.Duration(instantOf(t)-s.last.t) <= max(3*s.step, 5*time.Minute)
}
