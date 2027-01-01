package agent_test

import (
	"context"
	"errors"
	"slices"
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

// requests is a service's requests a second, failed and in all, before and from start on, by HTTP status. As the
// catalogue's query does, it gives no share for a status with too few of them.
type requests struct {
	start time.Time
	// rates are the failed and all requests a second by status, during the signal, and before those before it: only
	// 200s, two a second, unless set.
	rates, before map[string][2]float64
	floor         float64
	// noCounts fails the queries for counts, which are over other windows than the signal's.
	noCounts bool
	asked    []string
}

func (r *requests) Range(_ context.Context, q string, from, to time.Time, step time.Duration) ([]query.Series, error) {
	r.asked = append(r.asked, q)
	counts := !strings.Contains(q, "[4m]")
	if counts && r.noCounts {
		return nil, errors.New("query timed out")
	}
	failed, whole, split := strings.Contains(q, `code="ERROR"`), strings.Contains(q, "> 0.1"), strings.Contains(q, "http_status")
	before := r.before
	if before == nil {
		before = map[string][2]float64{"200": {0, 2}}
	}
	rates := func(t time.Time) map[string][2]float64 {
		if t.Before(r.start) || counts && !t.After(r.start) {
			return before
		}
		return r.rates
	}
	at := func(t time.Time, status string) (float64, bool) {
		rate, ok := rates(t)[status]
		if !ok || whole && rate[1] < r.floor {
			return 0, false
		}
		switch {
		case failed && whole:
			return rate[0] / rate[1], true
		case failed:
			return rate[0], true
		}
		return rate[1], true
	}
	var statuses []string
	for s := range r.rates {
		statuses = append(statuses, s)
	}
	slices.Sort(statuses)
	total := query.Series{Labels: map[string]string{"service": "checkout"}}
	var parts []query.Series
	for _, s := range statuses {
		parts = append(parts, query.Series{Labels: map[string]string{"service": "checkout", "http_status": s}})
	}
	for t := from; !t.After(to); t = t.Add(step) {
		var fail, all float64
		for i, s := range statuses {
			if v, ok := at(t, s); ok {
				parts[i].Points = append(parts[i].Points, query.Point{T: t, V: v})
			}
			rate := rates(t)[s]
			fail, all = fail+rate[0], all+rate[1]
		}
		v := all
		switch {
		case failed && whole:
			v = fail / all
		case failed:
			v = fail
		}
		total.Points = append(total.Points, query.Point{T: t, V: v})
	}
	if split {
		return slices.DeleteFunc(parts, func(s query.Series) bool { return len(s.Points) == 0 }), nil
	}
	return []query.Series{total}, nil
}

func (*requests) Names(context.Context, []string, time.Time, time.Time) ([]string, error) {
	return nil, nil
}

func (r *requests) SeriesLabels(context.Context, []string, time.Time, time.Time) ([]map[string]string, bool, error) {
	var out []map[string]string
	for s, rate := range r.rates {
		out = append(out, map[string]string{"service": "checkout", "http_status": s, "code": "UNSET"})
		if rate[0] > 0 {
			out = append(out, map[string]string{"service": "checkout", "http_status": s, "code": "ERROR"})
		}
	}
	return out, false, nil
}

func failureShare(by, kind string) string {
	sel := `span_kind=~"SPAN_KIND_SERVER|SPAN_KIND_CONSUMER"`
	if kind != "" {
		sel = kind
	}
	return "sum by (" + by + ") (rate(calls_total{" + sel + `,status_code="STATUS_CODE_ERROR",code="ERROR"}[4m])) / (sum by (` + by + ") (rate(calls_total{" + sel + "}[4m])) > 0.1)"
}

// spans answers TraceQL metrics queries.
type spans struct {
	series   []query.TraceSeries
	err      error
	asked    string
	from, to time.Time
	// events answers the query for what the spans' error events say; reasons is that query.
	events    []query.TraceSeries
	eventsErr error
	reasons   string
}

func (s *spans) Metrics(_ context.Context, q string, from, to time.Time, _ time.Duration) ([]query.TraceSeries, error) {
	if strings.Contains(q, "event:name") {
		s.reasons = q
		return s.events, s.eventsErr
	}
	s.asked, s.from, s.to = q, from, to
	return s.series, s.err
}

func shareEvidence(t *testing.T, r *requests, sp *spans, s detect.Signal, now time.Time) (items map[string]string, missing []string) {
	t.Helper()
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{
		Sources: detect.Sources{Metrics: r}, Redact: red, Location: time.UTC,
		Split: func(_, label string) (string, bool) {
			if label != "http_status" && strings.Contains(s.Query, " / ") {
				t.Errorf("split by %s, which says only that they failed", label)
			}
			return failureShare("service, "+label, ""), true
		},
		Missing: func(item string) { missing = append(missing, item) },
	}
	if sp != nil {
		b.Spans = sp
	}
	items = map[string]string{}
	for _, it := range b.Build(t.Context(), correlate.Candidate{ID: "c", Start: s.Start, Signals: []detect.Signal{s}}, nil, now).Items {
		items[it.Kind] = it.Text
	}
	return items, missing
}

func failures(start time.Time) detect.Signal {
	return detect.Signal{
		ID: "deviation/span_errors/service=checkout", Detector: "deviation", Name: "span_errors", Source: inventory.SourceMetrics,
		Entity: inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "checkout"}}, Labels: map[string]string{"service": "checkout"},
		Start: start, Summary: "share of a service's requests that fail (service=checkout) is 10.0%", Query: failureShare("service", ""),
	}
}

