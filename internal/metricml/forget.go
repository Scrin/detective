package metricml

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// Series that stop sending are let go: a container replaced, a host gone, a label that changed. Until then each
// keeps its models, so one that is silent for a while, such as a machine off overnight, scores again as soon as it
// sends. One that comes back after it was let go is a new series, whose history the backfill reads again.
//
// Silence counts only while data comes: a series is let go once it has sent nothing while its source went on sending
// for ForgetAfter. A break in the data, when Detective is stopped or Prometheus can't send, isn't silence: otherwise
// a day's outage would let go of every series at once, and then read all their history again. A break in one HA
// cluster's data isn't silence for its series either, until the cluster itself has sent nothing for clusterGoneAfter
// while the rest sent: then it's gone, as a cluster shut down is, and all its series with it. That's longer than a
// series' ForgetAfter, as series with no history in the metrics store, which only learn from their pushes, would take
// days to learn again after a site's day-long outage.
//
// The models hold at most as many series as the push takes (MakeRoom): series that each send a while and then never
// again would otherwise fill them faster than ForgetAfter empties them. A source's clock goes once none of its series
// are left, so sources that send once don't pile up either.

// forgetEvery is how often Live looks for series silent long enough to let go.
const forgetEvery = 10 * time.Minute

// clusterGoneAfter is how long an HA cluster may send nothing, while the rest of the data comes, before it's gone,
// with all its series, when that's longer than ForgetAfter.
const clusterGoneAfter = 7 * 24 * time.Hour

// breakAfter is the longest a source may send nothing and still be sending: longer than any scrape interval and
// remote_write's batching. A longer gap is a break, which no series' silence counts.
const breakAfter = 15 * time.Minute

// dataClock is how long a source, one HA cluster or every series, has been sending data since the start: it moves
// on with each newer sample, unless the gap since the last is a break.
type dataClock struct {
	newest instant
	active time.Duration
	// heard is where the clock of all the data stood when this source last sent: how far that has moved on since is
	// how long this source has been quiet while the rest sent.
	heard time.Duration
}

// saw moves the clock on to a sample at t.
func (c *dataClock) saw(t instant) {
	if t <= c.newest {
		return
	}
	if gap := time.Duration(t - c.newest); c.newest != 0 && gap <= breakAfter {
		c.active += gap
	}
	c.newest = t
}

// heard moves the clock of all the data, and that of the source of a series with labels m, on to a sample at t.
func (d *Detector) heard(m map[string]string, t instant) {
	d.all.saw(t)
	c := d.clockOf(m)
	c.saw(t)
	c.heard = d.all.active
}

// clockOf returns the data clock of the source of a series with labels m: its HA cluster's when the push takes one
// replica of each, else the one of every series.
func (d *Detector) clockOf(m map[string]string) *dataClock {
	key := ""
	if d.clusterLabel != "" {
		key = m[d.clusterLabel]
	}
	c := d.clocks[key]
	if c == nil {
		c = &dataClock{heard: d.all.active}
		d.clocks[key] = c
	}
	return c
}

// sourceOf is the key of s's source's data clock.
func (d *Detector) sourceOf(s *series) string {
	if d.clusterLabel == "" {
		return ""
	}
	return s.labels.get(d.clusterLabel)
}

// silence is how long s has sent nothing while its source was sending.
func (d *Detector) silence(s *series) time.Duration {
	c := d.clocks[d.sourceOf(s)]
	if c == nil {
		return 0
	}
	return c.active - time.Duration(s.activeAt)*time.Second
}

// quiet is how long the source of key has sent nothing while the rest of the data came.
func (d *Detector) quiet(key string) time.Duration {
	c := d.clocks[key]
	if c == nil {
		return 0
	}
	return d.all.active - c.heard
}

// seconds is d in whole seconds, as a series keeps where its source's data clock stood.
func seconds(d time.Duration) uint32 { return uint32(min(d/time.Second, math.MaxUint32)) } //nolint:gosec // capped above

