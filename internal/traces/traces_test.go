package traces

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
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
// each covering the step that ends at its time, 0 where nothing failed.
type fakeSource struct {
	spans    []span
	searches int
	queries  []string
	ranges   [][2]time.Time
	fail     bool
}

func (f *fakeSource) Metrics(_ context.Context, q string, start, end time.Time, step time.Duration) ([]query.TraceSeries, error) {
	f.queries = append(f.queries, q)
	f.ranges = append(f.ranges, [2]time.Time{start, end})
	if f.fail {
		return nil, errors.New("connection refused")
	}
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
			for t := start.Add(step - 1).Truncate(step); !t.After(end); t = t.Add(step) {
				ts.Points = append(ts.Points, query.Point{T: t})
			}
			by[k] = ts
			keys = append(keys, k)
		}
		for i := range ts.Points {
			if ts.Points[i].T.Equal(at) {
				ts.Points[i].V += s.n
			}
		}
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

// TestEveryStepReadOnce: the live loop's windows are a few milliseconds more or less than a step, as its clock is read
// when it wakes. Every step is still read, once: one pattern a minute makes a signal each, and a pattern failing all
// along counts each span once.
func TestEveryStepReadOnce(t *testing.T) {
	src := &fakeSource{}
	for m := range 30 {
		at := t0.Add(time.Duration(m)*time.Minute + 20*time.Second)
		src.spans = append(src.spans,
			span{at: at, service: "checkout", name: "POST /pay", message: "timeout", n: 2},
			span{at: at, service: "batch", name: "run", message: "job " + string(rune('a'+m%26)) + strings.Repeat("x", m/26+1) + " failed", n: 1})
	}
	d := detector(t, src, Options{})
	d.Warm(t0)
	var opened []string
	jitter := []time.Duration{3, 1, 7, 0, 2, 9, 1} // milliseconds after the minute each evaluation ends
	from := t0.Add(5 * time.Millisecond)
	for m := range 30 {
		to := t0.Add(time.Duration(m+1)*time.Minute + jitter[m%len(jitter)]*time.Millisecond)
		for _, s := range d.Evaluate(context.Background(), from, to).Opened {
			opened = append(opened, s.ID)
		}
		from = to
	}
	if len(opened) != 31 {
		t.Errorf("%d signals from 30 minutes with a new pattern each and one throughout; want 31", len(opened))
	}
	if len(src.ranges) != 30 {
		t.Errorf("%d reads in 30 evaluations, want one each", len(src.ranges))
	}
	for _, s := range d.Active() {
		if s.Labels["service.name"] == "checkout" && s.Value != 60 {
			t.Errorf("checkout's pattern counted %v spans, want its 60, each once", s.Value)
		}
	}
}

