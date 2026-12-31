package detect

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/tracing"
)

// Source answers range queries. query.Metrics and query.Logs are the real ones; tests and the injector have their
// own.
type Source interface {
	Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error)
}

// Sources are where signals' queries run: PromQL on the metrics store, LogQL metric queries on Loki.
type Sources struct {
	Metrics Source
	Logs    Source
}

// Settings tune the engine.
type Settings struct {
	// Interval is the evaluation step.
	Interval time.Duration
	// HistoryStep is the resolution of the history baselines are built from.
	HistoryStep time.Duration
	// Window is the rate window that replaces <window> in PromQL.
	Window time.Duration
	// LogWindow replaces <window> in LogQL. Log lines are sparser than samples, so it's longer.
	LogWindow      time.Duration
	BaselineDays   int
	Threshold      float64
	Persist        int
	Horizon        time.Duration
	CriticalWithin time.Duration
	// Location is where "the same time of day" is measured, so a 03:00 job still lines up after a DST change.
	Location *time.Location
	// Concurrency caps how many signals are queried at once.
	Concurrency int
}

// NewSettings derives the engine's settings from the config and the source's scrape interval.
func NewSettings(d config.Detect, loc *time.Location, scrape time.Duration) Settings {
	if scrape <= 0 {
		scrape = time.Minute
	}
	interval := max(time.Duration(d.Interval), scrape)
	step := max(5*time.Minute, interval)
	if step%interval != 0 {
		step = (step/interval + 1) * interval
	}
	if loc == nil {
		loc = time.UTC
	}
	return Settings{
		Interval:       interval,
		HistoryStep:    step,
		Window:         4 * scrape,
		LogWindow:      step,
		BaselineDays:   d.BaselineDays,
		Threshold:      d.Threshold,
		Persist:        d.Persist,
		Horizon:        time.Duration(d.Horizon),
		CriticalWithin: time.Duration(d.CriticalWithin),
		Location:       loc,
		Concurrency:    4,
	}
}

// Timing constants that aren't worth configuring yet.
const (
	seasonalHalfWindow = 15 * time.Minute // each day's high and low are taken within this of the same time of day
	minBaselineDays    = 3
	replacedWithin     = 15 * time.Minute // a series that appears this close to another's disappearance replaces it
	shiftRecent        = 30 * time.Minute
	shiftReference     = 6 * time.Hour
	// lastingDeviation ends a deviation that lasts this long: the value has a new level, which shift reports, and
	// the baseline takes days to follow. Without it, one lasting change stays open for days.
	lastingDeviation = 6 * time.Hour
	// rearmAfter is how long a settled series must be back within its usual range before a deviation can start
	// again, so brief returns don't report the same lasting change over and over.
	rearmAfter        = time.Hour
	absenceAfter      = 10 * time.Minute
	absenceMaxAge     = 24 * time.Hour // a series gone this long is just gone
	presenceWindow    = 24 * time.Hour // how long a series must have reported before its absence counts
	crashLoopWindow   = 30 * time.Minute
	crashLoopRestarts = 3
	relativeFloor     = 0.05 // the smallest spread, as a share of the median, so flat baselines aren't hair-triggers
)

// Engine runs the detectors over every signal.
type Engine struct {
	set Settings
	src Sources
	// mu guards watches, which Split reads from triage's goroutine while Recheck adds to them. The loop's own reads
	// need no lock: it's the only writer.
	mu      sync.RWMutex
	watches []*watch
	// skipped are the watches Prune and Recheck left out, with why, for Recheck to check again.
	skipped []skippedWatch
	log     *slog.Logger
}

type skippedWatch struct {
	w   *watch
	why Skipped
}

// New returns an engine for signals, resolving entities with mapping. Signals whose source is missing are skipped.
func New(set Settings, src Sources, mapping inventory.Mapping, signals []config.Signal, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	e := &Engine{set: set, src: src, log: log}
	for _, sig := range signals {
		w := newWatch(sig, mapping, set)
		w.log = log.With("name", sig.Name)
		w.src = src.Metrics
		if sig.LogQL != "" {
			w.src = src.Logs
		}
		if w.src != nil {
			e.watches = append(e.watches, w)
		}
	}
	return e
}

