package metricml

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/metricml/remotewrite"
)

// TestPushOutOfBounds: a sample far after the request's time or long before it is counted and left out; the series'
// other samples are taken. Once, a sample in the year 2700 got past the ordering checks (its nanoseconds overflow)
// and had the series lay its window out at a nanosecond's step, allocating 172.8 TB: a crash from one request.
func TestPushOutOfBounds(t *testing.T) {
	l, err := NewLive(LiveOptions{Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), DefaultRollup(), 10)})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	far := time.Date(2700, 1, 1, 0, 0, 0, 0, time.UTC)
	b, c := l.Take(now, remotewrite.Request{Series: []remotewrite.Series{
		rw([]string{"__name__", "queue_depth", "job", "app", "host", "h1"},
			at(now.Add(-48*time.Hour), 0), at(now.Add(-time.Minute), 1), at(now, 2), at(now.Add(time.Hour), 3), at(far, 4)),
	}})
	if got := c.Samples[PushOutOfBounds]; got != 3 || c.Samples[PushAccepted] != 2 {
		t.Errorf("counts %+v: want the samples 48 h before, an hour after and in 2700 out of bounds, two accepted", c.Samples)
	}
	l.Feed(b) // must not crash
	if newest := l.d.all.newest.asTime(); newest.After(now) {
		t.Errorf("the data clock moved on to %s, past the request: forgetting would stop until then", newest)
	}
	if s := l.d.series[labelKey(map[string]string{"job": "app", "host": "h1"}, "queue_depth")]; s == nil || s.win.count != 2 || len(s.win.xs) > 400 {
		t.Errorf("the series after: %+v, want its two samples in a minute's window", s)
	}
}

// TestPushLabelLimit: a series with more than 64 labels, or more than 4 KiB of names and values, is counted and left
// out, and takes no part in electing its cluster's replica; others are taken.
func TestPushLabelLimit(t *testing.T) {
	p := newPusher(PushOptions{ClusterLabel: "zone", ReplicaLabel: "replica"}, time.Minute, nil)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	many := []string{"__name__", "queue_depth", "zone", "z1", "replica", "x"}
	for i := range 62 {
		many = append(many, fmt.Sprintf("l%02d", i), "v")
	}
	long := []string{"__name__", "queue_depth", "zone", "z1", "replica", "x", "note", strings.Repeat("a", 4100)}
	most := append([]string{"__name__", "queue_depth", "zone", "z1", "replica", "a"}, many[6:len(many)-2]...)
	b, c := p.take(now, remotewrite.Request{Series: []remotewrite.Series{
		rw(many, at(now, 1)), rw(long, at(now, 2)), rw(most, at(now, 3)),
	}})
	if c.Samples[PushLabelLimit] != 2 || c.Samples[PushAccepted] != 1 || len(b) != 1 || len(b[0].Labels) != 63 {
		t.Errorf("counts %+v, batch %d series: want the 65-label and the 4 KiB series left out, the 64-label one taken, without its replica label", c.Samples, len(b))
	}
	if r := p.elected["z1"]; r == nil || r.name != "a" {
		t.Errorf("z1's replica %+v, want a: the series left out elect nothing", r)
	}
}

// TestWindowOverflow: a value at a time past what a Duration can hold from the first starts the ring again instead of
// laying it out at a step no window could hold, as the series it's fed to may be.
func TestWindowOverflow(t *testing.T) {
	var w window
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	w.push(t0, 1, t0.Add(-6*time.Hour))
	w.push(t0.Add(time.Minute), 2, t0.Add(-6*time.Hour))
	far := time.Date(2700, 1, 1, 0, 0, 0, 0, time.UTC)
	w.push(far, 3, far.Add(-6*time.Hour))
	if w.step < time.Second || len(w.xs) > 400 || w.count != 1 || w.first != far {
		t.Errorf("after a value in 2700: step %s, %d slots, %d values, first %s; want the ring started again there", w.step, len(w.xs), w.count, w.first)
	}
	if math.IsNaN(w.xs[w.head]) {
		t.Error("the value isn't in the ring")
	}
}

// TestWindowOutOfOrder: a value at or before the newest is left out, whether the window has a step yet or not. One
// value and another at its second, as a sample the backfill already put in from history, made a step of 0 that
// laying the ring out divided by, and crashed a run.
func TestWindowOutOfOrder(t *testing.T) {
	values := func(w *window) (ts []time.Time, xs []float64) {
		for at, x := range w.all() {
			ts, xs = append(ts, at), append(xs, x)
		}
		return ts, xs
	}
	at := time.Date(2026, 12, 1, 15, 35, 0, 0, time.UTC)
	from := at.Add(-6 * time.Hour)

	var one window
	one.push(at, 1, from)
	if one.push(at.Add(500*time.Millisecond), 2, from) || one.push(at.Add(-time.Minute), 3, from) {
		t.Error("took a value at the one value's second, or before it")
	}
	if ts, xs := values(&one); !slices.Equal(xs, []float64{1}) || !ts[0].Equal(at) {
		t.Fatalf("one value, then two not later: %v at %v; want the first alone", xs, ts)
	}
	if !one.push(at.Add(time.Minute), 4, from) || one.step != time.Minute {
		t.Errorf("a minute later: step %s, want the value taken at a minute's step", one.step)
	}

	var w window
	for m := range 3 {
		w.push(at.Add(time.Duration(m)*time.Minute), float64(m), from)
	}
	for _, m := range []time.Duration{2, 1, 0} {
		if w.push(at.Add(m*time.Minute), 9, from) {
			t.Errorf("took a value at minute %d, not after the newest", m)
		}
	}
	w.push(at.Add(3*time.Minute), 3, from)
	if ts, xs := values(&w); !slices.Equal(xs, []float64{0, 1, 2, 3}) || !ts[3].Equal(at.Add(3*time.Minute)) {
		t.Errorf("values %v at %v: want 0 to 3 at their minutes, the ones out of order left out", xs, ts)
	}
}
