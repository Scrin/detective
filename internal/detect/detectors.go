package detect

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/stats"
)

// series is one result series of a signal's query, with its history and detector states.
type series struct {
	key       string
	labels    map[string]string
	entity    inventory.Entity
	hist      *grid
	firstSeen time.Time
	lastSeen  time.Time
	conds     map[string]*cond

	// restart detector
	start     float64
	haveStart bool
	restarts  []time.Time

	// episode is when the series' current run of deviations began: signals that start again within rearmAfter of
	// the last one's activity continue it. settled is set when an episode lasted long enough to be the series' new
	// level; deviation then stays quiet until the value has been back within its usual range for rearmAfter, and
	// normal counts the evaluations it has.
	episode, lastDeviant time.Time
	settled              bool
	normal               int
	// zSum and zN add up how far past the usual range, in σ and signed, the episode's deviations went, each
	// evaluation, for its average. A settled series whose value goes twice as far past it as that is reported again:
	// a leak that keeps growing, not a level that stayed. Distance past the usual range rather than the value itself,
	// so a level that follows a daily pattern, which keeps about the same distance from its usual range through the
	// day, stays settled; the average rather than the furthest, so a spike as it began doesn't raise the bar.
	zSum float64
	zN   int

	// held is the detectors whose threshold the series crossed without holding, so a near miss is logged once.
	held map[string]bool

	// Computed once per history step, because they only change when history does.
	slot     time.Time
	base     envelope
	shift    shiftState
	forecast forecastState
	chronic  bool
}

func (s *series) active() bool {
	for _, c := range s.conds {
		if c.active != nil {
			return true
		}
	}
	return false
}

// cond is one detector's state machine on one series: a condition must hold the watch's persist evaluations in a row
// to start a signal, and fail as many in a row to end it.
type cond struct {
	run    int
	since  time.Time
	quiet  int
	quietT time.Time
	active *Signal
}

// step advances the state machine. holds is the start condition and stays the (looser) condition to remain active.
// open builds the signal; update refreshes it while active. It returns the signal if it opened or closed.
func (c *cond) step(t time.Time, persist int, holds, stays bool, open func(start time.Time) *Signal, update func(*Signal)) (opened, closed *Signal) {
	if c.active == nil {
		if !holds {
			c.run = 0
			return nil, nil
		}
		if c.run == 0 {
			c.since = t
		}
		c.run++
		if c.run < persist {
			return nil, nil
		}
		c.active = open(c.since)
		c.run, c.quiet = 0, 0
		update(c.active)
		return c.active, nil
	}
	if stays {
		c.quiet = 0
		update(c.active)
		return nil, nil
	}
	if c.quiet == 0 {
		c.quietT = t
	}
	c.quiet++
	if c.quiet < persist {
		return nil, nil
	}
	sig := c.active
	sig.End = c.quietT
	c.active, c.quiet = nil, 0
	return nil, sig
}

type shiftState struct {
	ok          bool
	z           float64
	recent, ref float64
	consistent  bool
}

// forecastState is the soonest fill a window's line forecasts, and whether that holds a signal (within the window's
// reach) or only keeps one open (within half as much again).
type forecastState struct {
	ok           bool
	holds, stays bool
	levelled     bool // it would hold, but the value has stopped rising
	eta          time.Duration
	current      float64
	perHour      float64
	window       time.Duration
}

