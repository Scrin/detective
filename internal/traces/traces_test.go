package traces

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

var t0 = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

// span is error spans of one kind at a minute.
type span struct {
	at                  time.Time
	host, service, name string
	message             string
	n                   float64
	trace               string
}

// fakeSource counts its spans as Tempo's TraceQL metrics would: a series by labels, a point a step from start to end,
// each covering the step that ends at its time.
type fakeSource struct {
	spans    []span
	searches int
	queries  []string
}

func (f *fakeSource) Metrics(_ context.Context, q string, start, end time.Time, step time.Duration) ([]query.TraceSeries, error) {
	f.queries = append(f.queries, q)
	by := map[string]*query.TraceSeries{}
	var keys []string
	for _, s := range f.spans {
		at := s.at.Truncate(step).Add(step) // the step its minute ends
		if at.Before(start) || at.After(end) {
			continue
		}
		labels := map[string]string{"resource.service.name": s.service, "name": s.name, "statusMessage": s.message}
		if s.host != "" {
			labels["resource.host.name"] = s.host
		}
		k := s.host + "|" + s.service + "|" + s.name + "|" + s.message
		ts := by[k]
		if ts == nil {
			ts = &query.TraceSeries{Labels: labels}
			by[k] = ts
			keys = append(keys, k)
		}
		ts.Points = append(ts.Points, query.Point{T: at, V: s.n})
		if s.trace != "" {
			ts.TraceIDs = append(ts.TraceIDs, s.trace)
		}
	}
	out := make([]query.TraceSeries, 0, len(keys))
	for _, k := range keys {
		out = append(out, *by[k])
	}
	return out, nil
}

func (f *fakeSource) Search(context.Context, string, time.Time, time.Time, int) ([]query.TraceHit, error) {
	f.searches++
	return []query.TraceHit{{TraceID: "searched1"}, {TraceID: "searched2"}}, nil
}

func detector(t *testing.T, src Source, o Options) *Detector {
	t.Helper()
	o.Source = src
	o.Mapping = inventory.NewMapping(config.Entities{Preset: "compose"})
	o.JoinOnly = true
	d, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// run evaluates minute by minute from from to to, and returns what opened.
func run(d *Detector, from, to time.Time) (opened []string) {
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		for _, s := range d.Evaluate(context.Background(), t, t.Add(time.Minute)).Opened {
			opened = append(opened, s.ID)
		}
	}
	return opened
}

// TestNewPattern: a service's error pattern it hasn't shown in the days before makes one signal, join-only, which
// says what fails and how, with an example trace, and ends once the pattern has been quiet for CloseAfter. A pattern
// the history showed makes nothing.
func TestNewPattern(t *testing.T) {
	src := &fakeSource{spans: []span{
		{at: t0.Add(-48 * time.Hour), service: "checkout", name: "GET /cart", message: "context canceled", n: 4},
		{at: t0.Add(10 * time.Minute), service: "checkout", name: "GET /cart", message: "context canceled", n: 2},
		{at: t0.Add(20 * time.Minute), service: "checkout", name: "POST /pay", message: "gateway timeout after 30s", n: 3, trace: "4bf92f"},
		{at: t0.Add(21 * time.Minute), service: "checkout", name: "POST /pay", message: "gateway timeout after 31s", n: 5},
	}}
	d := detector(t, src, Options{})
	if err := d.Learn(context.Background(), t0.Add(-7*24*time.Hour), t0); err != nil {
		t.Fatal(err)
	}
	d.Warm(t0)
	res := []string{}
	var opened []string
	for m := range 60 {
		at := t0.Add(time.Duration(m) * time.Minute)
		r := d.Evaluate(context.Background(), at, at.Add(time.Minute))
		for _, s := range r.Opened {
			opened = append(opened, s.ID)
			if !s.JoinOnly || s.Detector != DetectorName || s.Source != "traces" || !s.Start.Equal(t0.Add(20*time.Minute)) {
				t.Errorf("signal %+v", s)
			}
			if !strings.Contains(s.Summary, `POST /pay failing with "gateway timeout after <NUM>"`) || !strings.Contains(s.Summary, "on service.name=checkout") {
				t.Errorf("summary %q", s.Summary)
			}
			if !slices.Equal(s.Examples, []string{"4bf92f"}) {
				t.Errorf("examples %q, want the exemplar's trace", s.Examples)
			}
		}
		for _, s := range r.Closed {
			res = append(res, s.ID)
			if !s.End.Equal(t0.Add(22*time.Minute)) || s.Value != 8 {
				t.Errorf("closed %+v: want its end after its last span, and its 8 spans", s)
			}
		}
	}
	if len(opened) != 1 || !strings.HasPrefix(opened[0], "trace/new/") || len(res) != 1 || res[0] != opened[0] {
		t.Errorf("opened %q, closed %q: want one signal for the new pattern, closed half an hour on", opened, res)
	}
	if src.searches != 0 {
		t.Errorf("%d searches, with an exemplar at hand", src.searches)
	}
	st, known := d.Stats()
	if st.New != 1 || known != 2 {
		t.Errorf("stats %+v, %d known", st, known)
	}
}

