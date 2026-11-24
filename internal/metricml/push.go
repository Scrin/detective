package metricml

import (
	"maps"
	"slices"
	"time"

	"github.com/Scrin/detective/internal/metricml/remotewrite"
	"github.com/Scrin/detective/internal/query"
)

// What a push did with each sample.
const (
	PushAccepted     = "accepted"      // taken in, for the models
	PushDuplicate    = "duplicate"     // a step's sample again, or a second in one step
	PushOutOfOrder   = "out_of_order"  // older than a sample already taken
	PushStale        = "stale_marker"  // Prometheus marking the series gone
	PushOtherReplica = "other_replica" // from an HA replica not elected
	PushNotSelected  = "not_selected"  // a series no selector matches
	PushOverCap      = "over_cap"      // a new series over max_series
	PushUnsupported  = "unsupported"   // native histograms and exemplars
	PushUnpaired     = "unpaired"      // a _sum or _count whose other half of the step didn't come
)

// PushResults are every push result, for counters to start at 0.
var PushResults = []string{PushAccepted, PushDuplicate, PushOutOfOrder, PushStale, PushOtherReplica, PushNotSelected, PushOverCap, PushUnsupported, PushUnpaired}

// PushOptions are how pushed series are taken: the selectors one must match; the labels telling HA replicas apart,
// so only one replica of each cluster is taken, the replica label left out of a series' identity, as the metrics
// store's HA deduplication does; and how many series at most.
type PushOptions struct {
	Selectors                  []Selector
	ClusterLabel, ReplicaLabel string
	MaxSeries                  int
	// Failover is how long an elected replica may be silent before another takes over; 0 is 90 s. It must be longer
	// than a replica's longest silence between requests, or the replicas take turns, and a counter's rate jumps at
	// each turn, as they scrape at different moments.
	Failover time.Duration
}

// PushCounts are what one push, or the halves it let go, did: samples by result, and replicas elected over another.
type PushCounts struct {
	Samples   map[string]int
	Failovers int
}

func (c *PushCounts) add(result string, n int) {
	if n == 0 {
		return
	}
	if c.Samples == nil {
		c.Samples = map[string]int{}
	}
	c.Samples[result] += n
}

// pusher turns remote_write requests into batches for the models: each sample dated to the step at or after it, as a
// range query reads it, so pushed values line up with those the warm start read; one replica of each cluster; the
// selected series only, at most MaxSeries; each series' steps in order; and a histogram's or summary's _sum and _count
// of a step put together, as the models' mean needs both and Prometheus sends them on different shards.
type pusher struct {
	o     PushOptions
	step  time.Duration
	types map[string]string
	// elected is each cluster's replica and when it was last heard.
	elected map[string]*replica
	// last is each series' newest step taken, by identity; series silent past forget are forgotten.
	last map[string]time.Time
	// halves are the _sum and _count samples waiting for the other half of their step, by mean and step; paired, the
	// means both halves of which have come, whose lone halves are dropped rather than taken as counters.
	halves map[halfKey]*half
	paired map[string]bool
	swept  time.Time
}

type replica struct {
	name string
	seen time.Time
}

type halfKey struct {
	mean string
	t    time.Time
}

type half struct {
	sum, count *query.Series
	came       time.Time
}

// forget is how long a series may be silent before the pusher forgets it, freeing its place under MaxSeries.
const forget = 15 * time.Minute

func newPusher(o PushOptions, step time.Duration, types map[string]string) *pusher {
	if o.Failover <= 0 {
		o.Failover = 90 * time.Second
	}
	return &pusher{
		o: o, step: step, types: types, elected: map[string]*replica{}, last: map[string]time.Time{},
		halves: map[halfKey]*half{}, paired: map[string]bool{},
	}
}

// take reads a request that came at now into a batch for the models, each series' points in time order.
func (p *pusher) take(now time.Time, req remotewrite.Request) ([]query.Series, PushCounts) {
	var c PushCounts
	var batch []query.Series
	for _, rs := range req.Series {
		c.add(PushUnsupported, rs.Histograms+rs.Exemplars)
		if len(rs.Samples) == 0 {
			continue
		}
		labels := make(map[string]string, len(rs.Labels))
		for _, l := range rs.Labels {
			labels[l.Name] = l.Value
		}
		if !p.fromElected(now, labels, &c) {
			c.add(PushOtherReplica, len(rs.Samples))
			continue
		}
		if p.o.ReplicaLabel != "" {
			delete(labels, p.o.ReplicaLabel)
		}
		if !p.selected(labels) {
			c.add(PushNotSelected, len(rs.Samples))
			continue
		}
		key := labelKey(labels, labels["__name__"])
		last, known := p.last[key]
		if !known && p.o.MaxSeries > 0 && len(p.last) >= p.o.MaxSeries {
			c.add(PushOverCap, len(rs.Samples))
			continue
		}
		var points []query.Point
		for _, s := range rs.Samples {
			if remotewrite.IsStale(s.Value) {
				c.add(PushStale, 1)
				continue
			}
			t := onStep(time.UnixMilli(s.Timestamp), p.step)
			switch {
			case known && t.Equal(last):
				c.add(PushDuplicate, 1)
				continue
			case known && t.Before(last):
				c.add(PushOutOfOrder, 1)
				continue
			}
			points = append(points, query.Point{T: t, V: s.Value})
			last, known = t, true
			c.add(PushAccepted, 1)
		}
		if !known {
			continue
		}
		p.last[key] = last
		if len(points) == 0 {
			continue
		}
		raw := query.Series{Labels: labels, Points: points}
		ty := classify(labels["__name__"], p.types)
		if ty.skip || ty.part == whole {
			batch = append(batch, raw)
			continue
		}
		batch = append(batch, p.pair(now, raw, ty)...)
	}
	batch = append(batch, p.letGo(now, &c)...)
	p.sweep(now)
	return merge(batch), c
}

