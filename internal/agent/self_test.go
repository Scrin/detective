package agent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
)

// steady records n requests a minute to each backend from `from` to `to`, and lines a minute read from Loki.
func steady(l *query.Load, from, to time.Time, n, lines int) {
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		for range n {
			l.Observe(context.Background(), query.Request{Backend: query.BackendPrometheus, Kind: "range", At: t, Took: 10 * time.Millisecond})
			l.Observe(context.Background(), query.Request{Backend: query.BackendLoki, Kind: "logs", At: t, Took: 10 * time.Millisecond, Results: lines})
		}
	}
}

func selfItem(t *testing.T, l *query.Load, start, now time.Time) (agent.Evidence, bool) {
	t.Helper()
	r, _ := redact.New(nil, nil)
	b := &agent.Builder{Redact: r, Location: time.UTC, Self: l, SelfBackends: map[string]string{
		query.BackendPrometheus: "the metrics store at metrics.example.com", query.BackendLoki: "Loki at logs.example.com",
	}}
	sig := detect.Signal{ID: "cpu", Detector: "deviation", Name: "container_cpu", Start: start, Summary: "Loki's CPU rose"}
	c := correlate.Candidate{ID: "c", Start: start, Title: sig.Summary, Signals: []detect.Signal{sig}}
	p := b.Build(context.Background(), c, nil, now)
	for _, e := range p.Items {
		if e.Kind == "self" {
			return e, true
		}
	}
	return agent.Evidence{}, false
}

func TestSelfStart(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 16, 34, 0, 0, time.UTC)
	l := query.NewLoad(26 * time.Hour)
	l.Start(t0)
	steady(l, t0, t0.Add(9*time.Minute), 120, 5000)
	l.Ready(t0.Add(9 * time.Minute))
	steady(l, t0.Add(9*time.Minute), t0.Add(20*time.Minute), 2, 10)

	e, ok := selfItem(t, l, t0.Add(6*time.Minute), t0.Add(20*time.Minute))
	if !ok {
		t.Fatal("no self item for a candidate that started while Detective was starting")
	}
	for _, want := range []string{
		"prometheus is the metrics store at metrics.example.com",
		"Detective started at 16:34 and read the days of history it starts with until 16:43. It answers scrapes and health checks " +
			"within seconds of starting, so its start doesn't explain its own scrape target being down.\n",
		"while starting: 1080 requests to loki reading 5400000 log lines, 1080 requests to prometheus\n",
		"usually: not known yet",
		"every 5m0s: requests to loki, requests to prometheus, log lines read\n16:30  120  120  600000  <- Detective starting\n",
		"16:40  364  364  1800040  <- Detective starting, the candidate started\n16:45  10  10  100\n16:50  8  8  80\n",
	} {
		if !strings.Contains(e.Text, want) {
			t.Errorf("no %q in\n%s", want, e.Text)
		}
	}

	// Long after the start, with nothing out of the ordinary, there's no item.
	steady(l, t0.Add(20*time.Minute), t0.Add(3*time.Hour), 2, 10)
	if e, ok := selfItem(t, l, t0.Add(2*time.Hour+30*time.Minute), t0.Add(3*time.Hour)); ok {
		t.Errorf("a self item for ordinary load:\n%s", e.Text)
	}
}

func TestSelfBurst(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	l := query.NewLoad(26 * time.Hour)
	l.Start(t0)
	l.Ready(t0.Add(5 * time.Minute))
	steady(l, t0, t0.Add(3*time.Hour), 4, 10)
	burst := t0.Add(3 * time.Hour)
	steady(l, burst, burst.Add(2*time.Minute), 60, 10)
	steady(l, burst.Add(2*time.Minute), burst.Add(10*time.Minute), 4, 10)

	e, ok := selfItem(t, l, burst.Add(time.Minute), burst.Add(10*time.Minute))
	if !ok {
		t.Fatal("no self item for a burst")
	}
	for _, want := range []string{
		"usually about 4 requests a minute to loki and 4 to prometheus\n",
		"minutes with far more requests than usual: 13:00 60 to loki and 60 to prometheus; 13:01 60 to loki and 60 to prometheus\n",
	} {
		if !strings.Contains(e.Text, want) {
			t.Errorf("no %q in\n%s", want, e.Text)
		}
	}
	if strings.Contains(e.Text, "Detective started") {
		t.Errorf("a start three hours earlier told as near:\n%s", e.Text)
	}
}
