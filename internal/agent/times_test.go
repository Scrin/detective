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

// pages holds log lines, oldest first, and stops at the limit as query.Logs does.
type pages []query.LogLine

func (p pages) Lines(_ context.Context, _ string, start, end time.Time, limit int) (out []query.LogLine, truncated bool, err error) {
	for _, l := range p {
		if l.T.Before(start) || !l.T.Before(end) {
			continue
		}
		if out = append(out, l); len(out) == limit {
			return out, true, nil
		}
	}
	return out, false, nil
}

// TestQueryLogsSaysWhen: each template says when its lines came, so a failure at each of a few restarts doesn't read as
// one that lasted from the first to the last, and an answer cut at its limit says how far it got.
func TestQueryLogsSaysWhen(t *testing.T) {
	loc := time.FixedZone("EET", 2*3600)
	end := time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC) // 01:00 the next day there
	ask := func(minutes int, lines pages) string {
		t.Helper()
		tools := &agent.Tools{Lines: lines, Scopes: []config.Scope{{Name: "proxy", Logs: `{container_name="proxy"}`}}, Now: func() time.Time { return end }, Location: loc}
		out, err := tools.Call(t.Context(), "query_logs", fmt.Appendf(nil, `{"scope": "proxy", "minutes": %d}`, minutes))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// at is n lines a second apart, from ago before the end.
	at := func(ago time.Duration, n int) pages {
		var ls pages
		for i := range n {
			ls = append(ls, query.LogLine{T: end.Add(-ago + time.Duration(i)*time.Second), Line: "upstream connection refused"})
		}
		return ls
	}
	join := func(ps ...pages) (all pages) {
		for _, p := range ps {
			all = append(all, p...)
		}
		return all
	}
	var often []pages
	for i := range 20 { // a line every 5 minutes, but for a pause from 00:15 to 00:30
		if i < 11 || i > 12 {
			often = append(often, at(100*time.Minute-time.Duration(i)*5*time.Minute, 1))
		}
	}
	for _, tc := range []struct {
		what    string
		minutes int
		lines   pages
		want    []string
	}{
		{"three restarts", 180, join(at(150*time.Minute, 30), at(100*time.Minute, 90), at(20*time.Minute, 5)), []string{
			"125 lines in the last 180 minutes, from 2026-12-08 22:00 to 2026-12-09 01:00 EET, 1 templates",
			"in runs of lines at most 3m0s apart:", "\n   in 3 runs: 22:30 (30), 23:20–23:21 (90), 00:40 (5)\n",
		}},
		{"one that lasts", 60, at(50*time.Minute, 1200), []string{"from 00:00 to 01:00 EET", "at most 1m0s apart:", "\n   00:10–00:29\n"}},
		{"a single line", 60, at(30*time.Minute, 1), []string{"\n   00:30\n"}},
		{"more runs than are listed", 120, join(often...), []string{"\n   23:20–00:55, in 18 runs; the longest quiet 00:10–00:25\n"}},
		{"cut", 60, at(50*time.Minute, 2500), []string{"2000 lines in the last 60 minutes, from 00:00 to 01:00 EET (only the first 2000, up to 00:43;", "\n   00:10–00:43\n"}},
	} {
		got := ask(tc.minutes, tc.lines)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: no %q in\n%s", tc.what, want, got)
			}
		}
	}
}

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
