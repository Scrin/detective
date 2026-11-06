package query_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/query"
)

// counting answers every range query with one series whose value is the sample's Unix time, and records the ranges.
type counting struct{ ranges []v1.Range }

func (c *counting) QueryRange(_ context.Context, _ string, r v1.Range, _ ...v1.Option) (model.Value, v1.Warnings, v1.Infos, error) {
	c.ranges = append(c.ranges, r)
	ss := &model.SampleStream{Metric: model.Metric{"__name__": "x", "host": "a"}}
	for t := r.Start; !t.After(r.End); t = t.Add(r.Step) {
		ss.Values = append(ss.Values, model.SamplePair{Timestamp: model.TimeFromUnixNano(t.UnixNano()), Value: model.SampleValue(t.Unix())})
	}
	return model.Matrix{ss}, nil, nil, nil
}

func TestRangeChunks(t *testing.T) {
	api := &counting{}
	m := query.NewMetrics(api, 2)
	m.MaxPoints = 100
	var observed atomic.Int32
	m.Observe = func(_ context.Context, backend string, _ time.Duration, err error) {
		if backend == query.BackendPrometheus && err == nil {
			observed.Add(1)
		}
	}
	start := time.Unix(1_000_000, 0)
	end := start.Add(250 * time.Minute)
	got, err := m.Range(context.Background(), "x", start, end, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(api.ranges) != 3 || observed.Load() != 3 {
		t.Errorf("queried %d chunks and observed %d, want 3: %+v", len(api.ranges), observed.Load(), api.ranges)
	}
	if len(got) != 1 || got[0].Labels["host"] != "a" || got[0].Labels["__name__"] != "" {
		t.Fatalf("series = %+v", got)
	}
	pts := got[0].Points
	if len(pts) != 251 {
		t.Fatalf("got %d points, want 251", len(pts))
	}
	for i := 1; i < len(pts); i++ {
		if pts[i].T.Sub(pts[i-1].T) != time.Minute {
			t.Fatalf("gap or overlap between %s and %s", pts[i-1].T, pts[i].T)
		}
	}
}