// Forget lets go of the series that have sent nothing for after while their source was sending, and those of sources
// that have sent nothing for clusterGoneAfter, or after if longer, while the rest did: their models, their place on
// the wall and their saved state, which Forgotten names for the next checkpoint to delete. A series that was anomalous
// when it went silent has its span end at its last scored sample, saved with the next checkpoint's. What the series
// counted stays in the totals. The clocks of sources with no series left go. It returns how many it let go.
func (d *Detector) Forget(after time.Duration) int {
	gone := map[string]bool{}
	for k := range d.clocks {
		if d.quiet(k) >= max(after, clusterGoneAfter) {
			gone[k] = true
		}
	}
	n := d.letGoWhere(func(s *series) bool { return gone[d.sourceOf(s)] || d.silence(s) >= after })
	d.dropClocks()
	return n
}

// dropClocks lets go of the clocks of sources none of whose series are left: those let go, or never made, as a
// family the models skip. One that sends again starts a clock anew, as its series are new.
func (d *Detector) dropClocks() {
	used := map[string]bool{}
	for _, s := range d.series {
		used[d.sourceOf(s)] = true
	}
	for k := range d.clocks {
		if !used[k] {
			delete(d.clocks, k)
		}
	}
}

// roomFor is how many series MakeRoom leaves of limit, so a churn of new series doesn't make room again at every step.
func roomFor(limit int) int { return limit - limit/20 }

// MakeRoom lets go of the series that have sent nothing longest, while the rest of the data came, when the models
// hold more than limit: down to roomFor(limit), and only those quiet as long as the push keeps a silent series' place,
// so none that may still be sending. It returns how many it let go.
func (d *Detector) MakeRoom(limit int) int {
	if limit <= 0 || len(d.series) <= limit {
		return 0
	}
	type quietSeries struct {
		s     *series
		quiet time.Duration
	}
	var qs []quietSeries
	for _, s := range d.series {
		if q := d.silence(s) + d.quiet(d.sourceOf(s)); q >= forget {
			qs = append(qs, quietSeries{s, q})
		}
	}
	slices.SortFunc(qs, func(a, b quietSeries) int {
		return cmp.Or(cmp.Compare(b.quiet, a.quiet), cmp.Compare(a.s.key, b.s.key))
	})
	drop := map[*series]bool{}
	for _, q := range qs[:min(len(qs), len(d.series)-roomFor(limit))] {
		drop[q.s] = true
	}
	n := d.letGoWhere(func(s *series) bool { return drop[s] })
	if n > 0 {
		d.dropClocks()
	}
	return n
}

// letGoWhere lets go of the series gone says are, and returns how many.
func (d *Detector) letGoWhere(gone func(*series) bool) int {
	n := 0
	for i, shard := range d.shards {
		d.shards[i] = slices.DeleteFunc(shard, func(s *series) bool {
			if !gone(s) {
				return false
			}
			d.letGo(s)
			n++
			return true
		})
	}
	if n > 0 {
		// The wall is laid out again without them; a series made and let go before its backfill was asked for isn't.
		d.generation++
		d.made = slices.DeleteFunc(d.made, func(s *series) bool { return d.series[s.key] != s })
		d.clearWalls()
	}
	return n
}

// letGo takes s out of the detector's series, keeping what it counted and the spans it ended.
func (d *Detector) letGo(s *series) {
	delete(d.series, s.key)
	d.gone.count(s)
	if s.state.anomalous && s.last.t > s.recorded {
		s.ended = append(s.ended, interval{from: s.state.since, to: s.last.t})
	}
	for _, iv := range s.ended {
		d.goneEnded = append(d.goneEnded, Ended{Key: s.key, From: iv.from.asTime(), To: iv.to.asTime()})
	}
	d.forgotten = append(d.forgotten, s.key)
}

// Forgotten returns the keys of the series let go since the last call, whose saved states are to be deleted, and
// forgets them, as deleted.
func (d *Detector) Forgotten() []string {
	out := d.forgotten
	d.forgotten = nil
	return out
}
