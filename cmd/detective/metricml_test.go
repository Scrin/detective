package main

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
)

func TestSelectorFlags(t *testing.T) {
	var s selectorFlags
	for _, ok := range []string{
		`{job="node"}`, `node_load1`, `{__name__=~"node_.+", job="node"}`,
		`{job="node-exporter", __name__=~"node_(cpu|memory|disk)_.+"}`, `{path=~"[a-z]+\"(x)"}`, "{path=~`[(]`}",
	} {
		if err := s.Set(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "rate(x[5m])", `sum by (job) (up)`, `x{job="a"}[5m]`, `{job="a}`, `rate({job="(a)"}[5m])`} {
		if err := s.Set(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRollupFlags(t *testing.T) {
	var r rollupFlags
	if err := r.Set("share=0.5 min=3, hold=10m after=30m ratio=8"); err != nil {
		t.Fatal(err)
	}
	if err := r.Set(""); err != nil {
		t.Fatal(err)
	}
	want := metricml.DefaultRollup()
	want.Share, want.MinAnomalous, want.Hold, want.EscapeAfter, want.EscapeRatio = 0.5, 3, 10*time.Minute, 30*time.Minute, 8
	if len(r.cfgs) != 2 || r.cfgs[0] != want || r.cfgs[1] != metricml.DefaultRollup() || r.labels[1] != "default" {
		t.Errorf("parsed %+v as %v", r.cfgs, r.labels)
	}
	for _, bad := range []string{"share=2", "min=x", "hold", "speed=3"} {
		if err := r.Set(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestReadFindings reads findings as psql exports them from a store, one JSON a line, with their feedback.
func TestReadFindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "findings.jsonl")
	lines := `{"id": "c1", "short": "abc123", "start": "2026-11-14T10:00:00Z", "entity": {"host": "h1"}, "feedback": "useful"}` + "\n\n" +
		`{"id": "c2", "start": "2026-11-15T10:00:00Z", "entity": {"host": "h2"}}` + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	fs, err := readFindings(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 2 || fs[0].Feedback != "useful" || fs[0].Entity["host"] != "h1" || fs[1].Feedback != "" {
		t.Errorf("read %+v", fs)
	}
	if err := os.WriteFile(path, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readFindings(path); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Errorf("a bad line: %v, want its line number", err)
	}
}

// counted answers every range query with one series of two points, and counts the queries.
type counted struct{ calls int }

func (c *counted) Range(_ context.Context, q string, start, _ time.Time, step time.Duration) ([]query.Series, error) {
	c.calls++
	return []query.Series{{Labels: map[string]string{"__name__": q}, Points: []query.Point{{T: start, V: 1.5}, {T: start.Add(step), V: math.NaN()}}}}, nil
}

// TestReplayCache: the second read of the same query, range and step comes from disk, the same as the first; any
// other reads the source.
func TestReplayCache(t *testing.T) {
	src := &counted{}
	c := &replayCache{src: src, dir: t.TempDir()}
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	first, err := c.Range(t.Context(), "up", start, start.Add(time.Hour), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.Range(t.Context(), "up", start, start.Add(time.Hour), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if src.calls != 1 || c.hits != 1 || c.misses != 1 {
		t.Errorf("%d reads of the source, %d hits, %d misses; want 1, 1, 1", src.calls, c.hits, c.misses)
	}
	if len(again) != 1 || again[0].Labels["__name__"] != "up" || len(again[0].Points) != 2 || !again[0].Points[1].T.Equal(first[0].Points[1].T) ||
		again[0].Points[0].V != 1.5 || !math.IsNaN(again[0].Points[1].V) {
		t.Errorf("from the cache %+v, want %+v", again, first)
	}
	if _, err := c.Range(t.Context(), "up", start, start.Add(time.Hour), 30*time.Second); err != nil || src.calls != 2 {
		t.Errorf("another step: %v, %d reads of the source, want 2", err, src.calls)
	}
}

// TestReplayText renders a replay's report: the totals, a job, a family, the signals at each share under both
// rules, and the events with and without a signal under each.
func TestReplayText(t *testing.T) {
	from := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	ent := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "h1"}}
	sig := detect.Signal{ID: "metricml/queue/host=h1", Name: "queue", Entity: ent, Start: from.Add(60 * time.Hour), End: from.Add(61 * time.Hour), Score: 7}
	sig2 := detect.Signal{ID: "metricml/queue/host=h1", Name: "queue", Entity: ent, Start: from.Add(80 * time.Hour), End: from.Add(80*time.Hour + 20*time.Minute), Score: 3}
	rep := &metricml.ReplayReport{
		From: from, To: from.Add(96 * time.Hour), CountFrom: from.Add(48 * time.Hour), Step: time.Minute,
		Totals: metricml.Totals{Series: 1, Models: 18, Trained: 30},
		Series: []metricml.SeriesReport{{
			Labels: map[string]string{"__name__": "queue", "job": "app", "host": "h1"}, Family: "queue", Kind: "gauge",
			Models: 18, SeriesStats: metricml.SeriesStats{
				Scored: 2880, KMeans: 12, Level: 30, Anomalous: 60, TrimmedKMeans: 24, TrimmedLevel: 30, TrimmedAnomalous: 90,
			},
		}},
		Signals:        [][]detect.Signal{{sig}, nil},
		TrimmedSignals: [][]detect.Signal{{sig, sig2}, {sig}},
	}
	events := []metricml.Event{
		{At: sig.Start.Add(5 * time.Minute), Scope: "h1", Kind: "alert", Name: "QueueHigh"},
		{At: from.Add(80 * time.Hour), Scope: "h1", Kind: "finding", Name: "abc123", Label: "useful", Detail: "disk filling"},
	}
	out := replayOutput{
		Report: rep, Rollups: []string{"default", "share=0.5"}, Window: 30 * time.Minute,
		Matches: metricml.MatchEvents(events, rep.Signals[0], 30*time.Minute), TrimmedMatches: metricml.MatchEvents(events, rep.TrimmedSignals[0], 30*time.Minute),
	}
	var b bytes.Buffer
	if err := out.writeText(&b, time.UTC); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 series modelled", "0.42% / 0.83%", "1.04% / 1.04%", "2.08% / 3.12%", "queue{host=\"h1\", job=\"app\"}",
		"1 / 1 of 1 alert episodes", "0 / 1 of 1 findings", "Families where the rules differ most", "findings useful",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
	lines := map[string]string{}
	for _, l := range strings.Split(b.String(), "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			lines[f[0]+" "+f[len(f)-1]] = strings.Join(f, " ")
		}
	}
	for key, want := range map[string]string{
		"default 0":        "default 1 / 2 0.5 / 1.0 60 / 60 1 / 1 0 / 0",
		"share=0.5 0":      "share=0.5 0 / 1 0.0 / 0.5 0 / 60 0 / 1 0 / 0",
		"2026-11-12 queue": "2026-11-12 12:05:00 alert h1 QueueHigh queue queue",
		"2026-11-13 queue": "2026-11-13 08:00:00 finding h1 abc123 useful (disk filling) - queue",
	} {
		if lines[key] != want {
			t.Errorf("line %q, want %q", lines[key], want)
		}
	}
}
