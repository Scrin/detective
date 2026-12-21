package query

import (
	"context"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/source/tempo"
)

// fakeTempo answers every metrics request with one series, a point a step over the range it was asked for, and an
// exemplar; and every search with one trace.
type fakeTempo struct{ ranges [][2]time.Time }

func (f *fakeTempo) MetricsQueryRange(_ context.Context, _ string, start, end time.Time, step time.Duration, _ int) ([]tempo.MetricSeries, error) {
	f.ranges = append(f.ranges, [2]time.Time{start, end})
	s := tempo.MetricSeries{Labels: map[string]string{"resource.service.name": "checkout"}, Exemplars: []tempo.Exemplar{{T: start, TraceID: "t" + start.Format("1504")}}}
	for t := start; !t.After(end); t = t.Add(step) {
		s.Samples = append(s.Samples, tempo.Sample{T: t, V: 1})
	}
	return []tempo.MetricSeries{s}, nil
}

func (f *fakeTempo) Search(context.Context, string, time.Time, time.Time, int) ([]tempo.TraceHit, error) {
	return []tempo.TraceHit{{TraceID: "abc", RootServiceName: "checkout", RootTraceName: "POST /pay", StartUnixNano: "1767225600000000000", DurationMs: 42}}, nil
}

// TestTracesMetrics: a long range is read in chunks no longer than MaxSpan, sharing their ends, whose points (the
// shared ends' once) and exemplars merge into one series; each request is observed as Tempo's; a range of no length
// isn't sent.
func TestTracesMetrics(t *testing.T) {
	f := &fakeTempo{}
	tr := NewTraces(f)
	tr.MaxSpan = time.Hour
	var seen []Request
	tr.Observe = func(_ context.Context, r Request) { seen = append(seen, r) }
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got, err := tr.Metrics(context.Background(), "{ status = error } | count_over_time()", start, start.Add(150*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.ranges) != 3 || f.ranges[0][1].Sub(f.ranges[0][0]) != time.Hour || !f.ranges[1][0].Equal(f.ranges[0][1]) || !f.ranges[2][1].Equal(start.Add(150*time.Minute)) {
		t.Errorf("chunks %v: want three, an hour at most each, sharing their ends", f.ranges)
	}
	for _, r := range f.ranges {
		if !r[1].After(r[0]) {
			t.Errorf("a chunk of no length %v, which Tempo refuses", r)
		}
	}
	if _, err := tr.Metrics(context.Background(), "{}", start, start, time.Minute); err == nil {
		t.Error("a range of no length: no error")
	}
	if len(got) != 1 || len(got[0].Points) != 151 || len(got[0].TraceIDs) != 3 {
		t.Fatalf("series %+v: want one, a point a minute for 150 minutes inclusive, three exemplars", got)
	}
	for i := 1; i < len(got[0].Points); i++ {
		if !got[0].Points[i].T.After(got[0].Points[i-1].T) {
			t.Fatalf("points out of order at %d", i)
		}
	}
	if len(seen) != 3 || seen[0].Backend != BackendTempo || seen[0].Kind != "metrics" {
		t.Errorf("observed %+v", seen)
	}
	hits, err := tr.Search(context.Background(), "{ status = error }", start, start.Add(time.Hour), 3)
	if err != nil || len(hits) != 1 || hits[0].TraceID != "abc" || hits[0].Duration != 42*time.Millisecond || !hits[0].Start.Equal(start) {
		t.Errorf("search %+v, %v", hits, err)
	}
}