// TestShareCounts: a share of failed requests comes with how many failed of how many, in the table of values and for
// each part of the breakdown, which isn't by the label that says they failed: in that one's parts, all did or none.
func TestShareCounts(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	r := &requests{start: start, floor: 0.1, rates: map[string][2]float64{"200": {0, 1.75}, "500": {0.2, 0.2}, "502": {0.05, 0.05}}}
	items, missing := shareEvidence(t, r, nil, failures(start), start.Add(6*time.Minute))
	// 0.25 of 2 a second, over the ten minutes from a window's length before the signal to now.
	if want := "in counts, the share is about 150 of 1200 from 09:31 to 09:41, during the signal; none of 14400 from 07:31 to 09:31, before it\n"; !strings.Contains(items["series"], want) {
		t.Errorf("the values are\n%s\nwant\n%s", items["series"], want)
	}
	want := `by http_status, 3 parts; the median from 08:05 to 09:05, before the signal, and from 09:35 to 09:41, during it, and the counts behind it from 09:31 to 09:41:
  the total: 0% → 12.5% (about 150 of 1200)
  500: none → 100% (about 120 of 120)
  502: about 30, too few in all for a share
  200: 0% → 0% (none of 1050)`
	if got := items["breakdown"]; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if len(missing) > 0 {
		t.Errorf("missing %v", missing)
	}

	// Without the counts, the shares are there as they were.
	r.noCounts = true
	items, missing = shareEvidence(t, r, nil, failures(start), start.Add(6*time.Minute))
	if got := items["breakdown"]; !strings.Contains(got, "  500: none → 100%\n") || strings.Contains(items["series"], "in counts") || !slices.Contains(missing, "counts") {
		t.Errorf("without counts, got\n%s\n%s\nmissing %v", items["series"], got, missing)
	}
}

// TestWhichRequests: the table of values says when a signal of failed requests counts only those a service receives, or
// only those it makes, and nothing when it counts both, its query doesn't say, or it isn't about failures.
func TestWhichRequests(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	const received, made = "it counts only requests the service received (span", "it counts only requests the service made to others (span"
	for _, tc := range []struct{ kind, want string }{
		{"", received},
		{`span_kind="SPAN_KIND_SERVER"`, received},
		{`span_kind="SPAN_KIND_CLIENT"`, made},
		{`span_kind=~"SPAN_KIND_SERVER|SPAN_KIND_CLIENT"`, ""},
		{`span_kind=~"SPAN_KIND_.*"`, ""},
		{`span_kind!="SPAN_KIND_CLIENT"`, ""},
		{`team="shop"`, ""},
		{"slow", ""},
	} {
		s := failures(start)
		s.Query = failureShare("service", tc.kind)
		if tc.kind == "slow" {
			s.Query = strings.ReplaceAll(failureShare("service", ""), `,status_code="STATUS_CODE_ERROR"`, "")
		}
		r := &requests{start: start, floor: 0.1, rates: map[string][2]float64{"200": {0, 1.75}, "500": {0.2, 0.2}}}
		items, _ := shareEvidence(t, r, nil, s, start.Add(6*time.Minute))
		got := items["series"]
		if got == "" || strings.Contains(got, "it counts only") != (tc.want != "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: the values are\n%s\nwant them to say %q", tc.kind, got, tc.want)
		}
	}
}

// TestShareCountsFew: when what failed is too little for a share of its own, the total still rose because of it, not
// because the mix of parts changed.
func TestShareCountsFew(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	r := &requests{
		start: start, floor: 0.1, before: map[string][2]float64{"200": {0, 2}, "502": {0.01, 0.01}},
		rates: map[string][2]float64{"200": {0, 1.9}, "502": {0.09, 0.09}},
	}
	items, _ := shareEvidence(t, r, nil, failures(start), start.Add(6*time.Minute))
	if got := items["breakdown"]; !strings.Contains(got, "  502: about 54, too few in all for a share\n") || strings.Contains(got, "mix of parts") {
		t.Errorf("got\n%s", got)
	}
}

