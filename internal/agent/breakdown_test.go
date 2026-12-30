package agent_test

import (
	"context"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
)

// proxy is a proxy's request latency by the host each request was for, before and during a signal that starts at
// start, and its total over all hosts.
type proxy struct {
	// learned makes the signal a learned model's, and reads counts what was read for it.
	learned bool
	reads   int
	// detector found the signal, a deviation unless set.
	detector string
	// start is the signal's start, and rose when the values changed; at start, unless set.
	start, rose    time.Time
	before, during map[string]float64
	total          [2]float64
}

func (p *proxy) Range(_ context.Context, q string, from, to time.Time, step time.Duration) ([]query.Series, error) {
	p.reads++
	rose := p.rose
	if rose.IsZero() {
		rose = p.start
	}
	series := func(labels map[string]string, b, d float64) query.Series {
		s := query.Series{Labels: labels}
		for t := from; !t.After(to); t = t.Add(step) {
			v := b
			if !t.Before(rose) {
				v = d
			}
			if math.IsNaN(v) {
				continue // no series then
			}
			s.Points = append(s.Points, query.Point{T: t, V: v})
		}
		return s
	}
	if !strings.Contains(q, `service="checkout"`) {
		return nil, nil // not narrowed to the signal
	}
	if !strings.Contains(q, "http_host") {
		return []query.Series{series(map[string]string{"service": "checkout"}, p.total[0], p.total[1])}, nil
	}
	var out []query.Series
	for h, d := range p.during {
		b, ok := p.before[h]
		if !ok {
			b = math.NaN()
		}
		out = append(out, series(map[string]string{"service": "checkout", "http_host": h}, b, d))
	}
	return out, nil
}

func (*proxy) Names(context.Context, []string, time.Time, time.Time) ([]string, error) {
	return nil, nil
}

func (p *proxy) SeriesLabels(context.Context, []string, time.Time, time.Time) ([]map[string]string, bool, error) {
	p.reads++
	var out []map[string]string
	for h := range p.during {
		for _, le := range []string{"0.1", "1", "+Inf"} {
			out = append(out, map[string]string{"__name__": "latency_bucket", "service": "checkout", "http_host": h, "le": le, "region": "eu"})
		}
	}
	return out, false, nil
}

func breakdown(t *testing.T, p *proxy, masked ...string) string {
	jobs := map[string][]string{}
	for _, l := range masked {
		jobs[l] = []string{"proxy"}
	}
	t.Helper()
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	red.MaskLabels(jobs)
	split := func(name, label string) (string, bool) {
		if name != "span_latency" {
			return "", false
		}
		return "histogram_quantile(0.95, sum by (service, " + label + ", le) (rate(latency_bucket[4m])))", true
	}
	b := &agent.Builder{Sources: detect.Sources{Metrics: p}, Redact: red, Location: time.UTC, Split: split}
	det := p.detector
	if det == "" {
		det = "deviation"
	}
	s := detect.Signal{
		ID: det + "/span_latency/service=checkout", Detector: det, Name: "span_latency", Source: inventory.SourceMetrics,
		Entity: inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "checkout"}}, Labels: map[string]string{"service": "checkout"},
		Start: p.start, Baseline: 0.05, Summary: "95th percentile duration of checkout's requests rose to 1 s from 50 ms",
		Query: "histogram_quantile(0.95, sum by (service, le) (rate(latency_bucket[4m])))",
	}
	if p.learned {
		s.Series = []detect.SeriesNote{{Key: "span_latency"}}
	}
	c := correlate.Candidate{ID: "c", Start: p.start, Signals: []detect.Signal{s}}
	for _, it := range b.Build(t.Context(), c, nil, p.start.Add(30*time.Minute)).Items {
		if it.Kind == "breakdown" {
			return it.Title + "\n" + it.Text
		}
	}
	return ""
}

