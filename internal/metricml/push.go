package metricml

import (
	"cmp"
	"hash/maphash"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	PushOverCap      = "over_cap"      // a new series over max_series
	PushUnsupported  = "unsupported"   // native histograms and exemplars
	PushUnpaired     = "unpaired"      // a _sum or _count whose other half of the step didn't come
	PushOutOfBounds  = "out_of_bounds" // more than pushAhead after the request or pushBehind before it
	PushLabelLimit   = "label_limit"   // a series with more labels than maxPushLabels, or longer than maxPushLabelBytes
	PushInvalidName  = "invalid_name"  // a series without a metric name, or with an empty or non-UTF-8 name or label name
)

// PushResults are every push result, for counters to start at 0.
var PushResults = []string{
	PushAccepted, PushDuplicate, PushOutOfOrder, PushStale, PushOtherReplica, PushOverCap, PushUnsupported, PushUnpaired, PushOutOfBounds,
	PushLabelLimit, PushInvalidName,
}

// maxPushLabels and maxPushLabelBytes bound a pushed series' labels, their names and values together: more than real
// series carry, and few enough that the series the models hold can't take more memory in labels than in models.
const (
	maxPushLabels     = 64
	maxPushLabelBytes = 4096
)

// labelProblem says why a pushed series' labels can't be taken, or "": more than a series' may be (PushLabelLimit);
// or no metric name, or a name or label name that's empty or not UTF-8, as Prometheus never sends (PushInvalidName).
// Names that aren't plain Prometheus names are taken, as Prometheus 3 sends them, and quoted where queries use them.
func labelProblem(ls []remotewrite.Label) string {
	if len(ls) > maxPushLabels {
		return PushLabelLimit
	}
	n, named := 0, false
	for _, l := range ls {
		n += len(l.Name) + len(l.Value)
		if l.Name == "" || !utf8.ValidString(l.Name) {
			return PushInvalidName
		}
		if l.Name == "__name__" {
			if l.Value == "" || !utf8.ValidString(l.Value) {
				return PushInvalidName
			}
			named = true
		}
	}
	switch {
	case n > maxPushLabelBytes:
		return PushLabelLimit
	case !named:
		return PushInvalidName
	}
	return ""
}

// pushAhead and pushBehind bound a pushed sample's time around the request's: Prometheus sends samples as it scrapes
// them, or from its WAL after an outage, hours old at most. A time far outside, such as a clock gone wrong or
// microseconds sent as milliseconds, would put a series' window and its forgetting out of step with everything else.
const (
	pushAhead  = 10 * time.Minute
	pushBehind = 24 * time.Hour
)