// step runs every detector of the watch's signal on series s at time t. x is NaN when the series has no value.
func (w *watch) step(ctx context.Context, s *series, t time.Time, x float64, res *Result) {
	set := w.set
	present := !math.IsNaN(x)
	if present {
		if s.firstSeen.IsZero() {
			s.firstSeen = t
		}
		s.lastSeen = t
	}
	if slot := t.Truncate(set.HistoryStep); !slot.Equal(s.slot) {
		s.slot = slot
		w.refresh(s, slot)
	}
	for _, det := range w.sig.Detectors {
		switch det {
		case config.DetectorVersion:
			continue
		case config.DetectorReload:
			w.reload(s, t, x, present, res)
			continue
		}
		c := s.conds[det]
		var holds, stays bool
		start := func(since time.Time) time.Time { return since }
		var update func(*Signal)
		switch det {
		case config.DetectorDeviation:
			holds, stays, update = w.deviation(s, x, t)
			z := 0.0
			if s.base.ok && !math.IsNaN(x) {
				z, _ = w.z(s.base, x)
			}
			if s.settled && s.zN == 0 {
				s.zSum, s.zN = z, 1 // settled before distances were kept, as restored from an older snapshot: as far as it is now
			}
			if s.settled && w.directionOK(z) && w.grown(s, z) {
				s.settled, s.normal, s.episode, s.zSum, s.zN = false, 0, time.Time{}, 0, 0
				res.SeriesEvents = append(res.SeriesEvents, SeriesGrown)
				w.log.DebugContext(ctx, "deviation grew past its settled level", "series", s.key, "entity", s.entity.String(), "z", z, "at", t.UTC())
			}
			if s.settled {
				if stays {
					s.normal = 0
				} else if s.normal++; time.Duration(s.normal)*set.Interval >= rearmAfter {
					s.settled = false
					res.SeriesEvents = append(res.SeriesEvents, SeriesRearmed)
					w.log.DebugContext(ctx, "deviation re-armed", "series", s.key, "entity", s.entity.String(), "at", t.UTC())
				}
			}
			if c.active != nil {
				if s.episode.IsZero() || c.active.Start.Sub(s.lastDeviant) > rearmAfter {
					s.episode, s.zSum, s.zN = c.active.Start, 0, 0
				}
				s.lastDeviant = t
				s.zSum, s.zN = s.zSum+z, s.zN+1
				if t.Sub(s.episode) >= lastingDeviation && !s.settled {
					res.SeriesEvents = append(res.SeriesEvents, SeriesSettled)
					w.log.DebugContext(ctx, "deviation settled", "series", s.key, "entity", s.entity.String(), "since", s.episode.UTC(), "at", t.UTC())
				}
				if t.Sub(s.episode) >= lastingDeviation {
					s.settled, s.normal = true, 0
				}
			}
			if s.settled {
				holds, stays = false, false
			}
		case config.DetectorShift:
			holds, stays, update = w.shift(s)
		case config.DetectorSaturation:
			holds, stays, update = w.saturation(s, x)
		case config.DetectorAbsence:
			holds, stays, update = w.absence(s, t, present)
			start = func(time.Time) time.Time { return s.lastSeen.Add(set.Interval) }
		case config.DetectorHealth:
			holds, stays = present && x >= w.sig.MinDelta && !s.chronic, present
			update = func(sig *Signal) {
				if present && x >= sig.Value {
					sig.Value, sig.Score = x, x
					sig.Summary = w.summary(s, "is "+formatValue(w.sig.Unit, x))
				}
			}
		case config.DetectorRestart:
			holds, stays, update = w.restart(s, t, x, present, res)
			start = func(time.Time) time.Time { return s.restarts[max(0, len(s.restarts)-crashLoopRestarts)] }
		}
		w.nearMiss(ctx, s, det, t, x, holds, c.active != nil, stays, res)
		opened, closed := c.step(t, w.persist, holds, stays, func(since time.Time) *Signal {
			return &Signal{
				ID:       det + "/" + w.sig.Name + "/" + s.key,
				Detector: det,
				Name:     w.sig.Name,
				Entity:   s.entity,
				Labels:   s.labels,
				Start:    start(since),
				Critical: w.sig.Critical,
				Query:    w.query,
				Source:   w.source,
				Score:    math.Inf(-1),
			}
		}, update)
		if opened != nil {
			res.Opened = append(res.Opened, *opened)
		}
		if closed != nil {
			res.Closed = append(res.Closed, *closed)
		}
	}
}

