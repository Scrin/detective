package query

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/Scrin/detective/internal/source/tempo"
)

// BackendTempo names Tempo in the query layer's requests, metrics and spans.
const BackendTempo = "tempo"

// TempoQuerier is what the query layer needs of Tempo: TraceQL metrics, and search.
type TempoQuerier interface {
	MetricsQueryRange(ctx context.Context, q string, start, end time.Time, step time.Duration, exemplars int) ([]tempo.MetricSeries, error)
	Search(ctx context.Context, q string, start, end time.Time, limit int) ([]tempo.TraceHit, error)
}

// TraceSeries is one series of a TraceQL metrics query: its labels, a point a step, and the traces of its exemplars.
type TraceSeries struct {
	Labels   map[string]string
	Points   []Point
	TraceIDs []string
}

// TraceHit is a trace a search found.
type TraceHit struct {
	TraceID     string
	RootService string
	RootName    string
	Start       time.Time
	Duration    time.Duration
}

// Traces runs TraceQL one request at a time, as Tempo's queriers fan a query out over its blocks.
type Traces struct {
	api TempoQuerier
	sem chan struct{}
	// MaxSpan caps the time one metrics request covers: Tempo refuses longer ones (3 h by default).
	MaxSpan time.Duration
	// Exemplars is how many exemplars a metrics request asks for.
	Exemplars int
	// Observe, when set, is told about each request.
	Observe Observer
	// Log, when set, gets each request at TRACE, slow or failed ones at DEBUG.
	Log *slog.Logger
	// Pace, when set, has each request wait after it, for a history replay.
	Pace *Pace
	// Cache, when set, answers the requests it has kept and keeps the rest, for a history replay.
	Cache *Cache
}

// NewTraces returns a query layer over api.
func NewTraces(api TempoQuerier) *Traces {
	return &Traces{api: api, sem: make(chan struct{}, 1), MaxSpan: 3 * time.Hour, Exemplars: 5}
}

// Metrics evaluates a TraceQL metrics query at every step from start to end, in chunks of at most MaxSpan, and
// merges each series' points and exemplars across them. Tempo refuses a range of no length, so the chunks share their
// ends, and a count at a shared end is kept once.
func (t *Traces) Metrics(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]TraceSeries, error) {
	if step <= 0 {
		return nil, fmt.Errorf("query: step must be positive, got %s", step)
	}
	if !end.After(start) {
		return nil, fmt.Errorf("query: a TraceQL metrics range must end after it starts, got %s to %s", start, end)
	}
	span := max(t.MaxSpan/step*step, step)
	merged := map[string]*TraceSeries{}
	for chunkStart := start; chunkStart.Before(end); {
		chunkEnd := chunkStart.Add(span)
		if chunkEnd.After(end) {
			chunkEnd = end
		}
		part, err := cached(t.Cache, chunkEnd, func() ([]TraceSeries, error) { return t.metricsOnce(ctx, q, chunkStart, chunkEnd, step) },
			BackendTempo, "metrics", q, chunkStart, chunkEnd, step)
		if err != nil {
			return nil, err
		}
		for _, s := range part {
			k := seriesKey(s.Labels)
			m := merged[k]
			if m == nil {
				m = &TraceSeries{Labels: s.Labels}
				merged[k] = m
			}
			m.Points = append(m.Points, s.Points...)
			m.TraceIDs = append(m.TraceIDs, s.TraceIDs...)
		}
		chunkStart = chunkEnd
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]TraceSeries, 0, len(keys))
	for _, k := range keys {
		s := merged[k]
		sort.SliceStable(s.Points, func(i, j int) bool { return s.Points[i].T.Before(s.Points[j].T) })
		s.Points = slices.CompactFunc(s.Points, func(a, b Point) bool { return a.T.Equal(b.T) })
		out = append(out, *s)
	}
	return out, nil
}

func (t *Traces) metricsOnce(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]TraceSeries, error) {
	if err := t.acquire(ctx); err != nil {
		return nil, err
	}
	defer t.release()
	sctx, span := startSpan(ctx, BackendTempo, "metrics", q, start, end, step)
	started := time.Now()
	res, err := t.api.MetricsQueryRange(sctx, q, start, end, step, t.Exemplars)
	t.Observe.observe(sctx, BackendTempo, "metrics", started, len(res), err)
	endSpan(span, len(res), err)
	took := time.Since(started)
	logRequest(sctx, t.Log, request{backend: BackendTempo, kind: "metrics", query: q, start: start, end: end, step: step, took: took, results: len(res), err: err})
	_ = t.Pace.after(sctx, BackendTempo, took, err) // a context ended meanwhile fails the next request
	if err != nil {
		return nil, err
	}
	out := make([]TraceSeries, 0, len(res))
	for _, ms := range res {
		s := TraceSeries{Labels: ms.Labels, Points: make([]Point, 0, len(ms.Samples))}
		for _, p := range ms.Samples {
			s.Points = append(s.Points, Point{T: p.T, V: p.V})
		}
		for _, e := range ms.Exemplars {
			s.TraceIDs = append(s.TraceIDs, e.TraceID)
		}
		out = append(out, s)
	}
	return out, nil
}

// Search returns up to limit traces matching a TraceQL query between start and end.
func (t *Traces) Search(ctx context.Context, q string, start, end time.Time, limit int) ([]TraceHit, error) {
	return cached(t.Cache, end, func() ([]TraceHit, error) {
		if err := t.acquire(ctx); err != nil {
			return nil, err
		}
		defer t.release()
		sctx, span := startSpan(ctx, BackendTempo, "search", q, start, end, 0)
		started := time.Now()
		hits, err := t.api.Search(sctx, q, start, end, limit)
		t.Observe.observe(sctx, BackendTempo, "search", started, len(hits), err)
		endSpan(span, len(hits), err)
		took := time.Since(started)
		logRequest(sctx, t.Log, request{backend: BackendTempo, kind: "search", query: q, start: start, end: end, took: took, results: len(hits), err: err})
		_ = t.Pace.after(sctx, BackendTempo, took, err)
		if err != nil {
			return nil, err
		}
		out := make([]TraceHit, 0, len(hits))
		for _, h := range hits {
			out = append(out, TraceHit{
				TraceID: h.TraceID, RootService: h.RootServiceName, RootName: h.RootTraceName,
				Start: unixNanoString(h.StartUnixNano), Duration: time.Duration(h.DurationMs) * time.Millisecond,
			})
		}
		return out, nil
	}, BackendTempo, "search", q, start, end, limit)
}

func (t *Traces) acquire(ctx context.Context) error {
	select {
	case t.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *Traces) release() { <-t.sem }

func unixNanoString(s string) time.Time {
	var n int64
	if _, err := fmt.Sscan(s, &n); err != nil {
		return time.Time{}
	}
	return time.Unix(0, n)
}