// PushOptions are how pushed series are taken: every series pushed is, up to MaxSeries; the labels telling HA
// replicas apart, so only one replica of each cluster is taken, the replica label left out of a series' identity, as
// the metrics store's HA deduplication does.
type PushOptions struct {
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
// range query reads it, so pushed values line up with history read from the metrics store; one replica of each
// cluster; at most MaxSeries series; each series' steps in order; and a histogram's or summary's _sum and _count
// of a step put together, as the models' mean needs both and Prometheus sends them on different shards. It knows a
// series by a hash of its labels, read straight from the request, and builds a labels map only for samples it takes.
type pusher struct {
	o     PushOptions
	step  time.Duration
	types map[string]string
	seeds [2]maphash.Seed
	// elected is each cluster's replica and when it was last heard: never, for one an earlier run elected
	// (restoreElected) whose cluster hasn't pushed since.
	elected map[string]*replica
	// series is each pushed series' state, by identity; taken, how many there are. Series silent past forget are
	// forgotten.
	series map[identity]pushedState
	taken  int
	// halves are the _sum and _count samples waiting for the other half of their step, by mean and step; paired, the
	// means both halves of which have come, whose lone halves are dropped rather than taken as counters.
	halves map[halfKey]*half
	paired map[identity]bool
	// halvesFrom is when the oldest waiting half came, at the latest: letGo looks through the halves only once one may
	// have waited long enough.
	halvesFrom time.Time
	swept      time.Time
}

// identity is a series' labels, without the replica label, hashed with two seeds: 128 bits, so two series sharing one
// is beyond reckoning at any number of series.
type identity [2]uint64

// pushedState is a pushed series' newest step taken.
type pushedState struct {
	last instant
}

type replica struct {
	name string
	seen time.Time
}

type halfKey struct {
	mean identity
	t    instant
}

type half struct {
	sum, count *entry
	came       time.Time
}

// entry is a series of a batch and its identity.
type entry struct {
	s  query.Series
	id identity
}

// forget is how long a series may be silent before the pusher forgets it, freeing its place under MaxSeries.
const forget = 15 * time.Minute

func newPusher(o PushOptions, step time.Duration, types map[string]string) *pusher {
	if o.Failover <= 0 {
		o.Failover = 90 * time.Second
	}
	return &pusher{
		o: o, step: step, types: types, seeds: [2]maphash.Seed{maphash.MakeSeed(), maphash.MakeSeed()},
		elected: map[string]*replica{}, series: map[identity]pushedState{}, halves: map[halfKey]*half{}, paired: map[identity]bool{},
	}
}

// take reads a request that came at now into a batch for the models, each series' points in time order. The series
// silent past forget are forgotten first, so a new one may take a forgotten one's place.
func (p *pusher) take(now time.Time, req remotewrite.Request) ([]query.Series, PushCounts) {
	var c PushCounts
	var batch []entry
	p.sweep(now)
	c.add(PushUnsupported, req.Histograms+req.Exemplars)
	for _, rs := range req.Series {
		if problem := labelProblem(rs.Labels); problem != "" {
			c.add(problem, len(rs.Samples))
			continue
		}
		if !p.fromElected(now, rs.Labels, &c) {
			c.add(PushOtherReplica, len(rs.Samples))
			continue
		}
		ls := p.sorted(rs.Labels)
		id := p.identify(ls, "")
		st, known := p.series[id]
		var labels map[string]string
		if !known {
			if p.o.MaxSeries > 0 && p.taken >= p.o.MaxSeries {
				c.add(PushOverCap, len(rs.Samples))
				continue
			}
			labels = p.labels(ls)
		}
		last := st.last
		var points []query.Point
		for _, s := range rs.Samples {
			if at := time.UnixMilli(s.Timestamp); at.After(now.Add(pushAhead)) || at.Before(now.Add(-pushBehind)) {
				c.add(PushOutOfBounds, 1)
				continue
			}
			if remotewrite.IsStale(s.Value) {
				c.add(PushStale, 1)
				continue
			}
			t := onStep(time.UnixMilli(s.Timestamp), p.step)
			ti := instantOf(t)
			switch {
			case known && ti == last:
				c.add(PushDuplicate, 1)
				continue
			case known && ti < last:
				c.add(PushOutOfOrder, 1)
				continue
			}
			points = append(points, query.Point{T: t, V: s.Value})
			last, known = ti, true
			c.add(PushAccepted, 1)
		}
		if !known {
			continue
		}
		if _, had := p.series[id]; !had {
			p.taken++
		}
		p.series[id] = pushedState{last: last}
		if len(points) == 0 {
			continue
		}
		if labels == nil {
			labels = p.labels(ls)
		}
		e := entry{s: query.Series{Labels: labels, Points: points}, id: id}
		ty := classify(labels["__name__"], p.types)
		if ty.skip || ty.part == whole {
			batch = append(batch, e)
			continue
		}
		batch = append(batch, p.pair(now, e, ty, p.identify(ls, ty.family))...)
	}
	batch = append(batch, p.letGo(now, &c)...)
	return merge(batch), c
}

// sorted returns ls sorted by name, as remote_write sends them: a copy, sorted, if they aren't.
func (p *pusher) sorted(ls []remotewrite.Label) []remotewrite.Label {
	cmpName := func(a, b remotewrite.Label) int { return strings.Compare(a.Name, b.Name) }
	if slices.IsSortedFunc(ls, cmpName) {
		return ls
	}
	return slices.SortedFunc(slices.Values(ls), cmpName)
}

// identify hashes sorted labels without the replica label; with name, as if the metric's name were name, so a _sum
// and its _count hash to their mean's identity.
func (p *pusher) identify(ls []remotewrite.Label, name string) identity {
	var h [2]maphash.Hash
	for i := range h {
		h[i].SetSeed(p.seeds[i])
	}
	for _, l := range ls {
		if l.Name == p.o.ReplicaLabel {
			continue
		}
		v := l.Value
		if name != "" && l.Name == "__name__" {
			v = name
		}
		for i := range h {
			_, _ = h[i].WriteString(l.Name)
			_ = h[i].WriteByte(0)
			_, _ = h[i].WriteString(v)
			_ = h[i].WriteByte(0)
		}
	}
	return identity{h[0].Sum64(), h[1].Sum64()}
}

// labels returns ls as a map, without the replica label.
func (p *pusher) labels(ls []remotewrite.Label) map[string]string {
	m := make(map[string]string, len(ls))
	for _, l := range ls {
		if l.Name != p.o.ReplicaLabel {
			m[l.Name] = l.Value
		}
	}
	return m
}

// merge makes a batch one series an identity, its points in time order, as the models' batches are: a request may
// carry several steps of a series, and a mean's halves come step by step. Series keep their order, a merged one at
// its first.
func merge(batch []entry) []query.Series {
	order := make([]int, len(batch))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		x, y := batch[a].id, batch[b].id
		return cmp.Or(cmp.Compare(x[0], y[0]), cmp.Compare(x[1], y[1]))
	})
	merged := make([]bool, len(batch))
	for i := 0; i < len(order); {
		j := i + 1
		for j < len(order) && batch[order[j]].id == batch[order[i]].id {
			j++
		}
		if j-i > 1 {
			first := &batch[order[i]].s
			first.Points = slices.Clone(first.Points)
			for _, k := range order[i+1 : j] {
				first.Points = append(first.Points, batch[k].s.Points...)
				merged[k] = true
			}
			slices.SortStableFunc(first.Points, func(a, b query.Point) int { return a.T.Compare(b.T) })
			first.Points = slices.CompactFunc(first.Points, func(a, b query.Point) bool { return a.T.Equal(b.T) })
		}
		i = j
	}
	out := make([]query.Series, 0, len(batch))
	for i := range batch {
		if !merged[i] {
			out = append(out, batch[i].s)
		}
	}
	return out
}