// nearMiss records a near miss: a threshold crossed without the condition holding, once until the series falls back
// below the threshold. It's counted in res, logged at DEBUG and an event on the signal's span; the series'
// evaluation is logged at TRACE.
func (w *watch) nearMiss(ctx context.Context, s *series, det string, t time.Time, x float64, holds, active, stays bool, res *Result) {
	if w.log.Enabled(ctx, logging.LevelTrace) {
		w.log.Log(ctx, logging.LevelTrace, "series evaluated", "series", s.key, "detector", det, "at", t.UTC(), "value", finite(x),
			"holds", holds, "stays", stays, "active", active)
	}
	reason, why := "", ""
	if !holds && !active {
		reason, why = w.heldBack(s, det, x, t)
	}
	if reason == "" {
		delete(s.held, det)
		return
	}
	if s.held[det] {
		return
	}
	if s.held == nil {
		s.held = map[string]bool{}
	}
	s.held[det] = true
	res.HeldBack = append(res.HeldBack, NearMiss{Detector: det, Reason: reason})
	if w.log.Enabled(ctx, slog.LevelDebug) {
		w.log.DebugContext(ctx, "signal held back", "series", s.key, "entity", s.entity.String(), "detector", det, "at", t.UTC(), "value", finite(x), "why", why)
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.AddEvent("signal held back", trace.WithAttributes(attribute.String("detective.series.key", s.key),
			attribute.String("detective.entity", s.entity.String()), attribute.String("detective.detector", det),
			attribute.String("detective.at", t.UTC().Format(time.RFC3339)), attribute.String("detective.why", why)))
	}
}

// heldBack says why a series that crossed a detector's threshold doesn't hold, as one of the Held constants and in
// words, or "" twice when it didn't cross it. It mirrors deviation's, shift's and saturation's conditions, for metrics
// and the log only.
func (w *watch) heldBack(s *series, det string, x float64, at time.Time) (reason, why string) {
	t := w.set.Threshold
	switch det {
	case config.DetectorDeviation:
		if !s.base.ok || math.IsNaN(x) {
			return "", ""
		}
		z, edge := w.z(s.base, x)
		if !w.directionOK(z) || math.Abs(z) < t {
			return "", ""
		}
		if s.settled {
			return HeldSettled, "it settled at a new level; it's reported again after an hour back in its usual range, or once twice as far past it as it went on average"
		}
		if w.lasted(s, x, z, edge, at) {
			return HeldLasting, "it has kept this level since its last deviation began"
		}
		if !w.bigEnough(x, edge, 1) {
			return HeldTooSmall, fmt.Sprintf("the change from %s is below min_delta %g or min_relative %g", formatValue(w.sig.Unit, edge), w.sig.MinDelta, w.sig.MinRelative)
		}
	case config.DetectorShift:
		st := s.shift
		if !st.ok || !w.directionOK(st.z) || math.Abs(st.z) < t {
			return "", ""
		}
		if s.base.ok {
			if z, _ := w.z(s.base, st.recent); math.Abs(z) < t/2 || (z > 0) != (st.z > 0) {
				return HeldUsualPattern, "the new level is within the usual daily pattern"
			}
		}
		if !st.consistent {
			return HeldInconsistent, "the last half hour wasn't consistently past the old level"
		}
		if !w.bigEnough(st.recent, st.ref, 1) {
			return HeldTooSmall, fmt.Sprintf("the change from %s is below min_delta %g or min_relative %g", formatValue(w.sig.Unit, st.ref), w.sig.MinDelta, w.sig.MinRelative)
		}
	case config.DetectorSaturation:
		if s.forecast.levelled {
			return HeldLevelled, "the line through its values reaches the limit in time, but they've stopped rising along it"
		}
	}
	return "", ""
}

// finite returns x for the log, or nil when it's NaN or infinite, which JSON can't carry.
func finite(x float64) any {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return nil
	}
	return x
}