// TestShareCountsLong: a signal open for days is counted over its last six hours, and one that ended until its end.
func TestShareCountsLong(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	r := &requests{start: start, floor: 0.1, rates: map[string][2]float64{"200": {0, 1}, "500": {1, 1}}}
	items, _ := shareEvidence(t, r, nil, failures(start), start.Add(50*time.Hour))
	if want := "about 21600 of 43200 from 2026-11-08 05:35 to 2026-11-08 11:35, during the signal"; !strings.Contains(items["series"], want) {
		t.Errorf("open for days: got\n%s\nwant %s", items["series"], want)
	}
	s := failures(start)
	s.End = start.Add(6 * time.Minute)
	items, _ = shareEvidence(t, r, nil, s, start.Add(5*time.Hour))
	if want := "about 600 of 1200 from 09:31 to 09:41, during the signal"; !strings.Contains(items["series"], want) {
		t.Errorf("ended: got\n%s\nwant %s", items["series"], want)
	}
}

// TestOperations: a signal that counts a service's failed spans brings what they were, from Tempo: the same service and
// kinds of span, over the time its first value counts over to now, those alike but for an ID in one line.
func TestOperations(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	r := &requests{start: start, rates: map[string][2]float64{"200": {0, 1.75}, "500": {0.25, 0.25}}}
	one := func(labels map[string]string, n float64, ids ...string) query.TraceSeries {
		return query.TraceSeries{Labels: labels, Points: []query.Point{{T: start, V: n / 2}, {T: start.Add(time.Minute), V: n / 2}}, TraceIDs: ids}
	}
	sp := &spans{series: []query.TraceSeries{
		one(map[string]string{"name": "GET /cart", "statusMessage": "", "span.http.status_code": "nil", "span.http.response.status_code": "404"}, 4, "abc1"),
		one(map[string]string{"name": "PlaceOrder", "statusMessage": "card 1234567 refused", "span.http.status_code": "402"}, 60),
		one(map[string]string{"name": "PlaceOrder", "statusMessage": "card 7654321 refused", "span.http.status_code": "402"}, 80, "abc2"),
		one(map[string]string{"name": "Quiet", "statusMessage": "nil"}, 0),
	}}
	items, missing := shareEvidence(t, r, sp, failures(start), start.Add(6*time.Minute))
	want := `144 of checkout's failed spans are in the traces Tempo kept from 09:31 to 09:41, by kind:
  140 × PlaceOrder, status 402: card <NUM> refused; such as trace abc2
  4 × GET /cart, status 404; such as trace abc1`
	if got := items["operations"]; got != want || len(missing) > 0 {
		t.Errorf("got\n%s\nwant\n%s\nmissing %v", got, want, missing)
	}
	wantQ := `{ resource.service.name = "checkout" && status = error && (kind = server || kind = consumer) } | count_over_time() by (name, span:statusMessage, span.http.response.status_code, span.http.status_code)`
	if sp.asked != wantQ || !sp.from.Equal(start.Add(-4*time.Minute)) || !sp.to.Equal(start.Add(6*time.Minute)) {
		t.Errorf("asked %s from %s to %s", sp.asked, sp.from, sp.to)
	}

	// A long one's first hour is counted, and says so.
	items, _ = shareEvidence(t, r, sp, failures(start), start.Add(3*time.Hour))
	if got := items["operations"]; !strings.Contains(got, "from 09:31 to 10:35, the signal's first hour, by kind:") {
		t.Errorf("a long signal: got\n%s", got)
	}

	// Traces that Tempo no longer has, or can't count, leave the item out, as missing.
	for name, gone := range map[string]*spans{"none kept": {}, "refused": {err: errors.New("TraceQL metrics are off")}} {
		if items, missing := shareEvidence(t, r, gone, failures(start), start.Add(6*time.Minute)); items["operations"] != "" || !slices.Contains(missing, "operations") {
			t.Errorf("%s: got %q, missing %v", name, items["operations"], missing)
		}
	}

	// A signal that doesn't count one service's failed spans asks Tempo nothing.
	for name, change := range map[string]func(*detect.Signal){
		"not failures":  func(s *detect.Signal) { s.Query = "sum by (service) (rate(calls_total[4m]))" },
		"no service":    func(s *detect.Signal) { s.Labels = map[string]string{"host": "web1"} },
		"unknown kinds": func(s *detect.Signal) { s.Query = failureShare("service", `span_kind=~"SPAN_KIND_S.*"`) },
		"kinds left out": func(s *detect.Signal) {
			s.Query = failureShare("service", `span_kind!="SPAN_KIND_CLIENT"`)
		},
	} {
		s, sp := failures(start), &spans{}
		change(&s)
		if _, missing := shareEvidence(t, r, sp, s, start.Add(6*time.Minute)); sp.asked != "" || slices.Contains(missing, "operations") {
			t.Errorf("%s: asked %q, missing %v", name, sp.asked, missing)
		}
	}
}

