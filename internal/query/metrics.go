// Package query runs queries against the sources politely: a few at a time, long ranges in chunks, so Detective
// never becomes the load problem on the stack it watches.
package query

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/tracing"
)

// Point is one sample.
type Point struct {
	T time.Time
	V float64
}

// Series is one result series of a range query.
type Series struct {
	Labels map[string]string
	Points []Point
}

// Backends, as an Observer names them: the config's source names.
const (
	BackendPrometheus = "prometheus"
	BackendLoki       = "loki"
)

// Request is one request the query layer sent, as an Observer is told about it.
type Request struct {
	Backend string
	// Kind is range for a metric query, names and series for listing metrics, and logs for log lines.
	Kind string
	// At is when the request was sent, and Took how long it took.
	At   time.Time
	Took time.Duration
	// Results counts series for a metric query and lines for a log query.
	Results int
	Err     error
}

// Observer is told about each request the query layer sends, so the load Detective adds can be measured. ctx is the
// request's, inside its span.
type Observer func(ctx context.Context, r Request)

func (o Observer) observe(ctx context.Context, backend, kind string, started time.Time, results int, err error) {
	if o != nil {
		o(ctx, Request{Backend: backend, Kind: kind, At: started, Took: time.Since(started), Results: results, Err: err})
	}
}

// startSpan starts the span of one request: a query of kind to backend over [start, end].
func startSpan(ctx context.Context, backend, kind, q string, start, end time.Time, step time.Duration) (context.Context, trace.Span) {
	ctx, span := tracing.Start(ctx, "query "+backend)
	if span.IsRecording() {
		span.SetAttributes(tracing.Backend.String(backend), tracing.QueryKind.String(kind), tracing.Query.String(q),
			tracing.QueryStart.String(start.UTC().Format(time.RFC3339)), tracing.QueryEnd.String(end.UTC().Format(time.RFC3339)))
		if step > 0 {
			span.SetAttributes(tracing.QueryStep.String(step.String()))
		}
	}
	return ctx, span
}

// endSpan ends a request's span with what it returned.
func endSpan(span trace.Span, results int, err error) {
	if err == nil {
		span.SetAttributes(tracing.Results.Int(results))
	}
	tracing.Fail(span, err)
	span.End()
}

// slowQuery is how long a query takes before it's logged at DEBUG rather than TRACE.
const slowQuery = 10 * time.Second

// request is one request the query layer sent, for the log.
type request struct {
	backend, kind, query string
	start, end           time.Time
	step                 time.Duration
	took                 time.Duration
	// results counts series for a metric query and lines for a log query.
	results int
	err     error
}

// logRequest logs a request: at TRACE, at DEBUG when it was slow or failed.
func logRequest(ctx context.Context, log *slog.Logger, r request) {
	level, msg := logging.LevelTrace, "query"
	switch {
	case r.err != nil && ctx.Err() == nil:
		level, msg = logging.LevelDebug, "query failed"
	case r.took >= slowQuery:
		level, msg = logging.LevelDebug, "query slow"
	}
	if log == nil || !log.Enabled(ctx, level) {
		return
	}
	attrs := []any{"backend", r.backend, "kind", r.kind, "query", r.query, "from", r.start.UTC(), "to", r.end.UTC(), "duration", r.took}
	if r.step > 0 {
		attrs = append(attrs, "step", r.step)
	}
	if r.err != nil {
		attrs = append(attrs, "err", r.err)
	} else {
		attrs = append(attrs, "results", r.results)
	}
	log.Log(ctx, level, msg, attrs...)
}

// RangeQuerier is the part of Prometheus's API client the query layer uses.
type RangeQuerier interface {
	QueryRange(ctx context.Context, query string, r v1.Range, opts ...v1.Option) (model.Value, v1.Warnings, v1.Infos, error)
}

// Metrics runs PromQL range queries with a concurrency cap, splitting long ranges into chunks.
type Metrics struct {
	api RangeQuerier
	sem chan struct{}
	// MaxPoints caps the points per series in one query. Prometheus refuses more than 11,000.
	MaxPoints int
	// MaxSpan caps the time one query covers, so no single request runs long behind a proxy's timeout.
	MaxSpan time.Duration
	// Observe, when set, is told about each request.
	Observe Observer
	// Log, when set, gets each request at TRACE, and slow or failed ones at DEBUG.
	Log *slog.Logger
	// KeepName keeps each series' metric name in its labels as __name__, which the learned models need to tell series
	// apart and type them. The detectors' queries name their series by the signal instead, so by default it's dropped.
	KeepName bool
	// Pace, when set, has each slot wait after its requests, for a history replay.
	Pace *Pace
	// Cache, when set, answers the requests it has kept and keeps the rest, for a history replay.
	Cache *Cache
}

