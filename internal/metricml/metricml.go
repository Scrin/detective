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
	"slices"
	"strings"
	"time"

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
}

// DefaultConfig returns Netdata's parameters, with the level check and hysteresis Vigil found it needs.
func DefaultConfig() Config {
	return Config{
		Models: 18, TrainWindow: 6 * time.Hour, TrainEvery: 3 * time.Hour,
		MinTrainVectors: 60, MaxTrainVectors: 1440, MaxIterations: 1000,
		BitThreshold: 0.99, MinModels: 1,
		LevelMargin: 0.5, LevelRelFloor: 0.02, LevelCountK: 2, LevelMinSpan: 24 * time.Hour,
		Hits: 3, Of: 4,
		RebaselineAfter: 24 * time.Hour,
	}
}

// Detector holds the models of every series it was given.
type Detector struct {
	cfg     Config
	mapping inventory.Mapping
	types   map[string]string
	series  map[string]*series
	// countFrom is when SeriesStats start counting, so a replay can leave out its warm-up.
	countFrom time.Time
	trainings struct{ trained, keptOld, tooFew, absorbed int }
	skipped   int
}

// New returns a detector. types are the metric families' types from the metrics store's metadata (counter, gauge,
// histogram, summary), by family name; nil types the series by their names alone.
func New(cfg Config, mapping inventory.Mapping, types map[string]string) *Detector {
	return &Detector{cfg: cfg, mapping: mapping, types: types, series: map[string]*series{}}
}

// CountFrom makes the series' stats count only samples from t on.
func (d *Detector) CountFrom(t time.Time) { d.countFrom = t }

// Ingest takes a batch of raw series, each with its points in time order and later than any the detector was given
// before for it. A histogram's or summary's _sum and _count become one mean series when both are in the batch; one
// without its other half is taken as a counter.
func (d *Detector) Ingest(batch []query.Series) {
	type halves struct{ sum, count *query.Series }
	pairs := map[string]*halves{}
	var pairOrder []string
	for i := range batch {
		raw := &batch[i]
		name := raw.Labels["__name__"]
		ty := classify(name, d.types)
		if ty.skip {
			d.skipped++
			continue
		}
		if ty.part == whole {
			d.feed(raw.Labels, ty.family, ty.kind, raw.Points, nil)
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
			d.feed(h.sum.Labels, family, KindMean, h.sum.Points, h.count.Points)
		case h.sum != nil:
			d.feed(h.sum.Labels, h.sum.Labels["__name__"], KindRate, h.sum.Points, nil)
		default:
			d.feed(h.count.Labels, h.count.Labels["__name__"], KindRate, h.count.Points, nil)
		}
	}
}

// feed gives one series its points; counts, when set, are a mean's counts at the same times as the sums.
func (d *Detector) feed(raw map[string]string, family string, kind Kind, points, counts []query.Point) {
	key := labelKey(raw, family)
	s := d.series[key]
	if s == nil {
		labels := maps.Clone(raw)
		labels["__name__"] = family
		h := fnv.New64a()
		_, _ = h.Write([]byte(key))
		s = &series{
			key: key, family: family, labels: labels, kind: kind, seed: h.Sum64(),
			entity: d.mapping.Resolve(inventory.SourceMetrics, labels),
		}
		s.group = s.entity.String() + "\x00" + family
		if len(points) > 0 {
			s.first = points[0].T
		}
		d.series[key] = s
	}
	if counts == nil {
		for _, p := range points {
			s.observe(d, p.T, p.V, 0)
		}
		return
	}
	j := 0
	for _, p := range points {
		for j < len(counts) && counts[j].T.Before(p.T) {
			j++
		}
		if j < len(counts) && counts[j].T.Equal(p.T) {
			s.observe(d, p.T, p.V, counts[j].V)
		}
	}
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
	Kind   Kind              `json:"-"`
	X      float64           `json:"x"`
	KMeans bool              `json:"kmeans"`
	Level  bool              `json:"level"`
	// Ratio is the larger of its k-means and level ratios: 1 is at the bar.
	Ratio float64   `json:"ratio"`
	Since time.Time `json:"since"`
	// Lo and Hi are the newest model's range under the rule: its usual values.
	Lo, Hi float64
	// Established is how long the series has been seen; Constant, whether its last window never changed.
	Established time.Duration `json:"-"`
	Constant    bool          `json:"constant"`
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
}

// Groups returns each entity's metric families as they stand at t under rule, by entity and family.
func (d *Detector) Groups(t time.Time, rule Rule) []Group {
	byKey := map[string]*Group{}
	for _, s := range d.series {
		if !s.fresh(t) {
			continue
		}
		g := byKey[s.group]
		if g == nil {
			g = &Group{Entity: s.entity, Family: s.family, Kind: s.kind}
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
	out := make([]Group, 0, len(byKey))
	for _, g := range byKey {
		slices.SortFunc(g.Anomalous, func(a, b SeriesView) int { return cmp.Or(cmp.Compare(b.Ratio, a.Ratio), cmp.Compare(a.Key, b.Key)) })
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b Group) int {
		return cmp.Or(cmp.Compare(a.Entity.String(), b.Entity.String()), cmp.Compare(a.Family, b.Family))
	})
	return out
}

func (s *series) view(t time.Time, rule Rule) SeriesView {
	r, h := s.under(rule)
	v := SeriesView{
		Key: s.key, Labels: s.labels, Kind: s.kind, X: s.last.x, KMeans: r.kmeans, Level: r.level,
		Ratio: max(r.kmRatio, r.lvRatio), Since: h.since, Established: t.Sub(s.first), Constant: s.constant,
	}
	if n := len(s.models); n > 0 {
		m := s.models[n-1]
		v.Lo, v.Hi = m.Lo, m.Hi
		if rule == RuleP99 {
			v.Lo, v.Hi = m.PLo, m.PHi
		}
	}
	return v
}

// Totals are what the detector has done.
type Totals struct {
	Series   int `json:"series"`
	Skipped  int `json:"skipped"`
	Trained  int `json:"trained"`
	KeptOld  int `json:"kept_old"`
	TooFew   int `json:"too_few"`
	Absorbed int `json:"absorbed"`
	Models   int `json:"models"`
}

// Totals counts the series and models, and the trainings so far.
func (d *Detector) Totals() Totals {
	t := Totals{
		Series: len(d.series), Skipped: d.skipped, Trained: d.trainings.trained, KeptOld: d.trainings.keptOld,
		TooFew: d.trainings.tooFew, Absorbed: d.trainings.absorbed,
	}
	for _, s := range d.series {
		t.Models += len(s.models)
	}
	return t
}

// SeriesReport is one series' kind and stats, for a replay's report.
type SeriesReport struct {
	Labels   map[string]string `json:"labels"`
	Family   string            `json:"family"`
	Kind     string            `json:"kind"`
	Models   int               `json:"models"`
	Constant bool              `json:"constant"`
	Absorbed int               `json:"absorbed"`
	SeriesStats
}

// Series reports every series, in key order.
func (d *Detector) Series() []SeriesReport {
	out := make([]SeriesReport, 0, len(d.series))
	for _, s := range d.series {
		out = append(out, SeriesReport{
			Labels: s.labels, Family: s.family, Kind: s.kind.String(), Models: len(s.models), Constant: s.constant,
			Absorbed: s.absorbed, SeriesStats: s.stats,
		})
	}
	slices.SortFunc(out, func(a, b SeriesReport) int {
		return cmp.Compare(labelKey(a.Labels, a.Labels["__name__"]), labelKey(b.Labels, b.Labels["__name__"]))
	})
	return out
}
