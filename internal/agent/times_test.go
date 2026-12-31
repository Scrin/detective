package agent_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
)

// steps answers every query with one series that has these values, one at each step.
type steps []float64

func (s steps) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	var ps []query.Point
	for at := start; !at.After(end); at = at.Add(step) {
		ps = append(ps, query.Point{T: at, V: s[min(len(ps), len(s)-1)]})
	}
	return []query.Series{{Labels: map[string]string{"host": "web1"}, Points: ps}}, nil
}

// TestPointsInTime: a metric whose value is a point in time is written as that time, wherever triage reads its values. A
// number of the same size that isn't one, such as bytes, and a duration are written as before.
func TestPointsInTime(t *testing.T) {
	loc := time.FixedZone("EET", 2*3600)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	was, boot := time.Date(2026, 2, 15, 15, 13, 9, 0, time.UTC), time.Date(2026, 12, 8, 23, 45, 7, 0, time.UTC)
	tools := func(v steps) *agent.Tools {
		return &agent.Tools{Sources: detect.Sources{Metrics: v}, Now: func() time.Time { return now }, Location: loc}
	}
	unix := steps{float64(was.Unix()), float64(boot.Unix())}
	for _, tc := range []struct {
		query string
		v     steps
		want  string
	}{
		{"node_boot_time_seconds", unix, "min 2026-02-15T17:13+02:00, median 2026-12-09T01:45+02:00, max 2026-12-09T01:45+02:00: 2026-02-15T17:13+02:00 2026-12-09T01:45+02:00×"},
		{`max by (host) (container_start_time_seconds{name="api"})`, unix, " 2026-12-09T01:45+02:00×"},
		{"probe_ssl_earliest_cert_expiry", steps{float64(now.Add(60 * 24 * time.Hour).Unix())}, ": 2027-02-07T14:00+02:00×"},
		{"prometheus_tsdb_head_max_time", steps{float64(boot.UnixMilli())}, ": 2026-12-09T01:45+02:00×"},
		{"time() - node_boot_time_seconds", steps{43200}, ": 43200×"},
		{"probe_dns_lookup_time_seconds", steps{0.25}, ": 0.25×"},
		{"node_memory_MemFree_bytes", unix, ": 1771000000 1797000000×"},
	} {
		got, err := tools(tc.v).Call(t.Context(), "query_metrics", fmt.Appendf(nil, `{"query": %q, "hours": 1}`, tc.query))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: no %q in\n%s", tc.query, tc.want, got)
		}
	}

	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := detect.Signal{
		ID: "s", Detector: config.DetectorDeviation, Name: "boot", Source: inventory.SourceMetrics, Query: "node_boot_time_seconds",
		Labels: map[string]string{"host": "web1"}, Start: now.Add(-time.Hour), Summary: "boot time moved",
		Series: []detect.SeriesNote{{Query: `node_boot_time_seconds{host="web1"}`, Kind: "gauge", Level: true, Value: unix[1], Lo: unix[0], Hi: unix[0], Since: boot}},
	}
	b := &agent.Builder{Redact: red, Location: loc, Sources: detect.Sources{Metrics: unix}}
	c := correlate.Candidate{ID: "c", Start: s.Start, Signals: []detect.Signal{s}}
	seen := map[string]string{}
	for _, it := range b.Build(t.Context(), c, nil, now).Items {
		seen[it.Kind] += it.Text
	}
	if want := "min 2026-02-15T17:13+02:00, median 2026-12-09T01:45+02:00, max 2026-12-09T01:45+02:00\n"; !strings.Contains(seen["series"], want) {
		t.Errorf("the series: no %q in\n%s", want, seen["series"])
	}
	s.Detector = "metricml"
	c.Signals = []detect.Signal{s}
	seen = map[string]string{}
	for _, it := range b.Build(t.Context(), c, nil, now).Items {
		seen[it.Kind] += it.Text
	}
	if want := "now 2026-12-09T01:45+02:00, usually 2026-02-15T17:13+02:00 to 2026-02-15T17:13+02:00"; !strings.Contains(seen["learned"], want) {
		t.Errorf("the learned item: no %q in\n%s", want, seen["learned"])
	}
}
