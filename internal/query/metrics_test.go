package query_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/api"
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
	m.Observe = func(_ context.Context, r query.Request) {
		if r.Backend == query.BackendPrometheus && r.Kind == "range" && r.Err == nil {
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
	m.KeepName = true
	if named, err := m.Range(context.Background(), "x", start, start, time.Minute); err != nil || len(named) != 1 || named[0].Labels["__name__"] != "x" {
		t.Errorf("with KeepName: %+v, %v; want the series named x", named, err)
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

// catalogue lists two metrics, and one more series of up than SeriesLabels keeps.
type catalogue struct {
	counting
}

func (c *catalogue) LabelValues(_ context.Context, label string, _ []string, _, _ time.Time, _ ...v1.Option) (model.LabelValues, v1.Warnings, v1.Infos, error) {
	if label != "__name__" {
		return nil, nil, nil, nil
	}
	return model.LabelValues{"up", "node_load1"}, nil, nil, nil
}

func (c *catalogue) Series(_ context.Context, _ []string, _, _ time.Time, opts ...v1.Option) ([]model.LabelSet, v1.Warnings, v1.Infos, error) {
	var sets []model.LabelSet
	for i := range query.ListLimit + 1 {
		sets = append(sets, model.LabelSet{"__name__": "up", "host": model.LabelValue(fmt.Sprintf("h%04d", i))})
	}
	return sets, nil, nil, nil
}

func TestCatalogue(t *testing.T) {
	m := query.NewMetrics(&catalogue{}, 1)
	var kinds []string
	m.Observe = func(_ context.Context, r query.Request) { kinds = append(kinds, r.Kind) }
	ctx, now := context.Background(), time.Unix(1_000_000, 0)
	names, err := m.Names(ctx, []string{`{host="a"}`}, now.Add(-time.Hour), now)
	if err != nil || len(names) != 2 || names[0] != "node_load1" {
		t.Errorf("names = %v, %v; want them sorted", names, err)
	}
	// A server that ignores the limit returns everything: the extra series are dropped and reported.
	series, more, err := m.SeriesLabels(ctx, []string{"up"}, now.Add(-time.Hour), now)
	if err != nil || len(series) != query.ListLimit || !more || series[0]["__name__"] != "up" || series[1]["host"] != "h0001" {
		t.Errorf("%d series, more %v, %v", len(series), more, err)
	}
	if len(kinds) != 2 || kinds[0] != "names" || kinds[1] != "series" {
		t.Errorf("observed %v", kinds)
	}
	if _, err := query.NewMetrics(&counting{}, 1).Names(ctx, nil, now, now); err == nil {
		t.Error("a client that can't list metrics: no error")
	}
}

// TestRangeLookback: the lookback reaches the store, a range without one asks for none, and the replay cache keeps
// their answers apart.
func TestRangeLookback(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.FormValue("lookback_delta"))
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"n":"%d"},"values":[[1000000,"1"]]}]}}`, len(asked))
	}))
	defer srv.Close()
	client, err := api.NewClient(api.Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	m := query.NewMetrics(v1.NewAPI(client), 1)
	start := time.Unix(1_000_000, 0)
	if m.Cache, err = query.NewCache(t.TempDir(), srv.URL, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		plain, err := m.Range(t.Context(), "up", start, start, time.Minute)
		if err != nil || len(plain) != 1 || plain[0].Labels["n"] != "1" {
			t.Errorf("without a lookback: %+v, %v; want the first request's answer", plain, err)
		}
		short, err := m.RangeLookback(t.Context(), "up", start, start, time.Minute, 150*time.Second)
		if err != nil || len(short) != 1 || short[0].Labels["n"] != "2" {
			t.Errorf("with a lookback: %+v, %v; want the second request's answer", short, err)
		}
	}
	if len(asked) != 2 || asked[0] != "" || asked[1] == "" {
		t.Fatalf("asked with lookbacks %q, want none, then one", asked)
	}
	if d, err := model.ParseDuration(asked[1]); err != nil || time.Duration(d) != 150*time.Second {
		if s, err := strconv.ParseFloat(asked[1], 64); err != nil || s != 150 {
			t.Errorf("lookback_delta = %q, want 150 s", asked[1])
		}
	}
}
