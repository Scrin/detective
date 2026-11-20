package metricml

import (
	"math"
	"math/bits"
	"slices"
	"time"

	"github.com/Scrin/detective/internal/inventory"
)

// sample is one modelled value.
type sample struct {
	t time.Time
	x float64
}

// interval is a span a series was anomalous in, which its training leaves out.
type interval struct{ from, to time.Time }

// series is one modelled series: how its raw values become modelled ones, its recent values, its ring of models
// and its recent verdicts.
type series struct {
	key    string
	family string
	labels map[string]string
	kind   Kind
	entity inventory.Entity
	// group is its entity and family, the key Groups gathers series by.
	group string
	seed  uint64
	first time.Time

	// The transform's previous raw sample, and the scrape step as the smallest gap seen.
	prevT    time.Time
	prevV    float64
	prevC    float64
	havePrev bool
	step     time.Duration

	// recent are the newest values of the current unbroken run, at most history of them; buf, the values of the last
	// training window.
	recent []float64
	buf    []sample

	models    []*Model
	lastTrain time.Time
	nextTry   time.Time
	// keptOld counts the trainings in a row that kept the old models because most of the window was anomalous.
	keptOld  int
	absorbed int

	// state is the series' state under Netdata's rule, which training follows; p99, under the percentile rule,
	// counted beside it.
	state     hysteresis
	p99       hysteresis
	intervals []interval
	constant  bool

	last  verdict
	stats SeriesStats
}

// verdict is what the newest sample scored, under Netdata's rule (embedded) and the percentile rule.
type verdict struct {
	t      time.Time
	x      float64
	scored bool
	ruling
	p99 ruling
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
	// bits are the newest bits, newest lowest, and times their samples' times, newest first.
	bits      uint8
	times     [8]time.Time
	anomalous bool
	since     time.Time
}

