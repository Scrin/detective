package query

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
)

// CatalogueQuerier is the part of Prometheus's API client that lists what exists.
type CatalogueQuerier interface {
	LabelValues(ctx context.Context, label string, matches []string, start, end time.Time, opts ...v1.Option) (model.LabelValues, v1.Warnings, v1.Infos, error)
	Series(ctx context.Context, matches []string, start, end time.Time, opts ...v1.Option) ([]model.LabelSet, v1.Warnings, v1.Infos, error)
}

// ListLimit caps the series SeriesLabels returns. It's a constant, untyped, so it serves as the API's uint64 limit
// and as an int count without a conversion that could overflow.
const ListLimit = 2000

// errNoCatalogue is returned when the API client can't list metrics.
var errNoCatalogue = errors.New("this metrics source can't list metrics")

// Names returns the metric names of the series that match any of matchers between start and end, sorted.
func (m *Metrics) Names(ctx context.Context, matchers []string, start, end time.Time) ([]string, error) {
	api, ok := m.api.(CatalogueQuerier)
	if !ok {
		return nil, errNoCatalogue
	}
	var vs model.LabelValues
	err := m.once(ctx, "names", strings.Join(matchers, " or "), start, end, func(ctx context.Context) (int, error) {
		var err error
		vs, _, _, err = api.LabelValues(ctx, model.MetricNameLabel, matchers, start, end)
		return len(vs), err
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, string(v))
	}
	slices.Sort(out)
	return out, nil
}

// LabelValues returns the values label has in the series that match any of matchers between start and end; in every
// series when there are no matchers.
func (m *Metrics) LabelValues(ctx context.Context, label string, matchers []string, start, end time.Time) ([]string, error) {
	api, ok := m.api.(CatalogueQuerier)
	if !ok {
		return nil, errNoCatalogue
	}
	var vs model.LabelValues
	err := m.once(ctx, "label_values", label+" "+strings.Join(matchers, " or "), start, end, func(ctx context.Context) (int, error) {
		var err error
		vs, _, _, err = api.LabelValues(ctx, label, matchers, start, end)
		return len(vs), err
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, string(v))
	}
	return out, nil
}

// SeriesLabels returns the labels, the metric name among them, of up to ListLimit series that match any of matchers
// between start and end, and whether there were more.
func (m *Metrics) SeriesLabels(ctx context.Context, matchers []string, start, end time.Time) ([]map[string]string, bool, error) {
	api, ok := m.api.(CatalogueQuerier)
	if !ok {
		return nil, false, errNoCatalogue
	}
	var sets []model.LabelSet
	err := m.once(ctx, "series", strings.Join(matchers, " or "), start, end, func(ctx context.Context) (int, error) {
		var err error
		// One more than the limit tells whether there were more. A server that ignores the limit returns them all.
		sets, _, _, err = api.Series(ctx, matchers, start, end, v1.WithLimit(ListLimit+1))
		return len(sets), err
	})
	if err != nil {
		return nil, false, err
	}
	more := len(sets) > ListLimit
	sets = sets[:min(len(sets), ListLimit)]
	out := make([]map[string]string, 0, len(sets))
	for _, s := range sets {
		l := make(map[string]string, len(s))
		for k, v := range s {
			l[string(k)] = string(v)
		}
		out = append(out, l)
	}
	return out, more, nil
}

// once runs one request of kind under the concurrency cap, in a span, observed and logged. do returns how many
// results it got.
func (m *Metrics) once(ctx context.Context, kind, q string, start, end time.Time, do func(context.Context) (int, error)) error {
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.sem }()
	ctx, span := startSpan(ctx, BackendPrometheus, kind, q, start, end, 0)
	started := time.Now()
	results, err := do(ctx)
	m.Observe.observe(ctx, BackendPrometheus, kind, started, results, err)
	endSpan(span, results, err)
	logRequest(ctx, m.Log, request{
		backend: BackendPrometheus, kind: kind, query: q, start: start, end: end, took: time.Since(started), results: results, err: err,
	})
	return err
}