// ScopeSignals returns the log-volume signal of each scope: lines per second per entity, of the lines it reads.
func ScopeSignals(scopes []config.Scope) []config.Signal {
	out := make([]config.Signal, 0, len(scopes))
	for _, s := range scopes {
		detectors, direction := []string{config.DetectorDeviation, config.DetectorShift, config.DetectorAbsence}, config.DirectionBoth
		if s.Filtered() {
			// Fewer of some of the lines, such as errors, or none, is no sign that a service went quiet.
			detectors, direction = []string{config.DetectorDeviation, config.DetectorShift}, config.DirectionUp
		}
		out = append(out, config.Signal{
			Name:        "log_volume_" + strings.ReplaceAll(s.Name, "-", "_"),
			Description: "log lines a second",
			LogQL:       fmt.Sprintf("sum by (<by>) (rate(%s[<window>]))", s.Logs),
			Detectors:   detectors,
			Direction:   direction,
			MinDelta:    0.1,
			MinRelative: 1,
			Unit:        "per_second",
			Require:     "scope",
		})
	}
	return out
}

// Skipped is a signal the engine doesn't evaluate, and why.
type Skipped struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
	// Failed is set when the check for the metric failed, rather than finding no series.
	Failed bool `json:"failed,omitempty"`
}

// Prune drops signals whose required metric has no series at t, or couldn't be checked, and returns them. Recheck
// checks them again.
func (e *Engine) Prune(ctx context.Context, t time.Time) []Skipped {
	ctx = tracing.Bulk(ctx) // counting every series of a metric
	var kept []*watch
	e.skipped = nil
	for _, w := range e.watches {
		if why, ok := w.check(ctx, t); ok {
			kept = append(kept, w)
		} else {
			e.skipped = append(e.skipped, skippedWatch{w, why})
		}
	}
	e.mu.Lock()
	e.watches = kept
	e.mu.Unlock()
	return e.Skipped()
}

// Recheck checks the skipped signals again at t. Those whose metric has series now are evaluated from the next
// evaluation on, which reads their whole history, and Recheck returns their names; the rest stay skipped. A backend
// that was down at the start, or a metric that appears with its first event, so costs a signal until the next check,
// not until a restart.
func (e *Engine) Recheck(ctx context.Context, t time.Time) []string {
	ctx = tracing.Bulk(ctx)
	var back []string
	var add []*watch
	still := e.skipped[:0]
	for _, s := range e.skipped {
		if why, ok := s.w.check(ctx, t); ok {
			add = append(add, s.w)
			back = append(back, s.w.sig.Name)
		} else {
			still = append(still, skippedWatch{s.w, why})
		}
	}
	e.skipped = still
	if len(add) > 0 {
		e.mu.Lock()
		e.watches = append(e.watches, add...)
		e.mu.Unlock()
	}
	return back
}

// Skipped returns the signals the engine doesn't evaluate, and why.
func (e *Engine) Skipped() []Skipped {
	out := make([]Skipped, len(e.skipped))
	for i, s := range e.skipped {
		out[i] = s.why
	}
	return out
}

// check reports whether the signal's required metric has series at t, and why not when it hasn't.
func (w *watch) check(ctx context.Context, t time.Time) (Skipped, bool) {
	if w.sig.Requires == "" {
		return Skipped{}, true
	}
	ss, err := w.src.Range(ctx, "count("+w.sig.Requires+")", t, t, time.Minute)
	switch {
	case err != nil:
		return Skipped{Name: w.sig.Name, Reason: "can't check for " + w.sig.Requires + ": " + err.Error(), Failed: true}, false
	case len(ss) == 0 || len(ss[0].Points) == 0:
		return Skipped{Name: w.sig.Name, Reason: "no " + w.sig.Requires + " series"}, false
	}
	return Skipped{}, true
}