// TestReadsAgainAfterFailure: what couldn't be read while the backend was away is read once it's back, up to catchUp;
// a signal isn't ended meanwhile, as nobody knows whether its pattern went quiet.
func TestReadsAgainAfterFailure(t *testing.T) {
	src := &fakeSource{spans: []span{
		{at: t0.Add(2 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1},
		{at: t0.Add(20 * time.Minute), service: "api", name: "GET /x", message: "disk full", n: 1},
	}}
	d := detector(t, src, Options{CloseAfter: 10 * time.Minute})
	d.Warm(t0)
	if opened := run(d, t0, t0.Add(5*time.Minute)); len(opened) != 1 {
		t.Fatalf("opened %q before the outage, want boom's", opened)
	}
	src.fail = true
	for m := 5; m < 40; m++ {
		at := t0.Add(time.Duration(m) * time.Minute)
		if r := d.Evaluate(context.Background(), at, at.Add(time.Minute)); len(r.Errors) != 1 || len(r.Closed) != 0 {
			t.Fatalf("minute %d of the outage: errors %v, closed %+v; want the failure, and the signal kept", m, r.Errors, r.Closed)
		}
	}
	src.fail = false
	at := t0.Add(40 * time.Minute)
	r := d.Evaluate(context.Background(), at, at.Add(time.Minute))
	if len(r.Opened) != 1 || r.Opened[0].Labels["status_message"] != "disk full" || !r.Opened[0].Start.Equal(t0.Add(20*time.Minute)) {
		t.Errorf("opened %+v after the outage; want the pattern that appeared during it, from when it did", r.Opened)
	}
	if last := src.ranges[len(src.ranges)-1]; !last[0].Equal(t0.Add(5 * time.Minute)) {
		t.Errorf("the read after the outage starts at %s, want where the last good one ended", last[0])
	}

	// An outage longer than catchUp is read back only that far.
	at = t0.Add(5 * time.Hour)
	d.Evaluate(context.Background(), at, at.Add(time.Minute))
	if last := src.ranges[len(src.ranges)-1]; !last[0].Equal(at.Add(-catchUp)) {
		t.Errorf("after hours without a read it starts at %s, want %s before", last[0], catchUp)
	}
}

// TestRestartReadsTheGap: a run goes on where the last one read to, so a pattern that appeared while Detective
// restarted is raised, though the first evaluation's window starts after it.
func TestRestartReadsTheGap(t *testing.T) {
	src := &fakeSource{spans: []span{
		{at: t0.Add(1 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1},
		{at: t0.Add(6 * time.Minute), service: "api", name: "GET /x", message: "disk full", n: 1},
	}}
	before := detector(t, src, Options{})
	before.Warm(t0)
	run(before, t0, t0.Add(5*time.Minute))
	after := detector(t, src, Options{})
	after.Restore(before.State(), t0.Add(9*time.Minute))
	after.KeepActive(func(detect.Signal) bool { return true })
	opened := run(after, t0.Add(8*time.Minute), t0.Add(10*time.Minute))
	if len(opened) != 1 || !slices.ContainsFunc(after.Active(), func(s detect.Signal) bool {
		return s.ID == opened[0] && s.Labels["status_message"] == "disk full"
	}) {
		t.Errorf("opened %q after a restart; want only the pattern that appeared during it", opened)
	}
}

// TestRestartWhileLearning: a first start that couldn't read the history learns for a while; a restart meanwhile
// doesn't cut that short, as most of what fails all along isn't known yet.
func TestRestartWhileLearning(t *testing.T) {
	src := &fakeSource{spans: []span{
		{at: t0.Add(1 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1},
		{at: t0.Add(12 * time.Minute), service: "api", name: "GET /x", message: "timeout", n: 1},
		{at: t0.Add(32 * time.Minute), service: "api", name: "GET /x", message: "disk full", n: 1},
	}}
	before := detector(t, src, Options{})
	before.Warm(t0.Add(30 * time.Minute))
	run(before, t0, t0.Add(5*time.Minute))
	data, err := json.Marshal(before.State())
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	after := detector(t, src, Options{})
	after.Restore(st, t0.Add(8*time.Minute))
	opened := run(after, t0.Add(8*time.Minute), t0.Add(40*time.Minute))
	if len(opened) != 1 || after.Active()[0].Labels["status_message"] != "disk full" {
		t.Errorf("opened %q; want only the pattern first seen once it had learned", opened)
	}
	if _, err := json.Marshal(detector(t, src, Options{}).State()); err != nil {
		t.Errorf("the state of a detector that hasn't started can't be saved: %v", err)
	}
}

// TestLearnsToTheMinute: a first start learns up to where its evaluations begin, the hour under way included, so what
// failed ten minutes before isn't new.
func TestLearnsToTheMinute(t *testing.T) {
	start := t0.Add(26*time.Minute + 42*time.Second)
	src := &fakeSource{spans: []span{
		{at: t0.Add(16 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1},
		{at: t0.Add(28 * time.Minute), service: "api", name: "GET /x", message: "boom", n: 1},
		{at: t0.Add(29 * time.Minute), service: "api", name: "GET /x", message: "disk full", n: 1},
	}}
	d := detector(t, src, Options{})
	if err := d.Learn(context.Background(), start.Add(-7*24*time.Hour), start); err != nil {
		t.Fatal(err)
	}
	opened := run(d, start, start.Add(5*time.Minute))
	if len(opened) != 1 || d.Active()[0].Labels["status_message"] != "disk full" {
		t.Errorf("opened %q; want only the pattern first seen after the start", opened)
	}
}

// TestPathsKeptApart: a request's path says which operation failed, so two paths of a host are two patterns, while
// the IDs and the names of files and hosts in a path aren't; a file's path in a message is masked whole.
func TestPathsKeptApart(t *testing.T) {
	d := detector(t, &fakeSource{}, Options{})
	key := func(name, msg string) string {
		return d.patternOf(map[string]string{"resource.service.name": "proxy", "name": name, "statusMessage": msg}).key
	}
	if key("GET shop.example.com/api/v1/orders", "") == key("GET shop.example.com/api/v1/payments/refund", "") {
		t.Error("two paths of a host are one pattern")
	}
	if key("GET shop.example.com/api/v1/orders/12345/items", "") != key("GET shop.example.com/api/v1/orders/67890/items", "") {
		t.Error("two orders' paths are two patterns")
	}
	if key("GET cdn.example.com/media/v1/shop.example.org/thumbnail", "") != key("GET cdn.example.com/media/v1/files.example.net/thumbnail", "") {
		t.Error("one route with two hosts' names in its path is two patterns")
	}
	for name, want := range map[string]string{
		"GET /assets/js/app.js":                       "GET /assets/js/<*>",
		"GET /files/a.txt/b.txt/c.txt":                "GET /files/<*>/<*>/<*>",
		"GET shop.example.com/.well-known/openid":     "GET shop.example.com/.well-known/openid",
		"GET shop.example.com/robots.txt":             "GET shop.example.com/robots.txt",
		"chat example/model-large":                    "chat example/model-large",
		"PATCH shop.example.com/api/v1/orders/123456": "PATCH shop.example.com/api/v1/orders/<*>",
		"GET /releases/v1.2/notes":                    "GET /releases/<*>/notes",
		"provider attempt 2: Example":                 "provider attempt <NUM>: Example",
	} {
		if got := d.reduceName(name); got != want {
			t.Errorf("%q reduces to %q, want %q", name, got, want)
		}
	}
	if key("GET /a", "open /var/lib/shop/one.db: no such file") != key("GET /a", "open /srv/data/two.db: no such file") {
		t.Error("two files' paths in a message are two patterns")
	}
}

// TestOneRouteOnePattern: a route's variable segments look different from one request to the next, as a number, a hex
// ID, a UUID, a token or a file's or host's name, and are one pattern all the same. A mask of your own keeps its name.
func TestOneRouteOnePattern(t *testing.T) {
	d := detector(t, &fakeSource{}, Options{Masks: map[string]string{"user": `@[a-z]+:[a-z.]+`}})
	const want = "GET cdn.example.com/media/thumbnail/<*>/<*>"
	for _, name := range []string{
		"GET cdn.example.com/media/thumbnail/shop.example.org/AbCdEfGhIjKlMnOpQrStUvWx",
		"GET cdn.example.com/media/thumbnail/a-much-longer-name.shop.example.org/AbCdEfGhIjKlMnOpQrStUvWx",
		"GET cdn.example.com/media/thumbnail/shop.example.org/0b1c2d3e4f5a",
		"GET cdn.example.com/media/thumbnail/shop.example.org/3fa85f64-5717-4562-b3fc-2c963f66afa6",
		"GET cdn.example.com/media/thumbnail/12/34567",
		"GET cdn.example.com/media/thumbnail/shop.example.org/01ARZ3NDEKTSV4RRFFQ69G5FAV",
	} {
		if got := d.reduceName(name); got != want {
			t.Errorf("%q reduces to %q, want %q", name, got, want)
		}
	}
	if got, want := d.reduceName("GET /profile/@ann:example.com/orders/17"), "GET /profile/<user>/orders/<*>"; got != want {
		t.Errorf("a name with a mask of your own reduces to %q, want %q", got, want)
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
		{p("GET /a", "block 01ARZ3NDEKTSV4RRFFQ69G5FAV: read range: EOF"), p("GET /a", "block 01BX5ZZKBKACTAV9WEVGEMMVRZ: read range: EOF")},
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

// rule is detect.traces.open at its defaults, enabled, with a cap.
func rule(perDay int) config.DetectTracesOpen {
	r := config.DefaultDetect().Traces.Open
	r.Enabled, r.MaxPerDay = true, perDay
	return r
}

// failing is an error span of one kind at each of the minutes after t0.
func failing(service, message string, minutes ...int) []span {
	out := make([]span, 0, len(minutes))
	for _, m := range minutes {
		out = append(out, span{at: t0.Add(time.Duration(m) * time.Minute), service: service, name: "POST /pay", message: message, n: 1})
	}
	return out
}

func every(from, to, step int) (minutes []int) {
	for m := from; m < to; m += step {
		minutes = append(minutes, m)
	}
	return minutes
}

// lasted evaluates d over the hours after t0 in windows of step, and returns the messages of the signals that got to
// open a candidate of their own, in turn, with the minute after t0 each was sent at.
func lasted(t *testing.T, d *Detector, hours int, step time.Duration) (messages []string, sentAt []int) {
	t.Helper()
	d.Warm(t0)
	for at := t0; at.Before(t0.Add(time.Duration(hours) * time.Hour)); at = at.Add(step) {
		res := d.Evaluate(context.Background(), at, at.Add(step))
		if len(res.Errors) > 0 {
			t.Fatal(res.Errors)
		}
		seen := map[string]bool{}
		for _, s := range res.Opened {
			if seen[s.Key()] {
				t.Errorf("%s sent twice in one evaluation", s.Summary)
			}
			seen[s.Key()] = true
			if !s.JoinOnly {
				messages = append(messages, s.Labels["status_message"])
				sentAt = append(sentAt, int(at.Add(step).Sub(t0)/time.Minute))
			}
		}
	}
	return messages, sentAt
}

// TestLastingOpens: a new error's signal may open a candidate once it has failed in 5 separate minutes and still fails
// 15 minutes after it began, whatever the size of the evaluations' windows; a quiet service's may take longer to get
// there. A burst doesn't, however large, nor does an error that fails fewer times, stops early, or comes back after its
// signal ended, when it's known.
func TestLastingOpens(t *testing.T) {
	burst := failing("shop", "burst", 3)
	burst[0].n = 5000
	for _, tc := range []struct {
		name  string
		spans []span
		want  int // the minute it's sent at, 0 for never
	}{
		{"every minute", failing("shop", "down", every(5, 60, 1)...), 21},
		{"every four minutes", failing("shop", "down", every(5, 60, 4)...), 22},
		{"five failures, up to twenty minutes apart", failing("shop", "down", 5, 10, 30, 50, 70), 71},
		{"a burst", burst, 0},
		{"four minutes of it", failing("shop", "down", 5, 10, 15, 25), 0},
		{"stops after ten minutes", failing("shop", "down", every(5, 16, 1)...), 0},
		{"comes back after half an hour", failing("shop", "down", 5, 6, 7, 40, 41, 42, 80, 81, 82), 0},
	} {
		for _, step := range []time.Duration{time.Minute, 3 * time.Hour} {
			d := detector(t, &fakeSource{spans: tc.spans}, Options{Open: rule(3)})
			got, at := lasted(t, d, 3, step)
			switch {
			case tc.want == 0:
				if len(got) != 0 {
					t.Errorf("%s, windows of %s: %q may open a candidate", tc.name, step, got)
				}
			case len(got) != 1:
				t.Errorf("%s, windows of %s: %d signals may open a candidate, want 1", tc.name, step, len(got))
			case step == time.Minute && at[0] != tc.want:
				t.Errorf("%s: sent %d minutes in, want %d", tc.name, at[0], tc.want)
			}
		}
	}
}

// TestLastingOff: without detect.traces.open, no signal may open a candidate, and those that would are counted once.
func TestLastingOff(t *testing.T) {
	d := detector(t, &fakeSource{spans: failing("shop", "down", every(5, 60, 1)...)}, Options{})
	if got, _ := lasted(t, d, 2, time.Minute); len(got) != 0 {
		t.Errorf("%q may open a candidate with the rule off", got)
	}
	if st, _ := d.Stats(); st.Off != 1 || st.Open != 0 {
		t.Errorf("stats %+v: want one lasting error counted as off", st)
	}
}

// TestLastingOnePerService: an upstream that goes down fails many of a service's operations at once. All may open a
// candidate, which correlation makes one, and together they take one of the day's cap, which leaves room for another
// service's failure. The service's next failure, after those have ended, takes another.
func TestLastingOnePerService(t *testing.T) {
	src := &fakeSource{}
	for _, m := range []string{"cart", "checkout", "search", "stock"} {
		src.spans = append(src.spans, failing("shop", m, every(5, 40, 1)...)...)
	}
	src.spans = append(src.spans, failing("mail", "relay refused", every(50, 80, 1)...)...)
	src.spans = append(src.spans, failing("shop", "disk full", every(120, 150, 1)...)...)
	src.spans = append(src.spans, failing("api", "timeout", every(130, 160, 1)...)...)
	d := detector(t, src, Options{Open: rule(3)})
	if got, at := lasted(t, d, 4, time.Minute); len(got) != 6 || got[4] != "relay refused" || got[5] != "disk full" {
		t.Errorf("%q may open candidates, at %v: want the shop's four, the mail's and the shop's next", got, at)
	}
	if st, _ := d.Stats(); st.Open != 3 || st.SameService != 3 || st.Capped != 1 {
		t.Errorf("stats %+v: want three of the day's taken, by the shop, the mail and the shop again, and the api's capped", st)
	}
}

// TestLastingCapped: past the day's cap a lasting error still only joins, for good; the next day has room again.
func TestLastingCapped(t *testing.T) {
	src := &fakeSource{}
	for i, s := range []string{"a", "b", "c"} {
		src.spans = append(src.spans, failing(s, "down "+s, every(5+i, 60, 1)...)...)
	}
	src.spans = append(src.spans, failing("d", "down d", every(25*60, 26*60, 1)...)...)
	d := detector(t, src, Options{Open: rule(2)})
	if got, _ := lasted(t, d, 27, time.Minute); !slices.Equal(got, []string{"down a", "down b", "down d"}) {
		t.Errorf("%q may open candidates with a cap of 2: want the day's first two, and the next day's", got)
	}
	if st, _ := d.Stats(); st.Capped != 1 || st.Open != 3 {
		t.Errorf("stats %+v", st)
	}
}

// TestRestartGoesOn: a signal open at a stop goes on after it, with what it had counted. In a candidate, it isn't sent
// again; in none, it is, as nothing else would hold it. Either way it still gets to open a candidate once its error
// lasts, dated from its beginning. The cap counts across the restart, and a signal quiet since ends when it last failed.
func TestRestartGoesOn(t *testing.T) {
	spans := slices.Concat(failing("shop", "down", every(5, 60, 1)...), failing("mail", "relay refused", 8), failing("api", "timeout", every(9, 60, 1)...))
	stop := t0.Add(12 * time.Minute)
	for _, inCandidate := range []bool{true, false} {
		before := detector(t, &fakeSource{spans: spans}, Options{Open: rule(1)})
		before.Warm(t0)
		run(before, t0, stop)
		data, err := json.Marshal(before.State())
		if err != nil {
			t.Fatal(err)
		}
		var st State
		if err := json.Unmarshal(data, &st); err != nil {
			t.Fatal(err)
		}
		after := detector(t, &fakeSource{spans: spans}, Options{Open: rule(1)})
		after.Restore(st, stop.Add(2*time.Minute))
		goOn, again := 0, 3
		if inCandidate {
			goOn, again = 3, 0
		}
		if kept := after.KeepActive(func(detect.Signal) bool { return inCandidate }); len(kept) != goOn {
			t.Errorf("in a candidate %v: %d signals go on in it, want %d", inCandidate, len(kept), goOn)
		}
		var opened, closed []detect.Signal
		for at := stop.Add(2 * time.Minute); at.Before(t0.Add(time.Hour)); at = at.Add(time.Minute) {
			res := after.Evaluate(t.Context(), at, at.Add(time.Minute))
			if at.Equal(stop.Add(2*time.Minute)) && len(res.Opened) != again {
				t.Errorf("in a candidate %v: %d signals sent again after the restart, want %d", inCandidate, len(res.Opened), again)
			}
			opened, closed = append(opened, res.Opened...), append(closed, res.Closed...)
		}
		lasting := slices.DeleteFunc(opened, func(s detect.Signal) bool { return s.JoinOnly })
		if len(lasting) != 1 || lasting[0].Labels["status_message"] != "down" || !lasting[0].Start.Equal(t0.Add(5*time.Minute)) {
			t.Errorf("in a candidate %v: %+v may open candidates; want the shop's, from its first failure, and the cap to hold the api's", inCandidate, lasting)
		}
		if len(closed) != 1 || !closed[0].End.Equal(t0.Add(9*time.Minute)) {
			t.Errorf("in a candidate %v: closed %+v; want the mail's, when it last failed", inCandidate, closed)
		}
		// Stopped again: the cap is still used up, and the signal that may open a candidate still may.
		third := detector(t, &fakeSource{spans: append(spans, failing("late", "late", every(70, 100, 1)...)...)}, Options{Open: rule(1)})
		third.Restore(after.State(), t0.Add(time.Hour))
		if n := len(slices.DeleteFunc(third.Active(), func(s detect.Signal) bool { return s.JoinOnly })); n != 1 {
			t.Errorf("after a second restart, %d signals may open candidates, want the shop's", n)
		}
		third.KeepActive(func(detect.Signal) bool { return true })
		for at := t0.Add(time.Hour); at.Before(t0.Add(2 * time.Hour)); at = at.Add(time.Minute) {
			if res := third.Evaluate(t.Context(), at, at.Add(time.Minute)); slices.ContainsFunc(res.Opened, func(s detect.Signal) bool { return !s.JoinOnly }) {
				t.Errorf("the cap doesn't count across the restart: %+v", res.Opened)
			}
		}
	}
}

// TestRuleTurnedOn: a lasting error held back as the rule was off may open a candidate after a restart with it on.
func TestRuleTurnedOn(t *testing.T) {
	src := &fakeSource{spans: failing("shop", "down", every(5, 60, 1)...)}
	before := detector(t, src, Options{})
	before.Warm(t0)
	run(before, t0, t0.Add(30*time.Minute))
	after := detector(t, src, Options{Open: rule(3)})
	after.Restore(before.State(), t0.Add(30*time.Minute))
	res := after.Evaluate(t.Context(), t0.Add(30*time.Minute), t0.Add(31*time.Minute))
	if len(res.Opened) != 1 || res.Opened[0].JoinOnly {
		t.Errorf("opened %+v: want the lasting error, which may open a candidate now", res.Opened)
	}
}

// TestSummaryTimes: the summary says when a pattern failed, as its signal stays open long after a moment's failure.
func TestSummaryTimes(t *testing.T) {
	for _, tc := range []struct {
		minutes []int
		want    string
	}{
		{[]int{5}, "(1 error span at 12:05 UTC, none in the days before)"},
		{[]int{5, 6, 20}, "(3 error spans in 3 separate minutes from 12:05 to 12:20 UTC, none in the days before)"},
		{every(5, 13*60, 20), "(39 error spans in 39 separate minutes from 2026-03-02 12:05 to 2026-03-03 00:45 UTC, none in the days before)"},
	} {
		d := detector(t, &fakeSource{spans: failing("shop", "down", tc.minutes...)}, Options{CloseAfter: 20 * 24 * time.Hour})
		d.Warm(t0)
		d.Evaluate(t.Context(), t0, t0.Add(24*time.Hour))
		if got := d.Active()[0].Summary; !strings.HasSuffix(got, tc.want) {
			t.Errorf("%q, want it to end with %q", got, tc.want)
		}
	}
}