// refresh recomputes what depends only on history, once per history step.
func (w *watch) refresh(s *series, slot time.Time) {
	s.base = w.seasonal(s, slot)
	if w.has(config.DetectorShift) {
		s.shift = w.shiftAt(s, slot)
	}
	if w.has(config.DetectorSaturation) {
		s.forecast = w.forecastAt(s, slot)
	}
	if w.has(config.DetectorHealth) {
		s.chronic = s.hist.coverage(slot.Add(-24*time.Hour), slot.Add(-shiftRecent)) >= 0.5
	}
}

func (w *watch) has(det string) bool { return slices.Contains(w.sig.Detectors, det) }

// envelope is the usual range at a time of day: the typical daily high and low near that time, and how much
// they vary from day to day.
type envelope struct {
	ok     bool
	hi, lo stats.Robust
}

// seasonal is the baseline for t: each previous day's high and low near the same local time of day. Using each
// day's extremes rather than all its samples means a short job that runs every night is part of the usual range,
// instead of being outvoted by the quiet minutes around it.
func (w *watch) seasonal(s *series, t time.Time) envelope {
	set := w.set
	if !w.has(config.DetectorDeviation) && !w.has(config.DetectorShift) {
		return envelope{}
	}
	var his, los []float64
	local := t.In(set.Location)
	for d := 1; d <= set.BaselineDays; d++ {
		c := local.AddDate(0, 0, -d)
		hi, lo, n := math.Inf(-1), math.Inf(1), 0
		s.hist.each(c.Add(-seasonalHalfWindow), c.Add(seasonalHalfWindow), func(_ time.Time, x float64) {
			hi, lo, n = max(hi, x), min(lo, x), n+1
		})
		if n > 0 {
			his, los = append(his, hi), append(los, lo)
		}
	}
	if len(his) < minBaselineDays {
		return envelope{}
	}
	return envelope{ok: true, hi: stats.Summarise(his), lo: stats.Summarise(los)}
}

// z scores x against the envelope: positive above the usual high, negative below the usual low, 0 in between.
// It returns the edge of the envelope x was compared with.
func (w *watch) z(e envelope, x float64) (z, edge float64) {
	up := e.hi.Z(x, w.floor(e.hi))
	down := e.lo.Z(x, w.floor(e.lo))
	switch {
	case up > 0 && w.sig.Direction != config.DirectionDown:
		return up, e.hi.Median
	case down < 0 && w.sig.Direction != config.DirectionUp:
		return down, e.lo.Median
	}
	return 0, e.hi.Median
}

// floor is the smallest spread a z-score divides by. A flat baseline would otherwise turn every small change into
// an enormous score; with min_delta in the floor, a change of exactly min_delta on a flat baseline scores the
// threshold.
func (w *watch) floor(r stats.Robust) float64 {
	return max(r.Spread, relativeFloor*math.Abs(r.Median), w.sig.MinDelta/w.set.Threshold, 1e-9)
}

// bigEnough applies the signal's absolute and relative guards to a change from base to x. The relative guard is a
// factor either way, so a drop can count without reaching zero.
func (w *watch) bigEnough(x, base, scale float64) bool {
	delta := math.Abs(x - base)
	if delta < w.sig.MinDelta*scale {
		return false
	}
	f := 1 + w.sig.MinRelative*scale
	if x >= base {
		return delta >= (f-1)*math.Abs(base)
	}
	return delta >= (1-1/f)*math.Abs(base)
}

func (w *watch) directionOK(z float64) bool {
	switch w.sig.Direction {
	case config.DirectionUp:
		return z > 0
	case config.DirectionDown:
		return z < 0
	}
	return z != 0
}

