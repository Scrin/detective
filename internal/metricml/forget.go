package metricml

import (
	"math"
	"slices"
	"time"
)

// Series that stop sending are let go: a container replaced, a host gone, a label that changed. Until then each
// keeps its models, so one that is silent for a while, such as a machine off overnight, scores again as soon as it
// sends. One that comes back after it was let go is a new series, whose history the backfill reads again.
//
// Silence counts only while data comes: a series is let go once it has sent nothing while its source went on sending
// for ForgetAfter. A break in the data, when Detective is stopped, Prometheus can't send, or one HA cluster sends
// nothing, isn't silence: otherwise a day's outage would let go of every series at once, and then read all their
// history again.

// forgetEvery is how often Live looks for series silent long enough to let go.
const forgetEvery = 10 * time.Minute

// breakAfter is the longest a source may send nothing and still be sending: longer than any scrape interval and
// remote_write's batching. A longer gap is a break, which no series' silence counts.
const breakAfter = 15 * time.Minute

// dataClock is how long a source, one HA cluster or every series, has been sending data since the start: it moves
// on with each newer sample, unless the gap since the last is a break.
type dataClock struct {
	newest instant
	active time.Duration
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

// clockOf returns the data clock of the source of a series with labels m: its HA cluster's when the push takes one
// replica of each, else the one of every series.
func (d *Detector) clockOf(m map[string]string) *dataClock {
	key := ""
	if d.clusterLabel != "" {
		key = m[d.clusterLabel]
	}
	c := d.clocks[key]
	if c == nil {
		c = &dataClock{}
		d.clocks[key] = c
	}
	return c
}

// silence is how long s has sent nothing while its source was sending.
func (d *Detector) silence(s *series) time.Duration {
	key := ""
	if d.clusterLabel != "" {
		key = s.labels.get(d.clusterLabel)
	}
	c := d.clocks[key]
	if c == nil {
		return 0
	}
	return c.active - time.Duration(s.activeAt)*time.Second
}

// seconds is d in whole seconds, as a series keeps where its source's data clock stood.
func seconds(d time.Duration) uint32 { return uint32(min(d/time.Second, math.MaxUint32)) } //nolint:gosec // capped above

// Forget lets go of the series that have sent nothing for after while their source was sending: their models, their
// place on the wall and their saved state, which Forgotten names for the next checkpoint to delete. A series that was
// anomalous when it went silent has its span end at its last scored sample, saved with the next checkpoint's. What
// the series counted stays in the totals. It returns how many it let go.
func (d *Detector) Forget(after time.Duration) int {
	n := 0
	for i, shard := range d.shards {
		d.shards[i] = slices.DeleteFunc(shard, func(s *series) bool {
			if d.silence(s) < after {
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