// TestPatternReduction: IDs, numbers and what your masks match don't make new patterns; one message on many
// operations is one pattern; with no message, the span name is the pattern.
func TestPatternReduction(t *testing.T) {
	d := detector(t, &fakeSource{}, Options{Masks: map[string]string{"user": `@[a-z]+:[a-z.]+`}})
	p := func(name, msg string) pattern {
		return d.patternOf(map[string]string{"resource.service.name": "chat", "name": name, "statusMessage": msg})
	}
	same := [][2]pattern{
		{p("GET /profile/@ann:example.com", ""), p("GET /profile/@bob:example.org", "")},
		{p("GET /media/AbCdEfGhIjKlMnOpQrStUvWx", ""), p("GET /media/ZyXwVuTsRqPoNmLkJiHgFeDc", "")},
		{p("GET /a", "query 3fa85f6457174562b3fc2c963f66afa6 not found"), p("GET /b", "query 0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e not found")},
		{p("HTTP GET /api/annotations", "error with HTTP status code 401"), p("HTTP GET /api/search", "error with HTTP status code 401")},
	}
	for _, c := range same {
		if c[0].key != c[1].key {
			t.Errorf("%q / %q and %q / %q: want one pattern", c[0].name, c[0].message, c[1].name, c[1].message)
		}
	}
	if a, b := p("GET /a", ""), p("GET /b", ""); a.key == b.key {
		t.Error("two span names without a message are one pattern")
	}
	if got := p("GET /profile/@ann:example.com", "").name; got != "GET /profile/<user>" {
		t.Errorf("reduced name %q", got)
	}
}

// TestKnownDays: a pattern last seen more than KnownDays before is new again; one seen within them isn't.
func TestKnownDays(t *testing.T) {
	src := &fakeSource{spans: []span{
		{at: t0.Add(-8 * 24 * time.Hour), service: "api", name: "GET /old", message: "", n: 1},
		{at: t0.Add(-6 * 24 * time.Hour), service: "api", name: "GET /recent", message: "", n: 1},
		{at: t0.Add(5 * time.Minute), service: "api", name: "GET /old", message: "", n: 1},
		{at: t0.Add(6 * time.Minute), service: "api", name: "GET /recent", message: "", n: 1},
	}}
	d := detector(t, src, Options{KnownDays: 7})
	if err := d.Learn(context.Background(), t0.Add(-9*24*time.Hour), t0); err != nil {
		t.Fatal(err)
	}
	d.Warm(t0)
	opened := run(d, t0, t0.Add(10*time.Minute))
	if len(opened) != 1 || !strings.Contains(opened[0], "service.name=api") {
		t.Fatalf("opened %q: want only the pattern last seen 8 days before", opened)
	}
	if sig := d.Active()[0]; sig.Labels["span"] != "GET /old" {
		t.Errorf("the signal is for %q", sig.Labels["span"])
	}
}

// TestWarmIgnoreAndSearch: before Warm a new pattern is learned, not raised; an ignored service raises nothing; a new
// pattern counted without exemplars has its example traces searched for.
func TestWarmIgnoreAndSearch(t *testing.T) {
	src := &fakeSource{spans: []span{
		{at: t0.Add(2 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1},
		{at: t0.Add(12 * time.Minute), service: "batch", name: "run", message: "disk full", n: 1},
		{at: t0.Add(13 * time.Minute), service: "api", name: "GET /y", message: "timeout", n: 1},
	}}
	d := detector(t, src, Options{Ignore: []string{"batch"}})
	d.Warm(t0.Add(10 * time.Minute))
	opened := run(d, t0, t0.Add(20*time.Minute))
	if len(opened) != 1 {
		t.Fatalf("opened %q: want only api's timeout, after the warm-up, not batch's", opened)
	}
	if sig := d.Active()[0]; !slices.Equal(sig.Examples, []string{"searched1", "searched2"}) || src.searches != 1 {
		t.Errorf("examples %q after %d searches: want the searched traces", sig.Examples, src.searches)
	}
	if st, _ := d.Stats(); st.Learned != 2 || st.New != 1 {
		t.Errorf("stats %+v: want api's boom learned while warming up, batch's learned, one raised", st)
	}
}

// TestState: what a run knew carries over to the next, less what's past the days known.
func TestState(t *testing.T) {
	src := &fakeSource{spans: []span{{at: t0.Add(5 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1}}}
	before := detector(t, src, Options{})
	before.see("api\x00m\x00boom", t0.Add(-24*time.Hour))
	before.see("api\x00m\x00stale", t0.Add(-10*24*time.Hour))
	after := detector(t, src, Options{})
	after.Restore(before.State(), t0)
	after.Warm(t0)
	if opened := run(after, t0, t0.Add(10*time.Minute)); len(opened) != 0 {
		t.Errorf("opened %q after a restart: want the known pattern still known", opened)
	}
	if _, known := after.Stats(); known != 1 {
		t.Errorf("%d known: want the stale pattern left out", known)
	}
}

func TestQuery(t *testing.T) {
	q := Query(inventory.NewMapping(config.Entities{Preset: "compose"}))
	want := "{ status = error } !<< { status = error } | count_over_time() by (resource.host.name, resource.service.namespace, resource.service.name, name, span:statusMessage)"
	if q != want {
		t.Errorf("query\n%s\nwant\n%s", q, want)
	}
}
