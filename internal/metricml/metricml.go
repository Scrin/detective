// Package metricml learns models of every metric series it's given and reports the series that stop behaving as
// they have lately. It follows Netdata's published design: each sample becomes a vector of smoothed differences and
// their lags; each series keeps a ring of small k-means models, each fitted on a window of its values; a sample is
// anomalous when every model finds it unusual. Two additions: a level check for sustained shifts, which differences
// stop showing after a few minutes, and training that leaves out the spans a series was anomalous in, so an outage
// isn't learned as normal. Anomalous series roll up, per entity and metric family, into signals (rollup.go).
//
// The package is pure: time comes with the samples, and it reports through its results, never Prometheus.
package metricml

import (
	"cmp"
	"hash/fnv"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unique"

	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// Config is how the models learn and when a series counts as anomalous. The defaults are Netdata's.
type Config struct {
	// Models is how many models a series keeps; TrainWindow, the values each is trained on; TrainEvery, how often a
	// series gets a new one. 18 models trained every 3 hours remember about two days.
	Models      int
	TrainWindow time.Duration
	TrainEvery  time.Duration
	// MinTrainVectors is the fewest feature vectors a model is trained on, MaxTrainVectors the most (a longer
	// window is thinned evenly), and MaxIterations the most rounds of k-means.
	MinTrainVectors int
	MaxTrainVectors int
	MaxIterations   int
	// BitThreshold is the score every model must give a sample for its k-means bit, under Netdata's rule: 0.99 is
	// nearly as far from the centres as the farthest vector the model was trained on (not the farthest 1%).
	BitThreshold float64
	// MinModels is how many models a series needs before it's scored.
	MinModels int
	// The level check: a value outside every model's range, widened by LevelMargin of its width (at least
	// LevelRelFloor of its level, and for whole numbers LevelCountK square roots of it), once the models cover
	// LevelMinSpan, a daily cycle.
	LevelMargin   float64
	LevelRelFloor float64
	LevelCountK   float64
	LevelMinSpan  time.Duration
	// Hits of the last Of bits, the newest among them, make a series anomalous: one-sample blips don't.
	Hits int
	Of   int
	// RebaselineAfter is how long a series may be too anomalous to train before its new normal is learned.
	RebaselineAfter time.Duration
	// FreshAge is the age under which a timestamp reads as just taken, an age of 0: under two steps, an age says
	// when within its step the timestamp was taken, such as a clock read at each scrape, which moves with the scrape's
	// phase, not how stale it is. Ages from it on are modelled as they are.
	FreshAge time.Duration
	// MaskFrom is how many models a series needs before its training leaves out the spans they found anomalous.
	// Until then those spans are mostly what its few models haven't seen yet, not incidents: a lone first model
	// trained on a quiet hour calls everything after it unusual, and leaving that out would keep it alone for a day.
	MaskFrom int
	// Workers is how many goroutines feed, score and train the series at once, each with its own share of them;
	// 0 is one per CPU.
	Workers int
	// Trimmed scores the trimmed rule beside Netdata's, for replays that compare them; live, Netdata's rule alone.
	Trimmed bool
}

// DefaultConfig returns Netdata's parameters, with the level check and hysteresis Vigil found it needs.
func DefaultConfig() Config {
	return Config{
		Models: 18, TrainWindow: 6 * time.Hour, TrainEvery: 3 * time.Hour,
		MinTrainVectors: 60, MaxTrainVectors: 1440, MaxIterations: 1000,
		BitThreshold: 0.99, MinModels: 1,
		LevelMargin: 0.5, LevelRelFloor: 0.02, LevelCountK: 2, LevelMinSpan: 24 * time.Hour,
		Hits: 3, Of: 4,
		RebaselineAfter: 24 * time.Hour, MaskFrom: 3, FreshAge: 2 * time.Minute,
	}
}

// Detector holds the models of every series it was given. The series are split into shards, one per worker, by
// entity and family, so the series of one group are in one shard: the shards feed, score, train and group their
// series at once, and their groups need no merging.
type Detector struct {
	cfg     Config
	mapping inventory.Mapping
	types   map[string]string
	series  map[string]*series
	shards  [][]*series
	// generation counts the changes to the series, those made and those let go, so the wall's layouts are laid out
	// again only when there are new ones;
	// walls are each display's layout, as of a generation, with its autopilot, which picks the jury's series when
	// nobody pinned one; wallUses counts the times a layout was asked for, and labels are what the wall can be
	// grouped by, as of labelsAt: all under wallMu.
	generation int
	wallMu     sync.Mutex
	walls      map[string]*wallOrder
	wallUses   uint64
	labels     []WallValue
	labelsAt   int
	// recordNew has lookup record in made the series it makes, for a backfill (Live.TakeNew).
	recordNew bool
	made      []*series
	// countFrom is when SeriesStats start counting, so a replay can leave out its warm-up.
	countFrom time.Time
	// feeds counts the feeds, each series' fed the one that last gave it a sample.
	feeds   uint32
	skipped int
	// gone is what the series let go of counted (Forget), so the totals don't fall; goneEnded, the spans they ended
	// since the last checkpoint; forgotten, their keys, for their saved states to be deleted.
	gone      Totals
	goneEnded []Ended
	forgotten []string
	// clocks are how long each source has been sending, by its HA cluster's value of clusterLabel, or "" for every
	// series without one: a series' silence counts on its source's clock; all is the clock of all the data, a
	// source's quiet counts on it.
	clusterLabel string
	clocks       map[string]*dataClock
	all          dataClock
	// onSeries, when set, is told the labels of each series made or restored.
	onSeries func(labels map[string]string)
}

// New returns a detector. types are the metric families' types from the metrics store's metadata (counter, gauge,
// histogram, summary), by family name; nil types the series by their names alone.
func New(cfg Config, mapping inventory.Mapping, types map[string]string) *Detector {
	workers := cfg.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	return &Detector{
		cfg: cfg, mapping: mapping, types: types, series: map[string]*series{}, shards: make([][]*series, workers), clocks: map[string]*dataClock{},
	}
}

// CountFrom makes the series' stats count only samples from t on.
func (d *Detector) CountFrom(t time.Time) { d.countFrom = t }

// each runs f for every shard, at once when there are several.
func (d *Detector) each(f func(shard int)) {
	if len(d.shards) == 1 {
		f(0)
		return
	}
	var wg sync.WaitGroup
	for i := range d.shards {
		wg.Go(func() { f(i) })
	}
	wg.Wait()
}

// Ingest takes a batch of raw series, each with its points in time order and later than any the detector was given
// before for it. A histogram's or summary's _sum and _count become one mean series when both are in the batch; one
// without its other half is taken as a counter.
func (d *Detector) Ingest(batch []query.Series) {
	d.feedUntil(d.prepare(batch), forever)
}

// forever is later than any sample.
var forever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// feed is one modelled series' points from a batch, its source's data clock, and how far it's been fed.
type feed struct {
	s      *series
	clock  *dataClock
	points []query.Point
	// counts are a mean's counts, at the same times as its sums; nil for any other kind.
	counts   []query.Point
	next, nc int
}

// until feeds the points up to and including t.
func (f *feed) until(d *Detector, t time.Time) {
	if f.next < len(f.points) && !f.points[f.next].T.After(t) {
		f.s.fed = d.feeds
		f.s.activeAt = seconds(f.clock.active)
	}
	for f.next < len(f.points) && !f.points[f.next].T.After(t) {
		p := f.points[f.next]
		f.next++
		if f.counts == nil {
			f.s.observe(d, p.T, p.V, 0)
			continue
		}
		for f.nc < len(f.counts) && f.counts[f.nc].T.Before(p.T) {
			f.nc++
		}
		if f.nc < len(f.counts) && f.counts[f.nc].T.Equal(p.T) {
			f.s.observe(d, p.T, p.V, f.counts[f.nc].V)
		}
	}
}

// feedUntil feeds a prepared batch's points up to and including t, each shard at once.
func (d *Detector) feedUntil(feeds [][]*feed, t time.Time) {
	d.feeds++
	d.each(func(i int) {
		for _, f := range feeds[i] {
			f.until(d, t)
		}
	})
}

// prepare types a batch's series, pairs means' halves, and finds or makes the modelled series each feeds, by shard.
// It's the serial part of ingesting; a replay prepares each chunk once and feeds it a step at a time.
func (d *Detector) prepare(batch []query.Series) [][]*feed {
	feeds := make([][]*feed, len(d.shards))
	add := func(raw map[string]string, family string, kind Kind, points, counts []query.Point) {
		s := d.lookup(raw, family, kind, points)
		feeds[s.shard] = append(feeds[s.shard], &feed{s: s, clock: d.clockOf(raw), points: points, counts: counts})
	}
	type halves struct{ sum, count *query.Series }
	pairs := map[string]*halves{}
	var pairOrder []string
	for i := range batch {
		raw := &batch[i]
		if n := len(raw.Points); n > 0 {
			d.heard(raw.Labels, instantOf(raw.Points[n-1].T))
		}
		name := raw.Labels["__name__"]
		ty := classify(name, d.types)
		if ty.skip {
			d.skipped++
			continue
		}
		if ty.part == whole {
			add(raw.Labels, ty.family, ty.kind, raw.Points, nil)
			continue
		}
		key := ty.family + "{" + labelKey(raw.Labels, "") + "}"
		h := pairs[key]
		if h == nil {
			h = &halves{}
			pairs[key] = h
			pairOrder = append(pairOrder, key)
		}
		if ty.part == partSum {
			h.sum = raw
		} else {
			h.count = raw
		}
	}
	for _, key := range pairOrder {
		h := pairs[key]
		switch {
		case h.sum != nil && h.count != nil:
			family := strings.TrimSuffix(h.sum.Labels["__name__"], "_sum")
			add(h.sum.Labels, family, KindMean, h.sum.Points, h.count.Points)
		case h.sum != nil:
			add(h.sum.Labels, h.sum.Labels["__name__"], KindRate, h.sum.Points, nil)
		default:
			add(h.count.Labels, h.count.Labels["__name__"], KindRate, h.count.Points, nil)
		}
	}
	return feeds
}

// lookup finds the modelled series of family with raw's labels, or makes it, in the shard of its entity and family.
func (d *Detector) lookup(raw map[string]string, family string, kind Kind, points []query.Point) *series {
	key := labelKey(raw, family)
	if s := d.series[key]; s != nil {
		return s
	}
	m := maps.Clone(raw)
	m["__name__"] = family
	name := unique.Make(family)
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	s := &series{key: key, family: name.Value(), labels: makeLabels(m, name), kind: kind, seed: h.Sum64()}
	d.place(s, m)
	if len(points) > 0 {
		s.first = instantOf(points[0].T)
	}
	d.series[key] = s
	d.shards[s.shard] = append(d.shards[s.shard], s)
	d.generation++
	if d.recordNew {
		d.made = append(d.made, s)
	}
	return s
}

// place resolves s's entity from its labels m, and puts it in the shard of its entity and family; and starts its
// silence on its source's data clock.
func (d *Detector) place(s *series, m map[string]string) {
	if d.onSeries != nil {
		d.onSeries(m)
	}
	s.activeAt = seconds(d.clockOf(m).active)
	e := d.mapping.Resolve(inventory.SourceMetrics, m)
	s.entity = unique.Make(e)
	s.group = unique.Make(e.String() + "\x00" + s.family)
	h := fnv.New64a()
	_, _ = h.Write([]byte(s.group.Value()))
	s.shard = int(h.Sum64() % uint64(len(d.shards))) //nolint:gosec // the remainder is below the shard count
}

// labelKey renders labels in a stable order, with name as the metric's name in place of their own.
func labelKey(labels map[string]string, name string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "__name__" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString(name)
	for _, k := range keys {
		b.WriteString(",")
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(labels[k])
	}
	return b.String()
}

// SeriesView is one series as a group shows it.
type SeriesView struct {
	Key    string            `json:"key"`
	Labels map[string]string `json:"labels"`
	// Name is the labels that tell it from the other series of its family on its entity.
	Name   []NameLabel `json:"name,omitempty"`
	Kind   Kind        `json:"-"`
	X      float64     `json:"x"`
	KMeans bool        `json:"kmeans"`
	Level  bool        `json:"level"`
	// Ratio is the larger of its k-means and level ratios: 1 is at the bar.
	Ratio float64   `json:"ratio"`
	Since time.Time `json:"since"`
	// Lo and Hi are the newest model's range under the rule: its usual values.
	Lo, Hi float64
	// Established is how long the series has been seen; Constant, whether its last window never changed.
	Established time.Duration `json:"-"`
	Constant    bool          `json:"constant"`
	// src is the series, for its newest values when a signal's notes are made.
	src *series
}

// Group is one entity's series of one metric family at an instant.
type Group struct {
	Entity inventory.Entity
	Family string
	Kind   Kind
	// Series counts those with a recent sample, Scored those with models, and Anomalous those anomalous now, which
	// are listed worst first.
	Series    int
	Scored    int
	Anomalous []SeriesView
	// key orders groups by entity, then family.
	key string
}

// Groups returns each entity's metric families as they stand at t under rule, by entity and family.
func (d *Detector) Groups(t time.Time, rule Rule) []Group { return d.groupsUnder(t, rule)[0] }

// groupsUnder returns the groups under each of rules, in one pass over the shards at once.
func (d *Detector) groupsUnder(t time.Time, rules ...Rule) [][]Group {
	parts := make([][][]Group, len(d.shards))
	d.each(func(i int) {
		parts[i] = make([][]Group, len(rules))
		for r, rule := range rules {
			parts[i][r] = groupsOf(d.shards[i], t, rule)
		}
	})
	out := make([][]Group, len(rules))
	for r := range rules {
		for _, p := range parts {
			out[r] = append(out[r], p[r]...)
		}
		slices.SortFunc(out[r], func(a, b Group) int { return strings.Compare(a.key, b.key) })
	}
	return out
}

// groupsOf groups one shard's series, all of whose groups are in it.
func groupsOf(series []*series, t time.Time, rule Rule) []Group {
	byKey := map[unique.Handle[string]]*Group{}
	for _, s := range series {
		if !s.fresh(t) {
			continue
		}
		g := byKey[s.group]
		if g == nil {
			g = &Group{Entity: s.entity.Value(), Family: s.family, Kind: s.kind, key: s.group.Value()}
			byKey[s.group] = g
		}
		g.Series++
		if !s.last.scored {
			continue
		}
		g.Scored++
		if _, h := s.under(rule); h.anomalous {
			g.Anomalous = append(g.Anomalous, s.view(t, rule))
		}
	}
	nameAnomalous(series, byKey)
	out := make([]Group, 0, len(byKey))
	for _, g := range byKey {
		slices.SortFunc(g.Anomalous, func(a, b SeriesView) int { return cmp.Or(cmp.Compare(b.Ratio, a.Ratio), cmp.Compare(a.Key, b.Key)) })
		out = append(out, *g)
	}
	return out
}

// nameAnomalous gives each anomalous series in groups its name labels, among the series of its group in shard: one
// more pass over it for the groups with any, which are few.
func nameAnomalous(shard []*series, groups map[unique.Handle[string]]*Group) {
	var members map[unique.Handle[string]][]*series
	for k, g := range groups {
		if len(g.Anomalous) > 0 {
			if members == nil {
				members = map[unique.Handle[string]][]*series{}
			}
			members[k] = nil
		}
	}
	if members == nil {
		return
	}
	for _, s := range shard {
		if m, ok := members[s.group]; ok {
			members[s.group] = append(m, s)
		}
	}
	for k, g := range groups {
		for i := range g.Anomalous {
			if src := g.Anomalous[i].src; src != nil {
				g.Anomalous[i].Name = nameAmong(src, members[k])
			}
		}
	}
}

func (s *series) view(t time.Time, rule Rule) SeriesView {
	r, h := s.under(rule)
	v := SeriesView{
		Key: s.key, Labels: s.labels.asMap(), Kind: s.kind, X: s.last.x, KMeans: r.kmeans, Level: r.level,
		Ratio: max(r.kmRatio, r.lvRatio), Since: h.since.asTime(), Established: time.Duration(instantOf(t) - s.first), Constant: s.constant, src: s,
	}
	if n := len(s.models); n > 0 {
		m := &s.models[n-1]
		v.Lo, v.Hi = m.Lo, m.Hi
		if rule == RuleTrimmed {
			v.Lo, v.Hi = m.trimRange()
		}
	}
	return v
}

// Totals are what the detector has done.
type Totals struct {
	Series  int `json:"series"`
	Skipped int `json:"skipped"`
	// Scored, KMeans and Level count the samples scored and their bits under Netdata's rule, from CountFrom on;
	// Anomalous, the series anomalous now.
	Scored    int `json:"scored"`
	KMeans    int `json:"kmeans"`
	Level     int `json:"level"`
	Anomalous int `json:"anomalous"`
	// Lit counts the series whose newest sample set a bit.
	Lit int `json:"lit"`
	// Retyped counts the gauges modelled as counters' rates, since they only rose; Reverted, those of them that later
	// fell as gauges do, and are gauges again.
	Retyped  int `json:"retyped"`
	Reverted int `json:"reverted"`
	Trained  int `json:"trained"`
	KeptOld  int `json:"kept_old"`
	TooFew   int `json:"too_few"`
	Absorbed int `json:"absorbed"`
	Models   int `json:"models"`
}

// Totals counts the series and models, and the trainings so far, those of the series let go included.
func (d *Detector) Totals() Totals {
	t := d.gone
	t.Series, t.Skipped = len(d.series), d.skipped
	for _, s := range d.series {
		t.count(s)
		t.Models += len(s.models)
		if s.state.anomalous {
			t.Anomalous++
		}
		if s.last.kmeans || s.last.level {
			t.Lit++
		}
	}
	return t
}

// count adds what s counted so far: its trainings, its samples scored and their bits, and whether it was retyped.
func (t *Totals) count(s *series) {
	t.Trained += s.trainings.trained
	t.KeptOld += s.trainings.keptOld
	t.TooFew += s.trainings.tooFew
	t.Absorbed += s.absorbed
	t.Scored += s.stats.Scored
	t.KMeans += s.stats.KMeans
	t.Level += s.stats.Level
	if s.retyped {
		t.Retyped++
	}
	if s.reverted {
		t.Reverted++
	}
}

// SeriesReport is one series' kind and stats, for a replay's report.
type SeriesReport struct {
	Labels   map[string]string `json:"labels"`
	Family   string            `json:"family"`
	Kind     string            `json:"kind"`
	Models   int               `json:"models"`
	Constant bool              `json:"constant"`
	Absorbed int               `json:"absorbed"`
	Retyped  bool              `json:"retyped"`
	Reverted bool              `json:"reverted"`
	SeriesStats
}

// Series reports every series, in key order.
func (d *Detector) Series() []SeriesReport {
	out := make([]SeriesReport, 0, len(d.series))
	for _, s := range d.series {
		out = append(out, SeriesReport{
			Labels: s.labels.asMap(), Family: s.family, Kind: s.kind.String(), Models: len(s.models), Constant: s.constant,
			Absorbed: s.absorbed, Retyped: s.retyped, Reverted: s.reverted, SeriesStats: s.stats,
		})
	}
	slices.SortFunc(out, func(a, b SeriesReport) int {
		return cmp.Compare(labelKey(a.Labels, a.Labels["__name__"]), labelKey(b.Labels, b.Labels["__name__"]))
	})
	return out
}