// fromElected reports whether labels come from their cluster's elected replica, electing one when the cluster has
// none, or its replica has been silent past the failover.
func (p *pusher) fromElected(now time.Time, ls []remotewrite.Label, c *PushCounts) bool {
	if p.o.ReplicaLabel == "" {
		return true
	}
	var name, cluster string
	found := false
	for _, l := range ls {
		switch l.Name {
		case p.o.ReplicaLabel:
			name, found = l.Value, true
		case p.o.ClusterLabel:
			cluster = l.Value
		}
	}
	if !found {
		return true
	}
	r := p.elected[cluster]
	switch {
	case r == nil:
		p.elected[cluster] = &replica{name: name, seen: now}
		return true
	case r.name == name:
		r.seen = now
		return true
	case r.seen.IsZero():
		// An earlier run's replica, its cluster's first push since from another: the failover counts from now, so the
		// replica that pushes a moment later than the other at a start keeps the cluster.
		r.seen = now
		return false
	case now.Sub(r.seen) > p.o.Failover:
		r.name, r.seen = name, now
		c.Failovers++
		return true
	}
	return false
}

// electedReplicas returns each cluster's elected replica, by cluster.
func (p *pusher) electedReplicas() map[string]string {
	out := make(map[string]string, len(p.elected))
	for cluster, r := range p.elected {
		out[cluster] = r.name
	}
	return out
}

// restoreElected elects the replicas an earlier run had, by cluster, unless a cluster has one already. Each is taken
// as not heard yet, so it keeps its cluster if it pushes within the failover of the cluster's first push.
func (p *pusher) restoreElected(replicas map[string]string) {
	for cluster, name := range replicas {
		if p.elected[cluster] == nil && name != "" {
			p.elected[cluster] = &replica{name: name}
		}
	}
}

// pair holds a _sum's or _count's points until the other half of each step comes, and returns the steps both have.
func (p *pusher) pair(now time.Time, e entry, ty typing, mean identity) []entry {
	var out []entry
	for _, pt := range e.s.Points {
		k := halfKey{mean, instantOf(pt.T)}
		h := p.halves[k]
		if h == nil {
			h = &half{came: now}
			p.halves[k] = h
			if p.halvesFrom.IsZero() || now.Before(p.halvesFrom) {
				p.halvesFrom = now
			}
		}
		one := &entry{s: query.Series{Labels: e.s.Labels, Points: []query.Point{pt}}, id: e.id}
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
func (p *pusher) letGo(now time.Time, c *PushCounts) []entry {
	if len(p.halves) == 0 || now.Sub(p.halvesFrom) < 2*p.step {
		return nil
	}
	var out []entry
	p.halvesFrom = time.Time{}
	for _, k := range slices.SortedFunc(maps.Keys(p.halves), func(a, b halfKey) int {
		return cmp.Or(cmp.Compare(a.t, b.t), cmp.Compare(a.mean[0], b.mean[0]), cmp.Compare(a.mean[1], b.mean[1]))
	}) {
		h := p.halves[k]
		if now.Sub(h.came) < 2*p.step {
			if p.halvesFrom.IsZero() || h.came.Before(p.halvesFrom) {
				p.halvesFrom = h.came
			}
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
	ni := instantOf(now)
	for id, st := range p.series {
		if time.Duration(ni-st.last) > forget {
			delete(p.series, id)
			p.taken--
		}
	}
	for k, r := range p.elected {
		if !r.seen.IsZero() && now.Sub(r.seen) > forget {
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