// deviation: the value is far from what's usual at this time of day, and not a level kept since the last deviation.
func (w *watch) deviation(s *series, x float64, at time.Time) (holds, stays bool, update func(*Signal)) {
	if !s.base.ok || math.IsNaN(x) {
		return false, false, func(*Signal) {}
	}
	z, edge := w.z(s.base, x)
	t := w.set.Threshold
	ok := w.directionOK(z)
	holds = ok && math.Abs(z) >= t && w.bigEnough(x, edge, 1) && !w.lasted(s, x, z, edge, at)
	stays = ok && math.Abs(z) >= t/2 && w.bigEnough(x, edge, 0.5)
	return holds, stays, func(sig *Signal) {
		if math.Abs(z) <= sig.Score {
			return
		}
		sig.Value, sig.Baseline, sig.Score = x, edge, math.Abs(z)
		dir := "above its usual high"
		if z < 0 {
			dir = "below its usual low"
		}
		sig.Summary = w.summary(s, fmt.Sprintf("is %s, %.1fσ %s of %s at this time of day",
			formatValue(w.sig.Unit, x), math.Abs(z), dir, formatValue(w.sig.Unit, edge)))
	}
}

// grown reports whether z, for a settled series, is twice as far past the usual range as the episode it settled in
// went on average, in the same direction.
func (w *watch) grown(s *series, z float64) bool {
	if s.zN == 0 {
		return false
	}
	avg := s.zSum / float64(s.zN)
	return z*avg > 0 && math.Abs(z) >= 2*math.Abs(avg)
}

// lasted reports whether x, past the usual range's edge, continues a level the series has kept since its last
// deviation began: never back since then past the edge it's past now, by as much as keeps a deviation open, and x
// no further than that deviation went while it was reported, by more than a spread. Deviation compares with the
// usual range at this time of day, which changes through the day, so a level that stayed would fall within it at
// some hours and come out of it at others, such as each morning if the old days were quiet then; that level was
// reported when it began. A level that began within the usual range, such as a busy day's that doesn't drop at night
// as usual, didn't start with a deviation, so it's reported; and one that grows past what was reported, such as a
// leak, is reported again.
func (w *watch) lasted(s *series, x, z, edge float64, at time.Time) bool {
	if s.episode.IsZero() || s.lastDeviant.Before(s.episode) {
		return false
	}
	to := at.Add(-w.set.HistoryStep)
	since, reported := s.hist.values(s.episode, to), s.hist.values(s.episode, s.lastDeviant)
	if len(since) == 0 || len(reported) == 0 || s.hist.coverage(s.episode, to) < 0.8 {
		return false
	}
	t := w.set.Threshold
	if z > 0 {
		f := w.floor(s.base.hi)
		return (slices.Min(since)-edge)/f >= t/2 && x <= slices.Max(reported)+f
	}
	f := w.floor(s.base.lo)
	return (edge-slices.Max(since))/f >= t/2 && x >= slices.Min(reported)-f
}

func (w *watch) shiftAt(s *series, t time.Time) shiftState {
	step := w.set.HistoryStep
	recent := s.hist.values(t.Add(-shiftRecent+step), t)
	ref := s.hist.values(t.Add(-shiftRecent-shiftReference+step), t.Add(-shiftRecent))
	if float64(len(recent)) < 0.8*float64(shiftRecent/step) || float64(len(ref)) < 0.8*float64(shiftReference/step) {
		return shiftState{}
	}
	r := stats.Summarise(ref)
	f := w.floor(r)
	med := stats.Median(recent)
	st := shiftState{ok: true, z: (med - r.Median) / f, recent: med, ref: r.Median, consistent: true}
	for _, x := range recent {
		if (st.z > 0 && x < r.Median+3*f) || (st.z < 0 && x > r.Median-3*f) {
			st.consistent = false
		}
	}
	return st
}

