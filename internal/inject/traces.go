package inject

import (
	"context"
	"sort"
	"time"

	"github.com/Scrin/detective/internal/query"
)

// traceSource answers the trace detector's query from w's trace errors, as Tempo's TraceQL metrics would: a series by
// service, span name and message, a point a step from start to end, each covering the step that ends at its time.
type traceSource struct{ w *World }

func (t traceSource) Metrics(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.TraceSeries, error) {
	by := map[[3]string]*query.TraceSeries{}
	for _, e := range t.w.TraceErrors {
		at := start.Add(e.At.Sub(start)/step*step + step) // the step that ends after the minute it's in
		if e.At.Before(start.Add(-step)) || at.After(end) {
			continue
		}
		k := [3]string{e.Service, e.Name, e.Message}
		s := by[k]
		if s == nil {
			s = &query.TraceSeries{Labels: map[string]string{"resource.service.name": e.Service, "name": e.Name, "statusMessage": e.Message}}
			by[k] = s
		}
		if n := len(s.Points); n > 0 && s.Points[n-1].T.Equal(at) {
			s.Points[n-1].V += e.N
			continue
		}
		s.Points = append(s.Points, query.Point{T: at, V: e.N})
	}
	out := make([]query.TraceSeries, 0, len(by))
	for _, s := range by {
		sort.Slice(s.Points, func(i, j int) bool { return s.Points[i].T.Before(s.Points[j].T) })
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Labels["name"]+out[i].Labels["statusMessage"] < out[j].Labels["name"]+out[j].Labels["statusMessage"]
	})
	return out, nil
}

func (traceSource) Search(context.Context, string, time.Time, time.Time, int) ([]query.TraceHit, error) {
	return nil, nil
}
