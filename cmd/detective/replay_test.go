package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/query"
)

// ownMetrics answers only the query for Detective's start, when it has one, and counts the queries.
type ownMetrics struct {
	started time.Time
	queries int
}

func (o *ownMetrics) Range(_ context.Context, q string, _, end time.Time, _ time.Duration) ([]query.Series, error) {
	o.queries++
	if o.started.IsZero() || !strings.Contains(q, "process_start_time_seconds") {
		return nil, nil
	}
	return []query.Series{{Points: []query.Point{{T: end, V: float64(o.started.Unix())}}}}, nil
}

// TestReplaySelf checks that a replay rebuilds Detective's own load once per time it replays, and does without it,
// warning once, when the metrics store has none.
func TestReplaySelf(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 11, 10, 10, 5, 0, 0, time.UTC)
	own := &ownMetrics{started: at.Add(-10 * time.Minute)}
	rp := &replayer{selfFrom: own, selfViews: map[int64]agent.SelfLoad{}}
	s := rp.selfAt(ctx, at)
	if s == nil || !s.View(at.Add(-time.Hour), at).Started.Equal(own.started) {
		t.Fatalf("self load %+v, want one that started at %s", s, own.started)
	}
	n := own.queries
	if rp.selfAt(ctx, at) == nil || own.queries != n {
		t.Errorf("replaying the same time again queried %d more times, want it remembered", own.queries-n)
	}

	none := &replayer{selfFrom: &ownMetrics{}, selfViews: map[int64]agent.SelfLoad{}}
	if s := none.selfAt(ctx, at); s != nil || !none.selfWarned {
		t.Errorf("without Detective's metrics: self load %+v, warned %v", s, none.selfWarned)
	}
	if s := none.selfAt(ctx, at.Add(time.Hour)); s != nil {
		t.Errorf("a self load later without metrics: %+v", s)
	}
	if (&replayer{}).selfAt(ctx, at) != nil {
		t.Error("a self load without a metrics store")
	}
}