// NewMetrics returns a query layer over api that runs at most concurrency queries at once.
func NewMetrics(api RangeQuerier, concurrency int) *Metrics {
	return &Metrics{api: api, sem: make(chan struct{}, max(concurrency, 1)), MaxPoints: 10000, MaxSpan: 24 * time.Hour}
}

// Range evaluates q at every step from start to end inclusive, in chunks. Series are merged across chunks.
func (m *Metrics) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]Series, error) {
	return m.RangeLookback(ctx, q, start, end, step, 0)
}

// RangeLookback is Range with its own lookback: how long the store repeats a series' last sample when no newer one
// comes, five minutes unless it's told otherwise. 0 leaves it to the store, as does a store that doesn't know the
// parameter.
func (m *Metrics) RangeLookback(ctx context.Context, q string, start, end time.Time, step, lookback time.Duration) ([]Series, error) {
	if step <= 0 {
		return nil, fmt.Errorf("query: step must be positive, got %s", step)
	}
	span := min(m.MaxSpan, time.Duration(m.MaxPoints-1)*step)
	span = span / step * step
	merged := map[string]*Series{}
	for chunkStart := start; !chunkStart.After(end); chunkStart = chunkStart.Add(span + step) {
		chunkEnd := chunkStart.Add(span)
		if chunkEnd.After(end) {
			chunkEnd = end
		}
		r := v1.Range{Start: chunkStart, End: chunkEnd, Step: step}
		key := []any{BackendPrometheus, "range", q, r.Start, r.End, r.Step, m.KeepName}
		if lookback > 0 {
			key = append(key, lookback)
		}
		part, err := cached(m.Cache, chunkEnd, func() ([]cachedSeries, error) { return m.chunk(ctx, q, r, lookback) }, key...)
		if err != nil {
			return nil, err
		}
		for _, s := range part {
			s.mergeInto(merged)
		}
	}
	out := make([]Series, 0, len(merged))
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, *merged[k])
	}
	return out, nil
}

// chunk runs one chunk of a range query.
func (m *Metrics) chunk(ctx context.Context, q string, r v1.Range, lookback time.Duration) ([]cachedSeries, error) {
	v, err := m.rangeOnce(ctx, q, r, lookback)
	if err != nil {
		return nil, err
	}
	mat, ok := v.(model.Matrix)
	if !ok {
		return nil, fmt.Errorf("query: expected a range vector, got %s", v.Type())
	}
	out := make([]cachedSeries, 0, len(mat))
	for _, ss := range mat {
		points := make([]Point, len(ss.Values))
		for i, p := range ss.Values {
			points[i] = Point{T: p.Timestamp.Time(), V: float64(p.Value)}
		}
		out = append(out, newCachedSeries(ss.Metric.String(), labelMap(ss.Metric, m.KeepName), points))
	}
	return out, nil
}

func (m *Metrics) rangeOnce(ctx context.Context, q string, r v1.Range, lookback time.Duration) (model.Value, error) {
	var opts []v1.Option
	if lookback > 0 {
		opts = append(opts, v1.WithLookbackDelta(lookback))
	}
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-m.sem }()
	ctx, span := startSpan(ctx, BackendPrometheus, "range", q, r.Start, r.End, r.Step)
	started := time.Now()
	v, _, _, err := m.api.QueryRange(ctx, q, r, opts...)
	results := 0
	if mat, ok := v.(model.Matrix); ok {
		results = len(mat)
	}
	m.Observe.observe(ctx, BackendPrometheus, "range", started, results, err)
	endSpan(span, results, err)
	took := time.Since(started)
	logRequest(ctx, m.Log, request{
		backend: BackendPrometheus, kind: "range", query: q, start: r.Start, end: r.End, step: r.Step,
		took: took, results: results, err: err,
	})
	_ = m.Pace.after(ctx, BackendPrometheus, took, err) // a context ended meanwhile fails the next request
	return v, err
}

func labelMap(m model.Metric, keepName bool) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k == model.MetricNameLabel && !keepName {
			continue
		}
		out[string(k)] = string(v)
	}
	return out
}