// shift: the level changed over the last half hour and stayed changed, beyond the daily pattern.
func (w *watch) shift(s *series) (holds, stays bool, update func(*Signal)) {
	st := s.shift
	if !st.ok {
		return false, false, func(*Signal) {}
	}
	t := w.set.Threshold
	ok := w.directionOK(st.z)
	// A shift that matches the usual daily pattern, such as the morning ramp, isn't one.
	seasonalOK := true
	if s.base.ok {
		z, _ := w.z(s.base, st.recent)
		seasonalOK = math.Abs(z) >= t/2 && (z > 0) == (st.z > 0)
	}
	holds = ok && seasonalOK && st.consistent && math.Abs(st.z) >= t && w.bigEnough(st.recent, st.ref, 1)
	stays = ok && math.Abs(st.z) >= t/2 && w.bigEnough(st.recent, st.ref, 0.5)
	return holds, stays, func(sig *Signal) {
		if math.Abs(st.z) <= sig.Score {
			return
		}
		sig.Value, sig.Baseline, sig.Score = st.recent, st.ref, math.Abs(st.z)
		verb := "rose"
		if st.z < 0 {
			verb = "fell"
		}
		sig.Summary = w.summary(s, fmt.Sprintf("%s to %s from %s over the last half hour and stayed there",
			verb, formatValue(w.sig.Unit, st.recent), formatValue(w.sig.Unit, st.ref)))
	}
}

// fullMargin is how close to its limit, as a share of it, a value counts as full.
const fullMargin = 0.01

// forecastWindows are the spans a forecast fits a line over, and how far ahead each may reach: the last hour's
// climb only an hour ahead, so a fill in minutes is caught without an hour's burst on a disk or in memory being
// taken for one a few hours off; 6 and 24 hours, as far as the horizon (0).
var forecastWindows = []struct{ span, reach time.Duration }{
	{time.Hour, time.Hour},
	{6 * time.Hour, 0},
	{24 * time.Hour, 0},
}

// stillRising is the share of a line's slope that the last quarter of its window must still have for the line to be a
// trend. A value that jumped once and then stayed fits a line well enough (an R2 of 0.75) when the jump is halfway
// through the window, half a window after it.
const stillRising = 0.5

func (w *watch) forecastAt(s *series, t time.Time) forecastState {
	best, levelled := forecastState{}, false
	for _, fw := range forecastWindows {
		win := fw.span
		from := t.Add(-win)
		if s.hist.coverage(from, t) < 0.8 {
			continue
		}
		var xs, ys []float64
		s.hist.each(from, t, func(at time.Time, x float64) {
			xs = append(xs, at.Sub(t).Hours())
			ys = append(ys, x)
		})
		fit := stats.LinearFit(xs, ys)
		if fit.N == 0 || fit.Slope <= 0 || fit.R2 < 0.75 {
			continue
		}
		cur := ys[len(ys)-1]
		reach := w.set.Horizon
		if fw.reach > 0 {
			reach = min(reach, fw.reach)
		}
		hours := math.Max(0, (w.sig.Limit-cur)/fit.Slope)
		if hours > 1.5*reach.Hours() {
			// Beyond what this window may forecast; also keeps a near-flat trend from overflowing a Duration.
			continue
		}
		eta := time.Duration(hours * float64(time.Hour))
		f := forecastState{ok: true, holds: eta <= reach, stays: true, eta: eta, current: cur, perHour: fit.Slope, window: win}
		late := len(xs) - min(len(xs), max(3, len(xs)/4))
		full := cur >= w.sig.Limit*(1-fullMargin) // a jump to full is no less a problem for having ended
		if f.holds && !full && stats.LinearFit(xs[late:], ys[late:]).Slope < stillRising*fit.Slope {
			f.holds, levelled = false, true
		}
		// A window that holds a signal wins over one that only keeps it open; then the soonest fill.
		if !best.ok || f.holds && !best.holds || f.holds == best.holds && f.eta < best.eta {
			best = f
		}
	}
	best.levelled = levelled && !best.holds
	return best
}

