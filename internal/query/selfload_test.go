package query_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/query"
)

// selfStore answers the queries that rebuild Detective's load with fixed series, picked by the metric they read, and
// records the queries and their ranges.
type selfStore struct {
	series  map[string][]query.Series
	queries []string
	ranges  [][2]time.Time
}

func (s *selfStore) Range(_ context.Context, q string, start, end time.Time, _ time.Duration) ([]query.Series, error) {
	s.queries = append(s.queries, q)
	s.ranges = append(s.ranges, [2]time.Time{start, end})
	for _, k := range []string{
		"process_start_time_seconds", "detective_last_evaluation", `result="error"`, "detective_queries_total",
		"duration_seconds_sum", "log_lines_read",
	} {
		if strings.Contains(q, k) {
			return s.series[k], nil
		}
	}
	return nil, nil
}

func pt(t time.Time, v float64) query.Point { return query.Point{T: t, V: v} }

func unix(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// TestLoadFromMetrics rebuilds a start and the minutes after it from Detective's own metrics: the latest process's
// start, the first evaluation after it as ready, and a minute's counts from the rate that ends with it.
func TestLoadFromMetrics(t *testing.T) {
	at := time.Date(2026, 11, 10, 10, 5, 30, 0, time.UTC)
	before := time.Date(2026, 11, 9, 8, 0, 0, 0, time.UTC) // the previous process
	started := time.Date(2026, 11, 10, 10, 0, 30, 500e6, time.UTC)
	m := func(hhmm string) time.Time {
		tm, _ := time.Parse("15:04", hhmm)
		return time.Date(2026, 11, 10, tm.Hour(), tm.Minute(), 0, 0, time.UTC)
	}
	s := &selfStore{series: map[string][]query.Series{
		"process_start_time_seconds": {{Points: []query.Point{pt(m("09:59"), unix(before)), pt(m("10:01"), unix(started)), pt(m("10:05"), unix(started))}}},
		"detective_last_evaluation": {{Points: []query.Point{
			pt(m("09:59"), unix(m("09:58"))),                     // the previous process
			pt(m("10:01"), unix(started.Add(time.Second))),       // set at the start: not ready yet
			pt(m("10:03"), unix(m("10:02").Add(40*time.Second))), // the first evaluation
			pt(m("10:04"), unix(m("10:03").Add(5*time.Second))),
		}}},
		"detective_queries_total": {
			{Labels: map[string]string{"backend": "prometheus"}, Points: []query.Point{pt(m("10:01"), 600), pt(m("10:02"), 30), pt(m("10:03"), 0), pt(m("10:04"), math.NaN())}},
			{Labels: map[string]string{"backend": "loki"}, Points: []query.Point{pt(m("10:01"), 12.4)}},
		},
		`result="error"`:       {{Labels: map[string]string{"backend": "loki"}, Points: []query.Point{pt(m("10:02"), 2)}}},
		"duration_seconds_sum": {{Labels: map[string]string{"backend": "prometheus"}, Points: []query.Point{pt(m("10:01"), 90.5)}}},
		"log_lines_read":       {{Points: []query.Point{pt(m("10:01"), 5000.4)}}},
	}}

	v, ok, err := query.LoadFromMetrics(context.Background(), s, at.Add(-48*time.Hour), at, 2*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ok %v, err %v", ok, err)
	}
	if !v.Started.Equal(started) || !v.Ready.Equal(m("10:02").Add(40*time.Second)) {
		t.Errorf("started %s, ready %s", v.Started, v.Ready)
	}
	if len(v.Minutes) != 2 || !v.Since.Equal(m("10:00")) {
		t.Fatalf("since %s, minutes %+v", v.Since, v.Minutes)
	}
	first, second := v.Minutes[0], v.Minutes[1]
	if p, l := first.Backends["prometheus"], first.Backends["loki"]; !first.At.Equal(m("10:00")) || p.Requests != 600 ||
		p.Busy != 90500*time.Millisecond || l.Requests != 12 || l.Lines != 5000 {
		t.Errorf("first minute %+v", first)
	}
	if !second.At.Equal(m("10:01")) || second.Backends["prometheus"].Requests != 30 || second.Backends["loki"].Errors != 2 {
		t.Errorf("second minute %+v", second)
	}
	for i, q := range s.queries {
		if strings.Contains(q, "rate(") && !strings.Contains(q, "[2m]") {
			t.Errorf("query %q doesn't use the 2m window", q)
		}
		if r := s.ranges[i]; !r[0].Equal(at.Add(-48*time.Hour).Truncate(time.Minute)) || !r[1].Equal(m("10:05")) {
			t.Errorf("query %q ran over %s to %s", q, r[0], r[1])
		}
	}
	if !strings.Contains(s.queries[0], "and on (job, instance) detective_build_info") {
		t.Errorf("the start isn't limited to Detective's processes: %s", s.queries[0])
	}

	// A view narrows the minutes as Load.View does.
	if n := v.View(m("10:01"), m("10:04")); len(n.Minutes) != 1 || !n.Minutes[0].At.Equal(m("10:01")) || !n.Started.Equal(started) {
		t.Errorf("view %+v", n)
	}

	// Without Detective's metrics, there's nothing to rebuild.
	if _, ok, err := query.LoadFromMetrics(context.Background(), &selfStore{}, at.Add(-time.Hour), at, 2*time.Minute); ok || err != nil {
		t.Errorf("ok %v, err %v without metrics", ok, err)
	}
}
