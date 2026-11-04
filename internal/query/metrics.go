// Package query runs queries against the sources politely: a few at a time, long ranges in chunks, so Detective
// never becomes the load problem on the stack it watches.
package query

import (
	"context"
	"fmt"
	"sort"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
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

// Observer is told about each request the query layer sends, so the load Detective adds can be measured.
type Observer func(backend string, took time.Duration, err error)

func (o Observer) observe(backend string, started time.Time, err error) {
	if o != nil {
		o(backend, time.Since(started), err)
	}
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
}

// NewMetrics returns a query layer over api that runs at most concurrency queries at once.
func NewMetrics(api RangeQuerier, concurrency int) *Metrics {
	return &Metrics{api: api, sem: make(chan struct{}, max(concurrency, 1)), MaxPoints: 10000, MaxSpan: 24 * time.Hour}
}

// Range evaluates q at every step from start to end inclusive, in chunks. Series are merged across chunks.
func (m *Metrics) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]Series, error) {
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
		v, err := m.rangeOnce(ctx, q, v1.Range{Start: chunkStart, End: chunkEnd, Step: step})
		if err != nil {
			return nil, err
		}
		mat, ok := v.(model.Matrix)
		if !ok {
			return nil, fmt.Errorf("query: expected a range vector, got %s", v.Type())
		}
		for _, ss := range mat {
			key := ss.Metric.String()
			s := merged[key]
			if s == nil {
				s = &Series{Labels: labelMap(ss.Metric)}
				merged[key] = s
			}
			for _, p := range ss.Values {
				s.Points = append(s.Points, Point{T: p.Timestamp.Time(), V: float64(p.Value)})
			}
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

func (m *Metrics) rangeOnce(ctx context.Context, q string, r v1.Range) (model.Value, error) {
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-m.sem }()
	started := time.Now()
	v, _, _, err := m.api.QueryRange(ctx, q, r)
	m.Observe.observe(BackendPrometheus, started, err)
	return v, err
}

func labelMap(m model.Metric) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k == model.MetricNameLabel {
			continue
		}
		out[string(k)] = string(v)
	}
	return out
}
