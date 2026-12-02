package metricml

import (
	"math"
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
	if s := l.d.series[labelKey(map[string]string{"job": "app", "host": "h1"}, "queue_depth")]; s == nil || s.win.count != 2 || len(s.win.xs) > 400 {
		t.Errorf("the series after: %+v, want its two samples in a minute's window", s)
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
