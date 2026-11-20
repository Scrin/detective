package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/metricml"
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
				Scored: 2880, KMeans: 12, Level: 30, Anomalous: 60, P99KMeans: 24, P99Level: 30, P99Anomalous: 90,
			},
		}},
		Signals:    [][]detect.Signal{{sig}, nil},
		P99Signals: [][]detect.Signal{{sig, sig2}, {sig}},
	}
	events := []metricml.Event{
		{At: sig.Start.Add(5 * time.Minute), Scope: "h1", Kind: "alert", Name: "QueueHigh"},
		{At: from.Add(80 * time.Hour), Scope: "h1", Kind: "finding", Name: "abc123", Detail: "useful: disk filling"},
	}
	out := replayOutput{
		Report: rep, Shares: []float64{0.3, 0.5}, Window: 30 * time.Minute,
		Matches: metricml.MatchEvents(events, rep.Signals[0], 30*time.Minute), P99Matches: metricml.MatchEvents(events, rep.P99Signals[0], 30*time.Minute),
	}
	var b bytes.Buffer
	if err := out.writeText(&b, time.UTC); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 series modelled", "0.42% / 0.83%", "1.04% / 1.04%", "2.08% / 3.12%", "queue{host=\"h1\", job=\"app\"}",
		"1 / 1 of 1 alert episodes", "0 / 1 of 1 labelled findings", "Families where the rules differ most",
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
		"0.30 60":          "0.30 1 / 2 0.5 / 1.0 60 / 60",
		"0.50 60":          "0.50 0 / 1 0.0 / 0.5 0 / 60",
		"2026-11-12 queue": "2026-11-12 12:05:00 alert h1 QueueHigh queue queue",
		"2026-11-13 queue": "2026-11-13 08:00:00 finding h1 abc123 (useful: disk filling) - queue",
	} {
		if lines[key] != want {
			t.Errorf("line %q, want %q", lines[key], want)
		}
	}
}