// TestBreakdownMasked: a breakdown by a label redact masks writes each part as its placeholder, which the label isn't
// written beside.
func TestBreakdownMasked(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	got := breakdown(t, &proxy{
		start:  start,
		before: map[string]float64{"chat.example.com": 10, "shop.example.com": 0.05, "api.example.com": 0.04},
		during: map[string]float64{"chat.example.com": 10.5, "shop.example.com": 0.05, "api.example.com": 0.04},
		total:  [2]float64{0.05, 1},
	}, "http_host")
	if strings.Contains(got, "example.com") || !regexp.MustCompile(`\n  http_host_[0-9a-f]{4}: 10 → 10\.5\n`).MatchString(got) {
		t.Errorf("got\n%s\nwant each part masked", got)
	}
}

// TestBreakdownLearned: a learned model's signal is one series, which has no parts, so nothing is read to look for them.
func TestBreakdownLearned(t *testing.T) {
	p := &proxy{
		learned: true, start: time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC),
		before: map[string]float64{"shop.example.com": 0.05, "api.example.com": 0.04},
		during: map[string]float64{"shop.example.com": 0.05, "api.example.com": 2},
		total:  [2]float64{0.05, 1},
	}
	if got := breakdown(t, p); got != "" || p.reads > 1 {
		t.Errorf("read %d times, got\n%s\nwant no breakdown, and no reads but the signal's own series", p.reads, got)
	}
}

// TestBreakdownMix checks a percentile that rose because more of its requests were long polls, slow by design: no
// part rose, and the breakdown says the mix changed.
func TestBreakdownMix(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	got := breakdown(t, &proxy{
		start:  start,
		before: map[string]float64{"chat.example.com": 10, "shop.example.com": 0.05, "api.example.com": 0.04},
		during: map[string]float64{"chat.example.com": 10.5, "shop.example.com": 0.05, "api.example.com": 0.04},
		total:  [2]float64{0.05, 1},
	})
	want := `the parts behind: 95th percentile duration of checkout's requests rose to 1 s from 50 ms
by http_host, 3 parts; the median from 08:05 to 09:05, before the signal, and from 09:35 to 10:05, during it:
  the total: 0.05 → 1
  chat.example.com: 10 → 10.5
  api.example.com: 0.04 → 0.04
  shop.example.com: 0.05 → 0.05
No part changed nearly as much as the total did: the mix of parts changed, not the parts themselves.`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// TestBreakdownPart checks a rise that one part made: it comes first, and the mix isn't blamed.
func TestBreakdownPart(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	got := breakdown(t, &proxy{
		start:  start,
		before: map[string]float64{"shop.example.com": 0.05, "api.example.com": 0.04},
		during: map[string]float64{"shop.example.com": 0.05, "api.example.com": 2},
		total:  [2]float64{0.05, 1},
	})
	if !strings.Contains(got, "  the total: 0.05 → 1\n  api.example.com: 0.04 → 2\n") || strings.Contains(got, "mix") {
		t.Errorf("got\n%s", got)
	}
	// A label with one value, such as region here, isn't split by.
	if strings.Contains(got, "by region") {
		t.Errorf("split by a label with one value:\n%s", got)
	}
}

// TestBreakdownLateShift checks a shift found an hour and a half after it began: the parts are compared with the
// latest hour the total was at its usual level, not the hour already shifted, and "during" begins the half hour before
// the signal, when the shift began. A small host seen only during the signal, and one that went, are changes of mix.
func TestBreakdownLateShift(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	got := breakdown(t, &proxy{
		detector: "shift",
		start:    start,
		rose:     start.Add(-90 * time.Minute),
		before:   map[string]float64{"chat.example.com": 10, "shop.example.com": 0.05, "gone.example.com": 0.06},
		during:   map[string]float64{"chat.example.com": 9, "shop.example.com": 0.05, "tiny.example.com": 0.002, "gone.example.com": math.NaN()},
		total:    [2]float64{0.05, 1},
	})
	want := `by http_host, 4 parts; the median from 07:05 to 08:05, before the signal, and from 09:05 to 10:05, during it:
  the total: 0.05 → 1
  chat.example.com: 10 → 9
  gone.example.com: 0.06 → none
  tiny.example.com: none → 0.002
  shop.example.com: 0.05 → 0.05
No part changed nearly as much as the total did: the mix of parts changed, not the parts themselves.`
	if !strings.HasSuffix(got, want) {
		t.Errorf("got\n%s\nwant it to end\n%s", got, want)
	}
}