// TestOperationReasons: failed spans with neither a status message nor an HTTP status come with what their error event
// says, which takes a second query, made only for such spans. Messages alike but for a name the masks don't know are one
// line when there are too many to list, and those with other status codes stay apart.
func TestOperationReasons(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	r := &requests{start: start, rates: map[string][2]float64{"200": {0, 1.75}, "500": {0.25, 0.25}}}
	one := func(n float64, id string, labels ...string) query.TraceSeries {
		s := query.TraceSeries{Labels: map[string]string{}, Points: []query.Point{{T: start, V: n}}, TraceIDs: []string{id}}
		for i := 0; i < len(labels); i += 2 {
			s.Labels[labels[i]] = labels[i+1]
		}
		return s
	}
	const kind, message, kind2, message2 = "event.exception.type", "event.exception.message", "event.error.kind", "event.message"
	sp := &spans{
		series: []query.TraceSeries{
			one(60, "a1", "name", "GetCart", "statusMessage", ""),
			one(30, "a2", "name", "GetWishlist", "statusMessage", "nil", "span.http.status_code", "nil"),
			one(5, "a3", "name", "Ping", "statusMessage", ""),
			one(9, "a4", "name", "PlaceOrder", "statusMessage", "card refused"),
			one(1, "a5", "name", "PlaceOrder", "statusMessage", ""),
		},
		events: []query.TraceSeries{
			one(50, "b1", "name", "GetCart", kind, "nil", message, "nil", kind2, "<class 'shop.NotFoundError'>", message2, "404: No cart 1234567 found"),
			one(4, "b2", "name", "GetCart", kind, "nil", message, "nil", kind2, "<class 'shop.Error'>", message2, "500: No cart 7654321 found"),
			one(30, "b3", "name", "GetWishlist", kind, "java.net.SocketTimeoutException", message, "Read timed out", message2, "nil"),
			one(1, "b4", "name", "PlaceOrder", message2, "another reason"),
		},
	}
	items, missing := shareEvidence(t, r, sp, failures(start), start.Add(6*time.Minute))
	want := `105 of checkout's failed spans are in the traces Tempo kept from 09:31 to 09:41, by kind:
  50 × GetCart: shop.NotFoundError: 404: No cart <NUM> found; such as trace b1
  30 × GetWishlist: java.net.SocketTimeoutException: Read timed out; such as trace b3
  9 × PlaceOrder: card refused; such as trace a4
  6 × GetCart; such as trace a1
  5 × Ping; such as trace a3
  4 × GetCart: shop.Error: 500: No cart <NUM> found; such as trace b2
  1 × PlaceOrder; such as trace a5`
	if got := items["operations"]; got != want || len(missing) > 0 {
		t.Errorf("got\n%s\nwant\n%s\nmissing %v", got, want, missing)
	}
	wantQ := `{ resource.service.name = "checkout" && status = error && (kind = server || kind = consumer) && span:statusMessage = "" && ` +
		`(event:name = "exception" || event:name = "error") } | count_over_time() by (name, event.exception.type, event.exception.message, event.error.kind, event.message)`
	if sp.reasons != wantQ {
		t.Errorf("asked\n%s\nwant\n%s", sp.reasons, wantQ)
	}

	// Without an answer, such as from a Tempo that doesn't know events, the names are there as before.
	sp.eventsErr = errors.New("unknown scope")
	items, missing = shareEvidence(t, r, sp, failures(start), start.Add(6*time.Minute))
	if got := items["operations"]; !strings.Contains(got, "  60 × GetCart; such as trace a1\n") || !slices.Equal(missing, []string{"reasons"}) {
		t.Errorf("without reasons, got\n%s\nmissing %v", got, missing)
	}

	// One message for each of many rooms.
	sp = &spans{series: []query.TraceSeries{one(50, "a1", "name", "ReadMessages", "statusMessage", "")}}
	for i := range 24 {
		code := "403"
		if i%12 == 0 {
			code = "503"
		}
		room := string(rune('a'+i)) + "-room"
		sp.events = append(sp.events, one(2, "b"+room, "name", "ReadMessages", message2, code+": User ann not in room "+room+", and previews are off"))
	}
	items, _ = shareEvidence(t, r, sp, failures(start), start.Add(6*time.Minute))
	want = `50 of checkout's failed spans are in the traces Tempo kept from 09:31 to 09:41, by kind:
  44 × ReadMessages: 403: User ann not in room <*> and previews are off; such as trace bb-room
  4 × ReadMessages: 503: User ann not in room <*> and previews are off; such as trace ba-room
  2 × ReadMessages; such as trace a1`
	if got := items["operations"]; got != want {
		t.Errorf("many alike, got\n%s\nwant\n%s", got, want)
	}
}
