package metricml

import (
	"testing"
	"time"

	"github.com/Scrin/detective/internal/metricml/remotewrite"
	"github.com/Scrin/detective/internal/promql"
)

// TestPromQLNames: a signal's query writes plain names bare, as before, and quotes any other, so a pushed name that
// reads as PromQL stays a name: once, a series named `count_over_time({__name__=~".+"}[30d]) or x` made every
// triage of its candidate run that query against the metrics store.
func TestPromQLNames(t *testing.T) {
	for _, tc := range []struct {
		labels map[string]string
		kind   Kind
		want   string
	}{
		{map[string]string{"__name__": "queue_depth", "host": "h1", "job": "app"}, KindGauge, `queue_depth{host="h1", job="app"}`},
		{map[string]string{"__name__": "node:load:avg", "job": "node"}, KindRate, `rate(node:load:avg{job="node"}[5m])`},
		{
			map[string]string{"__name__": `count_over_time({__name__=~".+"}[30d]) or x`, "host": "h1", "job": "app"},
			KindGauge,
			`{"count_over_time({__name__=~\".+\"}[30d]) or x", host="h1", job="app"}`,
		},
		{
			map[string]string{"__name__": "queue_depth", `x="1"} or vector(1) or {y`: "v"},
			KindGauge,
			`queue_depth{"x=\"1\"} or vector(1) or {y"="v"}`,
		},
		{
			map[string]string{"__name__": "http.server.duration", "service.name": "shop"},
			KindMean,
			`rate({"http.server.duration_sum", "service.name"="shop"}[5m]) / rate({"http.server.duration_count", "service.name"="shop"}[5m])`,
		},
	} {
		if got := promQL(tc.labels, tc.kind); got != tc.want {
			t.Errorf("%v:\n got %s\nwant %s", tc.labels, got, tc.want)
		}
		// It's one series already, so narrowing it to its labels, as its link into Explore does, changes nothing.
		if got, _ := promql.Narrow(tc.want, tc.labels); got != tc.want {
			t.Errorf("%v: narrowed to\n%s\nwant it unchanged:\n%s", tc.labels, got, tc.want)
		}
	}
}

// TestHistoryQueryNames: the backfill's selector of a mean escapes the family's name in its regular expression, so a
// dot matches only a dot.
func TestHistoryQueryNames(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	s := d.lookup(map[string]string{"__name__": "http.server.duration_sum", "job": "shop"}, "http.server.duration", KindMean, nil)
	if got, want := s.historyQuery(), `{__name__=~"http\\.server\\.duration_sum|http\\.server\\.duration_count", job="shop"}`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestPushInvalidName: a series without a metric name, or with an empty or non-UTF-8 name, is counted and left out;
// one whose names aren't plain Prometheus names, as Prometheus 3 sends, is taken.
func TestPushInvalidName(t *testing.T) {
	p := newPusher(PushOptions{}, time.Minute, nil)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	b, c := p.take(now, remotewrite.Request{Series: []remotewrite.Series{
		rw([]string{"job", "app"}, at(now, 1)),
		rw([]string{"__name__", "", "job", "app"}, at(now, 1)),
		rw([]string{"__name__", "queue_depth", "", "app"}, at(now, 1)),
		rw([]string{"__name__", "queue_depth", "jo\xffb", "app"}, at(now, 1)),
		rw([]string{"__name__", "bad\xff", "job", "app"}, at(now, 1)),
		rw([]string{"__name__", "http.server.active_requests", "service.name", "shop"}, at(now, 2)),
	}})
	if c.Samples[PushInvalidName] != 5 || c.Samples[PushAccepted] != 1 || len(b) != 1 || b[0].Labels["service.name"] != "shop" {
		t.Errorf("counts %+v, batch %v: want 5 invalid, the dotted one taken", c.Samples, b)
	}
}

// TestOnSeries: the labels of each series the models make, and each they restore, are told once.
func TestOnSeries(t *testing.T) {
	var told []map[string]string
	d := New(DefaultConfig(), compose(), nil)
	d.onSeries = func(m map[string]string) { told = append(told, m) }
	feedAll(d, t0, t0.Add(3*time.Minute), until(gauge("h1"), "h1", forever))
	if len(told) != 1 || told[0]["host"] != "h1" || told[0]["job"] != "app" {
		t.Fatalf("told %v, want h1's labels once", told)
	}
	saved, _ := d.Checkpoint(true, t0)
	r := New(DefaultConfig(), compose(), nil)
	r.onSeries = d.onSeries
	r.Restore(saved, nil, t0.Add(3*time.Minute))
	if len(told) != 2 || told[1]["host"] != "h1" {
		t.Errorf("told %v, want h1's labels again on restoring it", told)
	}
}