// Names returns the signals the engine evaluates.
func (e *Engine) Names() []string {
	out := make([]string, len(e.watches))
	for i, w := range e.watches {
		out[i] = w.sig.Name
	}
	return out
}

// Result is what one evaluation produced. Signals are snapshots.
type Result struct {
	Opened  []Signal
	Closed  []Signal
	Changes []Change
	// Errors are the reads that failed, each a *ReadError when it's known which part of the evaluation failed.
	Errors []error
	// What the evaluation saw, for metrics: the near misses that began, what happened to the series watched (one of
	// the Series constants each), and each signal's series and how long it took.
	HeldBack     []NearMiss
	SeriesEvents []string
	Signals      []SignalStat
}

// NearMiss is a series that crossed a detector's threshold without its condition holding: the detector, and why
// it didn't hold, one of the Held constants.
type NearMiss struct{ Detector, Reason string }

// Why a near miss didn't hold.
const (
	HeldSettled      = "settled"       // the series settled at a new level, and deviation re-arms after an hour back
	HeldLasting      = "lasting"       // deviation: the series has kept this level for the last six hours
	HeldTooSmall     = "too_small"     // the change is below min_delta or min_relative
	HeldUsualPattern = "usual_pattern" // shift: the new level is within the usual daily pattern
	HeldInconsistent = "inconsistent"  // shift: the last half hour wasn't consistently past the old level
	HeldLevelled     = "levelled_off"  // saturation: the value would reach its limit in time, but has stopped rising
)

// What happens to the series a signal watches.
const (
	SeriesAppeared = "appeared" // a series the signal didn't have; the start's history read doesn't count
	SeriesGone     = "gone"     // forgotten after the baseline window without data
	SeriesRearmed  = "rearmed"  // deviation watches again a series that settled at a new level
	SeriesSettled  = "settled"  // a lasting deviation is taken as the series' new level
	SeriesGrown    = "grown"    // a settled series went twice as far past its usual range as it had on average: reported again
)

// SignalStat is one signal's part of an evaluation.
type SignalStat struct {
	Name   string
	Series int
	Took   time.Duration
}

// ReadError is a failed read for one part of an evaluation: a signal's query, a log scope's lines, or Grafana's
// annotations. Part names it the same way each time, so a caller can tell when that part starts and stops failing,
// whatever the error says.
type ReadError struct {
	Part string
	Err  error
}

func (e *ReadError) Error() string { return e.Part + ": " + e.Err.Error() }

func (e *ReadError) Unwrap() error { return e.Err }

// Evaluate runs every detector at each step after from, up to and including to. Calls must move forward in time;
// the live loop calls it every interval and a backtest calls it a day at a time.
func (e *Engine) Evaluate(ctx context.Context, from, to time.Time) Result {
	first := from.Truncate(e.set.Interval).Add(e.set.Interval)
	last := to.Truncate(e.set.Interval)
	var res Result
	if last.Before(first) {
		return res
	}
	var mu sync.Mutex
	sem := make(chan struct{}, max(e.set.Concurrency, 1))
	var wg sync.WaitGroup
	for _, w := range e.watches {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var r Result
			ctx, span := tracing.Start(ctx, "detect "+w.sig.Name, trace.WithAttributes(tracing.Signal.String(w.sig.Name)))
			started := time.Now()
			err := w.evaluate(ctx, w.src, first, last, &r)
			r.Signals = append(r.Signals, SignalStat{Name: w.sig.Name, Series: len(w.series), Took: time.Since(started)})
			if err != nil {
				r.Errors = append(r.Errors, &ReadError{Part: w.sig.Name, Err: err})
			}
			endDetect(span, len(w.series), r, err)
			mu.Lock()
			res.Opened = append(res.Opened, r.Opened...)
			res.Closed = append(res.Closed, r.Closed...)
			res.Changes = append(res.Changes, r.Changes...)
			res.Errors = append(res.Errors, r.Errors...)
			res.HeldBack = append(res.HeldBack, r.HeldBack...)
			res.SeriesEvents = append(res.SeriesEvents, r.SeriesEvents...)
			res.Signals = append(res.Signals, r.Signals...)
			mu.Unlock()
		})
	}
	wg.Wait()
	sort.SliceStable(res.Opened, func(i, j int) bool { return res.Opened[i].Start.Before(res.Opened[j].Start) })
	sort.SliceStable(res.Closed, func(i, j int) bool { return res.Closed[i].End.Before(res.Closed[j].End) })
	sort.SliceStable(res.Changes, func(i, j int) bool { return res.Changes[i].At.Before(res.Changes[j].At) })
	for _, sig := range res.Opened {
		e.log.InfoContext(ctx, "signal opened", signalAttrs(sig)...)
	}
	for _, sig := range res.Closed {
		e.log.InfoContext(ctx, "signal closed", append(signalAttrs(sig), "end", sig.End.UTC(), "duration", sig.End.Sub(sig.Start))...)
	}
	return res
}