// merge makes a batch one series an identity, its points in time order, as the models' batches are: a request may
// carry several steps of a series, and a mean's halves come step by step.
func merge(batch []query.Series) []query.Series {
	at := map[string]int{}
	var out []query.Series
	for _, s := range batch {
		k := labelKey(s.Labels, s.Labels["__name__"])
		i, ok := at[k]
		if !ok {
			at[k] = len(out)
			out = append(out, query.Series{Labels: s.Labels, Points: slices.Clone(s.Points)})
			continue
		}
		out[i].Points = append(out[i].Points, s.Points...)
	}
	for i := range out {
		slices.SortStableFunc(out[i].Points, func(a, b query.Point) int { return a.T.Compare(b.T) })
		out[i].Points = slices.CompactFunc(out[i].Points, func(a, b query.Point) bool { return a.T.Equal(b.T) })
	}
	return out
}

// fromElected reports whether labels come from their cluster's elected replica, electing one when the cluster has
// none, or its replica has been silent past the failover.
func (p *pusher) fromElected(now time.Time, labels map[string]string, c *PushCounts) bool {
	if p.o.ReplicaLabel == "" {
		return true
	}
	name, ok := labels[p.o.ReplicaLabel]
	if !ok {
		return true
	}
	cluster := labels[p.o.ClusterLabel]
	r := p.elected[cluster]
	switch {
	case r == nil:
		p.elected[cluster] = &replica{name: name, seen: now}
		return true
	case r.name == name:
		r.seen = now
		return true
	case now.Sub(r.seen) > p.o.Failover:
		r.name, r.seen = name, now
		c.Failovers++
		return true
	}
	return false
}

func (p *pusher) selected(labels map[string]string) bool {
	for _, s := range p.o.Selectors {
		if s.Matches(labels) {
			return true
		}
	}
	return len(p.o.Selectors) == 0
}

// pair holds a _sum's or _count's points until the other half of each step comes, and returns the steps both have.
func (p *pusher) pair(now time.Time, raw query.Series, ty typing) []query.Series {
	mean := ty.family + "{" + labelKey(raw.Labels, "") + "}"
	var out []query.Series
	for _, pt := range raw.Points {
		k := halfKey{mean, pt.T}
		h := p.halves[k]
		if h == nil {
			h = &half{came: now}
			p.halves[k] = h
		}
		one := &query.Series{Labels: raw.Labels, Points: []query.Point{pt}}
		if ty.part == partSum {
			h.sum = one
		} else {
			h.count = one
		}
		if h.sum != nil && h.count != nil {
			out = append(out, *h.sum, *h.count)
			delete(p.halves, k)
			p.paired[mean] = true
		}
	}
	return out
}

// letGo returns the halves that waited two steps for the other: those of a mean that has never had both, as counters,
// as the models take a lone half; the others, dropped and counted.
func (p *pusher) letGo(now time.Time, c *PushCounts) []query.Series {
	var out []query.Series
	for _, k := range slices.SortedFunc(maps.Keys(p.halves), func(a, b halfKey) int { return a.t.Compare(b.t) }) {
		h := p.halves[k]
		if now.Sub(h.came) < 2*p.step {
			continue
		}
		delete(p.halves, k)
		lone := h.sum
		if lone == nil {
			lone = h.count
		}
		if p.paired[k.mean] {
			c.add(PushUnpaired, 1)
			continue
		}
		out = append(out, *lone)
	}
	return out
}

// sweep forgets, once a minute, the series silent for forget and the clusters' replicas silent as long.
func (p *pusher) sweep(now time.Time) {
	if now.Sub(p.swept) < time.Minute {
		return
	}
	p.swept = now
	for k, t := range p.last {
		if now.Sub(t) > forget {
			delete(p.last, k)
		}
	}
	for k, r := range p.elected {
		if now.Sub(r.seen) > forget {
			delete(p.elected, k)
		}
	}
}

// onStep is the step a sample at t belongs to: the first at or after it, as a range query at that step reads it.
func onStep(t time.Time, step time.Duration) time.Time {
	s := t.Truncate(step)
	if s.Before(t) {
		s = s.Add(step)
	}
	return s
}