// push adds the bit of the sample at t and reports whether that ended an anomalous run, which lasted from since.
func (h *hysteresis) push(t time.Time, bit bool, hits, of int) (ended bool) {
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
			if h.bits&(1<<i) != 0 && !h.times[i].IsZero() {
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
// Netdata's rule, and the same under the percentile rule (P99).
type SeriesStats struct {
	Scored       int `json:"scored"`
	KMeans       int `json:"kmeans"`
	Level        int `json:"level"`
	Anomalous    int `json:"anomalous"`
	P99KMeans    int `json:"p99_kmeans"`
	P99Level     int `json:"p99_level"`
	P99Anomalous int `json:"p99_anomalous"`
}

// under returns the newest sample's ruling and the state under rule.
func (s *series) under(rule Rule) (ruling, *hysteresis) {
	if rule == RuleP99 {
		return s.last.p99, &s.p99
	}
	return s.last.ruling, &s.state
}

// observe takes one raw sample: a value, and for a mean the count beside the sum.
func (s *series) observe(d *Detector, t time.Time, v, c float64) {
	if s.havePrev {
		gap := t.Sub(s.prevT)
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
	x, ok := s.transform(t, v, c)
	if !ok || math.IsNaN(x) || math.IsInf(x, 0) {
		return
	}
	s.buf = append(s.buf, sample{t: t, x: x})
	cut := 0
	for cut < len(s.buf) && s.buf[cut].t.Before(t.Add(-d.cfg.TrainWindow)) {
		cut++
	}
	s.buf = s.buf[cut:]
	if len(s.recent) == history {
		copy(s.recent, s.recent[1:])
		s.recent = s.recent[:history-1]
	}
	s.recent = append(s.recent, x)
	if len(s.recent) == history {
		s.score(d, t, x, newest(s.recent))
	} else {
		s.last = verdict{t: t, x: x}
	}
	if s.due(d, t) {
		s.train(d, t)
	}
}

// transform turns a raw sample into the modelled value: the value, a rate, a mean or an age.
func (s *series) transform(t time.Time, v, c float64) (float64, bool) {
	prevT, prevV, prevC, had := s.prevT, s.prevV, s.prevC, s.havePrev
	s.prevT, s.prevV, s.prevC, s.havePrev = t, v, c, true
	switch s.kind {
	case KindGauge:
		return v, true
	case KindAge:
		now := float64(t.UnixMilli()) / 1000
		switch {
		case v > 1e11: // epoch milliseconds
			return now - v/1000, true
		case v < 1e9: // not an epoch time, such as 0 for never
			return v, true
		}
		return now - v, true
	case KindRate:
		if !had {
			return 0, false
		}
		dt := t.Sub(prevT).Seconds()
		if v < prevV {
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
	if len(s.models) < cfg.MinModels {
		s.last = verdict{t: t, x: x}
		return
	}
	nd, p99 := s.judge(cfg, x, v)
	s.last = verdict{t: t, x: x, scored: true, ruling: nd, p99: p99}
	if s.state.push(t, nd.kmeans || nd.level, cfg.Hits, cfg.Of) {
		s.intervals = append(s.intervals, interval{from: s.state.since, to: t})
	}
	s.p99.push(t, p99.kmeans || p99.level, cfg.Hits, cfg.Of)
	// Only intervals that can still overlap a training window are kept in memory.
	keep := 0
	for keep < len(s.intervals) && s.intervals[keep].to.Before(t.Add(-cfg.TrainWindow)) {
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
		if p99.kmeans {
			s.stats.P99KMeans++
		}
		if p99.level {
			s.stats.P99Level++
		}
		if s.p99.anomalous {
			s.stats.P99Anomalous++
		}
	}
}

// judge rules on x and its vector v under Netdata's rule and the percentile rule: the k-means bit when every model
// that doesn't abstain finds v unusual, and the level bit when x is outside every model's range, once the ring covers
// LevelMinSpan. Each model's distance to v is measured once, for both.
func (s *series) judge(cfg *Config, x float64, v vec) (nd, p99 ruling) {
	levels := s.models[len(s.models)-1].To.Sub(s.models[0].From) >= cfg.LevelMinSpan
	var out [2]ruling
	voters := 0
	for i := range out {
		out[i].kmRatio = math.Inf(1)
		if levels {
			out[i].lvRatio = math.Inf(1)
		}
	}
	for _, m := range s.models {
		d := m.nearest(v)
		for i, rule := range Rules {
			if r, ok := m.shapeRatio(d, cfg.BitThreshold, rule); ok {
				out[i].kmRatio = min(out[i].kmRatio, r)
				if i == 0 {
					voters++ // a model abstains under both rules or neither
				}
			}
			if levels {
				out[i].lvRatio = min(out[i].lvRatio, m.levelRatio(x, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK, rule))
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
// every TrainEvery.
func (s *series) due(d *Detector, t time.Time) bool {
	if t.Before(s.nextTry) {
		return false
	}
	if len(s.models) == 0 {
		return len(s.buf) >= d.cfg.MinTrainVectors+history
	}
	return t.Sub(s.lastTrain) >= d.cfg.TrainEvery
}

// train fits a new model on the training window, leaving out the spans the series was anomalous in. When most of
// the window was anomalous it keeps the old models, unless that has gone on for RebaselineAfter: then the new normal
// is learned (absorbed), and the series stops being anomalous for it.
func (s *series) train(d *Detector, t time.Time) {
	cfg := &d.cfg
	rebaseline := s.keptOld > 0 && time.Duration(s.keptOld)*cfg.TrainEvery >= cfg.RebaselineAfter
	masked := func(at time.Time) bool {
		if rebaseline {
			return false
		}
		if s.state.anomalous && !at.Before(s.state.since) {
			return true
		}
		for _, iv := range s.intervals {
			if !at.Before(iv.from) && at.Before(iv.to) {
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
	for _, smp := range s.buf {
		if masked(smp.t) {
			nMasked++
			flush()
			prev = time.Time{}
			continue
		}
		if !prev.IsZero() && smp.t.Sub(prev) > 3*s.step {
			flush()
		}
		run = append(run, smp.x)
		values = append(values, smp.x)
		lo, hi = math.Min(lo, smp.x), math.Max(hi, smp.x)
		integer = integer && smp.x == math.Trunc(smp.x)
		prev = smp.t
	}
	flush()
	if 2*nMasked > len(s.buf) {
		s.keptOld++
		s.lastTrain = t
		d.trainings.keptOld++
		return
	}
	if len(vs) < cfg.MinTrainVectors {
		// Too few values in unbroken runs, after gaps or masking: try again a while later.
		s.nextTry = t.Add(cfg.TrainEvery / 6)
		d.trainings.tooFew++
		return
	}
	if len(vs) > cfg.MaxTrainVectors {
		picked := make([]vec, cfg.MaxTrainVectors)
		for i := range picked {
			picked[i] = vs[i*len(vs)/cfg.MaxTrainVectors]
		}
		vs = picked
	}
	centres, minDist, maxDist, p99Dist := train(vs, cfg.MaxIterations, s.seed^uint64(t.Unix())) //nolint:gosec // a seed: wrapping doesn't matter
	slices.Sort(values)
	m := &Model{
		From: s.buf[0].t, To: t, Trained: t, Centres: centres, MinDist: minDist, MaxDist: maxDist, P99Dist: p99Dist,
		Lo: lo, Hi: hi, PLo: percentile(values, 0.005), PHi: percentile(values, 0.995), Integer: integer,
	}
	s.models = append(s.models, m)
	if len(s.models) > cfg.Models {
		s.models = s.models[len(s.models)-cfg.Models:]
	}
	s.lastTrain, s.keptOld, s.constant = t, 0, lo == hi
	d.trainings.trained++
	if rebaseline {
		s.absorbed++
		d.trainings.absorbed++
	}
}

// fresh reports whether the series had a sample recently enough at t to count.
func (s *series) fresh(t time.Time) bool {
	return !s.last.t.IsZero() && t.Sub(s.last.t) <= max(3*s.step, 5*time.Minute)
}