// endDetect ends a signal's span: its series, the signals that opened and closed, as events, and whether it failed.
func endDetect(span trace.Span, series int, r Result, err error) {
	if span.IsRecording() {
		span.SetAttributes(tracing.Series.Int(series))
		for _, sig := range r.Opened {
			span.AddEvent("signal opened", trace.WithAttributes(signalEventAttrs(sig)...))
		}
		for _, sig := range r.Closed {
			span.AddEvent("signal closed", trace.WithAttributes(append(signalEventAttrs(sig), attribute.String("detective.end", sig.End.UTC().Format(time.RFC3339)))...))
		}
		tracing.Fail(span, err)
	}
	span.End()
}

// signalEventAttrs are what a span event says about a signal.
func signalEventAttrs(sig Signal) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("detective.signal.id", sig.ID), attribute.String("detective.detector", sig.Detector),
		attribute.String("detective.entity", sig.Entity.String()), attribute.String("detective.start", sig.Start.UTC().Format(time.RFC3339)),
		attribute.Bool("detective.critical", sig.Critical), attribute.String("detective.summary", sig.Summary),
	}
	for k, v := range map[string]float64{"detective.value": sig.Value, "detective.baseline": sig.Baseline, "detective.score": sig.Score} {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			attrs = append(attrs, attribute.Float64(k, v))
		}
	}
	return attrs
}

// signalAttrs are what the log says about a signal.
func signalAttrs(sig Signal) []any {
	return []any{
		"signal", sig.ID, "detector", sig.Detector, "name", sig.Name, "entity", sig.Entity.String(), "labels", sig.Labels,
		"start", sig.Start.UTC(), "value", finite(sig.Value), "baseline", finite(sig.Baseline), "score", finite(sig.Score), "critical", sig.Critical,
		"summary", sig.Summary,
	}
}