// saturation: at the current trend, the value reaches its limit within the horizon. A signal opens only while the value
// is still rising, or has reached its limit. One open stays open while the line still fits, or while the value is at
// its limit, within fullMargin of it, though a full value no longer rises: being full is no reason to end. A value at
// its limit without a trend opens nothing, as a volume kept full on purpose isn't filling.
func (w *watch) saturation(s *series, x float64) (holds, stays bool, update func(*Signal)) {
	f := s.forecast
	full := !math.IsNaN(x) && w.sig.Limit > 0 && x >= w.sig.Limit*(1-fullMargin)
	if !f.ok {
		if !full {
			return false, false, func(*Signal) {}
		}
		return false, true, func(sig *Signal) {
			sig.Value, sig.Baseline, sig.Critical = x, w.sig.Limit, true
			sig.Summary = w.summary(s, fmt.Sprintf("is %s, at its limit of %s: it's full", formatValue(w.sig.Unit, x), formatValue(w.sig.Unit, w.sig.Limit)))
		}
	}
	return f.holds, f.stays || full, func(sig *Signal) {
		score := float64(w.set.Horizon) / math.Max(float64(f.eta), float64(time.Minute))
		if score <= sig.Score {
			return
		}
		sig.Value, sig.Baseline, sig.Score = f.current, w.sig.Limit, score
		sig.Critical = sig.Critical || f.eta <= w.set.CriticalWithin
		when := "it's full"
		if f.eta > 0 {
			when = "it's full in about " + formatDuration(f.eta)
		}
		sig.Summary = w.summary(s, fmt.Sprintf("is %s and rising %s over the last %s; at this rate %s",
			formatValue(w.sig.Unit, f.current), formatRate(w.sig.Unit, f.perHour), formatDuration(f.window), when))
	}
}

// absence: a series that reported steadily has stopped.
func (w *watch) absence(s *series, t time.Time, present bool) (holds, stays bool, update func(*Signal)) {
	if present || s.lastSeen.IsZero() {
		return false, false, func(*Signal) {}
	}
	gone := t.Sub(s.lastSeen)
	steady := s.lastSeen.Sub(s.firstSeen) >= presenceWindow && s.hist.coverage(s.lastSeen.Add(-presenceWindow), s.lastSeen) >= 0.9
	holds = steady && gone >= absenceAfter && gone < absenceMaxAge && !w.replaced(s)
	stays = gone < absenceMaxAge
	return holds, stays, func(sig *Signal) {
		if sig.Summary != "" {
			return
		}
		sig.Score = 1
		sig.Summary = w.summary(s, "stopped reporting at "+s.lastSeen.In(w.set.Location).Format("2006-01-02 15:04 MST")+", after reporting steadily for at least a day")
	}
}

// reload records a change when a reload timestamp moves forward.
func (w *watch) reload(s *series, t time.Time, x float64, present bool, res *Result) {
	if !present {
		return
	}
	if s.haveStart && x > s.start+1 {
		at := time.Unix(0, int64(x*float64(time.Second)))
		if at.After(t) || at.Before(t.Add(-w.set.Interval*2)) {
			at = t
		}
		res.Changes = append(res.Changes, Change{
			At: at, Kind: ChangeReload, Name: w.sig.Name, Entity: s.entity, Labels: s.labels,
			Detail: w.summary(s, "was reloaded"),
		})
	}
	if !s.haveStart || x > s.start {
		s.start, s.haveStart = x, true
	}
}

func (w *watch) versionKey(s *series) string {
	labels := make(map[string]string, len(s.labels))
	for k, v := range s.labels {
		if k != w.sig.VersionLabel {
			labels[k] = v
		}
	}
	return seriesKey(labels)
}

// trackVersions records a change when the version label of a series takes a new value. While old and new overlap
// for a scrape or two, the old value still counts as current, so the change is recorded once.
func (w *watch) trackVersions(t time.Time, i int, ordered []*series, values map[*series][]float64, res *Result) {
	now := map[string][]*series{}
	for _, s := range ordered {
		if v, ok := values[s]; ok && !math.IsNaN(v[i]) {
			k := w.versionKey(s)
			now[k] = append(now[k], s)
		}
	}
	for k, ss := range now {
		cur, known := w.versions[k]
		latest := ss[0]
		stillOld := false
		for _, s := range ss {
			if s.labels[w.sig.VersionLabel] == cur.value {
				stillOld = true
			}
			if s.firstSeen.After(latest.firstSeen) {
				latest = s
			}
		}
		if stillOld {
			continue
		}
		next := latest.labels[w.sig.VersionLabel]
		if known {
			res.Changes = append(res.Changes, Change{
				At: t, Kind: ChangeVersion, Name: w.sig.Name, Entity: latest.entity, Labels: latest.labels,
				Detail: w.summary(latest, fmt.Sprintf("changed from %s to %s", cur.value, next)),
			})
		}
		w.versions[k] = versionState{value: next, at: t}
	}
}

// replaced reports whether another series of the same scope and group appeared around when s disappeared, as when
// a container is recreated under a new name or a target moves to a new address.
func (w *watch) replaced(s *series) bool {
	for _, o := range w.series {
		if o != s && o.entity.Scope == s.entity.Scope && o.entity.Group == s.entity.Group &&
			o.firstSeen.After(s.lastSeen.Add(-replacedWithin)) && o.firstSeen.Before(s.lastSeen.Add(replacedWithin)) {
			return true
		}
	}
	return false
}

// restart: records restarts as changes, and signals a crash loop when they come in quick succession.
func (w *watch) restart(s *series, t time.Time, x float64, present bool, res *Result) (holds, stays bool, update func(*Signal)) {
	if present {
		switch w.sig.Restart {
		case config.RestartCounter:
			if s.haveStart && x > s.start {
				for range int(math.Round(x - s.start)) {
					w.restarted(s, t, res)
				}
			}
			s.start, s.haveStart = x, true
		default:
			if s.haveStart && x > s.start+1 {
				at := time.Unix(0, int64(x*float64(time.Second)))
				if at.After(t) || at.Before(t.Add(-w.set.Interval*2)) {
					at = t
				}
				w.restarted(s, at, res)
			}
			if !s.haveStart || x > s.start {
				s.start, s.haveStart = x, true
			}
		}
	}
	cut := t.Add(-crashLoopWindow)
	i := sort.Search(len(s.restarts), func(i int) bool { return s.restarts[i].After(cut) })
	s.restarts = s.restarts[i:]
	n := len(s.restarts)
	holds, stays = n >= crashLoopRestarts, n >= crashLoopRestarts-1
	return holds, stays, func(sig *Signal) {
		if float64(n) <= sig.Score {
			return
		}
		sig.Value, sig.Score = float64(n), float64(n)
		sig.Summary = w.summary(s, fmt.Sprintf("restarted %d times in %s", n, formatDuration(crashLoopWindow)))
	}
}

func (w *watch) restarted(s *series, at time.Time, res *Result) {
	s.restarts = append(s.restarts, at)
	res.Changes = append(res.Changes, Change{
		At: at, Kind: ChangeRestart, Name: w.sig.Name, Entity: s.entity, Labels: s.labels,
		Detail: w.summary(s, "restarted"),
	})
}

// summary writes "<description> on <entity, kept labels> <clause>".
func (w *watch) summary(s *series, clause string) string {
	subject := s.entity.String()
	var extra []string
	for _, k := range w.sig.Keep {
		if v := s.labels[k]; v != "" && k != s.entity.Scope.Label && k != s.entity.Group.Label && k != s.entity.Workload.Label {
			extra = append(extra, k+"="+v)
		}
	}
	if len(extra) > 0 {
		subject += " " + strings.Join(extra, " ")
	}
	desc := w.sig.Description
	if desc == "" {
		desc = w.sig.Name
	}
	return fmt.Sprintf("%s (%s) %s", desc, subject, clause)
}