// Active returns snapshots of the signals that haven't ended.
func (e *Engine) Active() []Signal {
	var out []Signal
	for _, w := range e.watches {
		for _, s := range w.series {
			for _, c := range s.conds {
				if c.active != nil {
					out = append(out, *c.active)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}

// KeepActive keeps open the signals restored from snapshots that keep says go on, and forgets the others, which
// open again as new while they hold. A signal open at an earlier run's stop goes on only within a candidate that
// went on with it: otherwise it would be open in no candidate, and never judged. It returns the signals kept.
func (e *Engine) KeepActive(keep func(Signal) bool) []Signal {
	var kept []Signal
	for _, w := range e.watches {
		for _, s := range w.series {
			for det, c := range s.conds {
				switch {
				case c.active == nil:
				case keep(*c.active):
					kept = append(kept, *c.active)
				default:
					c.active, c.run, c.quiet = nil, 0, 0
					if det == config.DetectorDeviation {
						// Its episode goes with it: a level it began, forgotten, wasn't reported.
						s.episode, s.lastDeviant = time.Time{}, time.Time{}
					}
				}
			}
		}
	}
	return kept
}

// Split returns the query of the metric signal named name with label added to its <by> labels, so each value of
// label gets its own series: what the signal's total is made of. ok is false for an unknown or log signal, and for
// one whose query doesn't group by <by>.
func (e *Engine) Split(name, label string) (string, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, w := range e.watches {
		if w.sig.Name != name || w.source != inventory.SourceMetrics {
			continue
		}
		if !groupsByEntity(w.template) || slices.Contains(w.by, label) {
			return "", false
		}
		return expand(w.template, append(slices.Clone(w.by), label), w.window), true
	}
	return "", false
}

// Boots is the query for when hosts started, and its labels that say which host each series is of.
type Boots struct {
	Query string
	// Hosts are the labels that may name a host, the first that does being the one to use: an entity's scope is a
	// host for some, and a whole cluster for others.
	Hosts []string
	// Shared are the labels that may say what several hosts have in common: the partition labels, such as a zone, and
	// the scope's, such as a cluster.
	Shared []string
}

// Boots returns the queries of the signals about when whole hosts started: those of the restart detector over a start
// time, on a scope.
func (e *Engine) Boots() []Boots {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var out []Boots
	for _, w := range e.watches {
		if w.source != inventory.SourceMetrics || w.sig.Require != "scope" || w.sig.Restart == config.RestartCounter ||
			!slices.Contains(w.sig.Detectors, config.DetectorRestart) || !groupsByEntity(w.template) {
			continue
		}
		scope := w.mapping.Levels[w.source].Scope
		b := Boots{Hosts: union(scope, hostLabels), Shared: union(w.partitions, scope)}
		b.Query = expand(w.template, union(w.by, w.partitions, hostLabels), w.window)
		out = append(out, b)
	}
	return out
}

// hostLabels name a host where the scope is wider than one, as service discovery and exporters label it.
var hostLabels = []string{"node", "instance"}

// union returns the values of lists in order, each once.
func union(lists ...[]string) []string {
	var out []string
	for _, v := range slices.Concat(lists...) {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// groupsByEntity reports whether a query has a <by> placeholder.
func groupsByEntity(q string) bool {
	return strings.Contains(q, "<by>") || strings.Contains(q, "{{by}}")
}

// watch is one signal's state: its series and their detectors.
type watch struct {
	sig    config.Signal
	set    Settings
	src    Source
	source string // the entity mapping's source: metrics or loki
	query  string
	// template, by and window are what query was expanded from, for Split.
	template string
	by       []string
	window   time.Duration
	// partitions are the mapping's partition labels, which aren't in by, for Boots.
	partitions []string
	// persist is how many evaluations in a row a condition must hold, or stop holding.
	persist int
	mapping inventory.Mapping
	series  map[string]*series
	histEnd time.Time
	log     *slog.Logger
	// versions holds the current value of the version label per series, keyed without that label.
	versions map[string]versionState
}

type versionState struct {
	value string
	at    time.Time
}

func newWatch(sig config.Signal, mapping inventory.Mapping, set Settings) *watch {
	source, q, window, partitions := inventory.SourceMetrics, sig.PromQL, set.Window, mapping.PartitionLabels
	if sig.LogQL != "" {
		source, q, window = inventory.SourceLoki, sig.LogQL, set.LogWindow
	}
	if sig.Levels != nil {
		mapping = inventory.Mapping{Levels: map[string]config.Levels{source: *sig.Levels}}
	}
	by := union(mapping.AllLabels(source), sig.Keep)
	// A rate window shows a moment's burst for the window's whole length. Persist is tuned with the metric window, so
	// a longer log window needs as many more evaluations, for log signals to need as long a real condition.
	persist := set.Persist
	if source == inventory.SourceLoki && usesWindow(q) && set.Interval > 0 {
		persist += max(0, int((set.LogWindow-set.Window)/set.Interval))
	}
	return &watch{
		log:        logging.Discard(),
		sig:        sig,
		set:        set,
		source:     source,
		query:      expand(q, by, window),
		template:   q,
		by:         by,
		window:     window,
		partitions: partitions,
		persist:    persist,
		mapping:    mapping,
		series:     map[string]*series{},
		versions:   map[string]versionState{},
	}
}

// perEntity combines a log signal's series that name the same entity. A stream's labels can include a volatile
// identifier, such as the container ID that Docker's journald driver writes as syslog_identifier; without this, a
// recreated container would start over as a new series with no history. Values at the same time are added, as
// volumes are; for a query that isn't a sum, the larger is kept.
func (w *watch) perEntity(ss []query.Series) []query.Series {
	if w.source != inventory.SourceLoki {
		return ss
	}
	add := strings.HasPrefix(strings.TrimSpace(w.query), "sum")
	type merged struct {
		labels map[string]string
		points map[time.Time]float64
	}
	byKey := map[string]*merged{}
	var keys []string
	for _, q := range ss {
		labels := entityLabels(w.mapping.Resolve(w.source, q.Labels))
		for _, k := range w.sig.Keep {
			if v := q.Labels[k]; v != "" {
				labels[k] = v
			}
		}
		key := seriesKey(labels)
		m := byKey[key]
		if m == nil {
			m = &merged{labels: labels, points: map[time.Time]float64{}}
			byKey[key] = m
			keys = append(keys, key)
		}
		for _, p := range q.Points {
			if v, ok := m.points[p.T]; ok && !add {
				m.points[p.T] = max(v, p.V)
			} else {
				m.points[p.T] += p.V
			}
		}
	}
	out := make([]query.Series, 0, len(keys))
	for _, key := range keys {
		m := byKey[key]
		s := query.Series{Labels: m.labels}
		for t, v := range m.points {
			s.Points = append(s.Points, query.Point{T: t, V: v})
		}
		sort.Slice(s.Points, func(i, j int) bool { return s.Points[i].T.Before(s.Points[j].T) })
		out = append(out, s)
	}
	return out
}

// entityLabels is the labels that name e. Log signals carry only these, so a stream's volatile labels, such as a
// container ID, don't make the same problem look new.
func entityLabels(e inventory.Entity) map[string]string {
	labels := map[string]string{}
	for _, r := range []inventory.Ref{e.Scope, e.Group, e.Workload} {
		if r.Label != "" {
			labels[r.Label] = r.Value
		}
	}
	return labels
}

// get returns the series for labels, creating it, or nil when the signal's require level drops it.
func (w *watch) get(labels map[string]string) *series {
	key := seriesKey(labels)
	if s, ok := w.series[key]; ok {
		return s
	}
	ent := w.mapping.Resolve(w.source, labels)
	switch w.sig.Require {
	case "scope":
		if ent.Scope.Label == "" {
			return nil
		}
	case "group":
		if ent.Group.Label == "" {
			return nil
		}
	case "workload":
		if ent.Workload.Label == "" {
			return nil
		}
	}
	s := &series{key: key, labels: labels, entity: ent, hist: newGrid(w.set.HistoryStep), conds: map[string]*cond{}}
	for _, d := range w.sig.Detectors {
		s.conds[d] = &cond{}
	}
	w.series[key] = s
	return s
}

func (w *watch) evaluate(ctx context.Context, src Source, first, last time.Time, res *Result) error {
	set := w.set
	retain := time.Duration(set.BaselineDays)*24*time.Hour + time.Hour

	// History for baselines, fetched once and then extended.
	histFrom := first.Add(-retain).Truncate(set.HistoryStep)
	if !w.histEnd.IsZero() {
		histFrom = w.histEnd.Add(set.HistoryStep)
	}
	histTo := last.Truncate(set.HistoryStep)
	if !histFrom.After(histTo) {
		started := time.Now()
		hctx := ctx
		if w.histEnd.IsZero() || histTo.Sub(histFrom) > time.Hour {
			hctx = tracing.Bulk(ctx) // the baselines' whole history, or a long gap in it after a restart
		}
		ss, err := src.Range(hctx, w.query, histFrom, histTo, set.HistoryStep)
		if err != nil {
			return fmt.Errorf("history: %w", err)
		}
		ss = w.perEntity(ss)
		initial := w.histEnd.IsZero()
		if initial {
			w.log.DebugContext(ctx, "baselines read", "series", len(ss), "from", histFrom.UTC(), "to", histTo.UTC(), "duration", time.Since(started))
		}
		for _, q := range ss {
			s := w.get(q.Labels)
			if s == nil {
				continue
			}
			for _, p := range q.Points {
				s.hist.set(p.T, p.V)
				if s.firstSeen.IsZero() || p.T.Before(s.firstSeen) {
					s.firstSeen = p.T
				}
				// The version in force when evaluation starts comes from history before it.
				if initial && w.sig.VersionLabel != "" && p.T.Before(first) {
					k := w.versionKey(s)
					if v := w.versions[k]; p.T.After(v.at) {
						w.versions[k] = versionState{value: s.labels[w.sig.VersionLabel], at: p.T}
					}
				}
			}
		}
		w.histEnd = histTo
	}

	// Values at each evaluation step.
	ss, err := src.Range(ctx, w.query, first, last, set.Interval)
	if err != nil {
		return err
	}
	ss = w.perEntity(ss)
	steps := int(last.Sub(first)/set.Interval) + 1
	values := map[*series][]float64{}
	for _, q := range ss {
		_, known := w.series[seriesKey(q.Labels)]
		s := w.get(q.Labels)
		if s == nil {
			continue
		}
		if !known {
			res.SeriesEvents = append(res.SeriesEvents, SeriesAppeared)
			w.log.DebugContext(ctx, "series appeared", "series", s.key, "entity", s.entity.String())
		}
		v := make([]float64, steps)
		for i := range v {
			v[i] = math.NaN()
		}
		for _, p := range q.Points {
			if i := int(p.T.Sub(first) / set.Interval); i >= 0 && i < steps {
				v[i] = p.V
			}
		}
		values[s] = v
	}
	ordered := make([]*series, 0, len(w.series))
	for _, s := range w.series {
		ordered = append(ordered, s)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].key < ordered[j].key })

	for i := range steps {
		t := first.Add(time.Duration(i) * set.Interval)
		for _, s := range ordered {
			x := math.NaN()
			if v, ok := values[s]; ok {
				x = v[i]
			}
			w.step(ctx, s, t, x, res)
		}
		if w.sig.VersionLabel != "" {
			w.trackVersions(t, i, ordered, values, res)
		}
	}

	// Forget what's out of the baseline window, and series that have been gone that long.
	for key, s := range w.series {
		s.hist.trim(last.Add(-retain))
		if s.hist.empty() && last.Sub(s.lastSeen) > retain && !s.active() {
			res.SeriesEvents = append(res.SeriesEvents, SeriesGone)
			w.log.DebugContext(ctx, "series gone", "series", s.key, "entity", s.entity.String(), "last_seen", s.lastSeen.UTC())
			delete(w.series, key)
		}
	}
	return nil
}

// ScrapeInterval estimates the metrics source's scrape interval at t from how many samples `up` has in ten
// minutes. It returns 0 when there's nothing to go on.
func ScrapeInterval(ctx context.Context, src Source, t time.Time) time.Duration {
	ss, err := src.Range(ctx, "quantile(0.5, count_over_time(up[10m]))", t, t, time.Minute)
	if err != nil || len(ss) == 0 || len(ss[0].Points) == 0 || ss[0].Points[0].V < 1 {
		return 0
	}
	return time.Duration(float64(10*time.Minute) / ss[0].Points[0].V).Round(time.Second)
}
