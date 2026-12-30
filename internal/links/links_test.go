package links

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/testutil"
)

// grafanaServer serves a fake Grafana with a Loki and a Prometheus datasource, counting the requests that list
// datasources; while failing is set, those fail.
func grafanaServer(t *testing.T) (srv *httptest.Server, lists *atomic.Int32, failing *atomic.Bool) {
	t.Helper()
	g := &testutil.FakeGrafana{OrgID: 1, Datasources: []map[string]string{
		{"uid": "loki-uid", "name": "Loki", "type": "loki", "url": "http://loki:3100"},
		{"uid": "mimir-uid", "name": "Mimir", "type": "prometheus", "url": "https://metrics.example.com/prometheus/"},
	}}
	lists, failing = &atomic.Int32{}, &atomic.Bool{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/datasources" {
			lists.Add(1)
			if failing.Load() {
				http.Error(w, "database is locked", http.StatusInternalServerError)
				return
			}
		}
		g.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, lists, failing
}

func parse(t *testing.T, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml), ".")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func describe(os []Outcome) string {
	var b strings.Builder
	for _, o := range os {
		b.WriteString(o.Source + ": " + o.Describe() + "\n")
	}
	return b.String()
}

func TestFind(t *testing.T) {
	srv, lists, _ := grafanaServer(t)
	r, err := NewResolver(parse(t, `
sources:
  grafana: { url: `+srv.URL+`, datasource_uids: { prometheus: prom-uid } }
  loki: { url: https://logs.example.com }
  prometheus: { url: https://metrics.example.com/prometheus }
  tempo: { grafana_datasource_uid: tempo-uid }
`), clock.Real{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := describe(Find(context.Background(), r.cfg, r.cl))
	want := "loki: none: no loki datasource has the URL https://logs.example.com; set sources.grafana.datasource_uids.loki\n" +
		"prometheus: prom-uid (datasource_uids)\n" +
		"tempo: tempo-uid (the proxied datasource)\n"
	if got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}

	// Matching by URL ignores a trailing slash; the list is fetched once.
	lists.Store(0)
	os := Find(context.Background(), parse(t, `
sources:
  grafana: { url: `+srv.URL+` }
  loki: { url: http://LOKI:3100/ }
  prometheus: { url: https://metrics.example.com/prometheus }
`), r.cl)
	if got := describe(os); got != "loki: loki-uid (matched by URL)\nprometheus: mimir-uid (matched by URL)\n" || lists.Load() != 1 {
		t.Errorf("got %d lists and\n%s", lists.Load(), got)
	}
	if os[0].Datasource.Name != "Loki" || os[0].Datasource.Type != "loki" {
		t.Errorf("loki = %+v", os[0].Datasource)
	}
}

// Links that open in another org take their datasources from links.datasource_uids only: the API's token can't
// see that org's.
func TestFindOtherOrg(t *testing.T) {
	srv, lists, _ := grafanaServer(t)
	cfg := parse(t, `
sources:
  grafana:
    url: `+srv.URL+`
    datasource_uids: { loki: loki-uid }
    links: { url: https://grafana.example.com/sub/, org_id: 2, datasource_uids: { tempo: traces } }
  loki: { url: https://logs.example.com }
`)
	r, err := NewResolver(cfg, clock.Real{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := describe(Find(context.Background(), cfg, r.cl))
	want := "loki: none: links open in another org; set sources.grafana.links.datasource_uids.loki\ntempo: traces (links.datasource_uids)\n"
	if got != want || lists.Load() != 0 {
		t.Errorf("got %d lists and\n%swant\n%s", lists.Load(), got, want)
	}
	b := r.Builder(context.Background())
	u, _ := url.Parse(b.Trace("4bf92f3577b34da6a3ce929d0e0e4736", time.Unix(1_800_000_000, 0), time.Unix(1_800_000_600, 0)))
	if u.Host != "grafana.example.com" || u.Path != "/sub/explore" || u.Query().Get("orgId") != "2" {
		t.Errorf("trace link = %s", u)
	}
}

// A failed lookup leaves the links it couldn't find out, and is tried again five minutes later.
func TestResolverRetries(t *testing.T) {
	srv, lists, failing := grafanaServer(t)
	failing.Store(true)
	clk := clock.NewManual(time.Unix(1_800_000_000, 0))
	var logged bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &logged, Levels: logging.Levels{Level: logging.LevelInfo}, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResolver(parse(t, "sources:\n  grafana: { url: "+srv.URL+" }\n  loki: { url: http://loki:3100 }\n"), clk, log)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if b := r.Builder(ctx); len(b.ds) != 0 || !strings.Contains(logged.String(), `"level":"WARN","msg":"grafana links incomplete"`) {
		t.Errorf("after a failed lookup: %+v; logged %s", b.ds, logged.String())
	}
	failing.Store(false)
	clk.Advance(time.Minute)
	if b := r.Builder(ctx); len(b.ds) != 0 || lists.Load() != 1 {
		t.Errorf("tried again after a minute: %d lists", lists.Load())
	}
	clk.Advance(retryAfter)
	if b := r.Builder(ctx); b.ds["loki"].UID != "loki-uid" || lists.Load() != 2 {
		t.Errorf("after five minutes: %+v, %d lists", b.ds, lists.Load())
	}
	r.Builder(ctx)
	if lists.Load() != 2 || !strings.Contains(logged.String(), `"msg":"grafana links","url":"`+srv.URL+`","org_id":1,"loki":"loki-uid (matched by URL)"`) {
		t.Errorf("%d lists; logged %s", lists.Load(), logged.String())
	}
	var none *Resolver
	if none.Builder(ctx) != nil {
		t.Error("a nil Resolver has a Builder")
	}
}

// TestDashboard finds Detective's dashboard by its UID and links it in the org links open in, browsers' Grafana URL
// first; asks again an hour after it found none.
func TestDashboard(t *testing.T) {
	g := &testutil.FakeGrafana{OrgID: 1}
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/dashboards/") {
			asked.Add(1)
		}
		g.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	clk := clock.NewManual(time.Unix(1_800_000_000, 0))
	r, err := NewResolver(parse(t, "sources:\n  grafana: { url: "+srv.URL+", links: { url: https://grafana.example.com/sub } }\n"), clk, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if got := r.Dashboard(ctx); got != "" || asked.Load() != 1 {
		t.Errorf("without the dashboard: %q, %d asked", got, asked.Load())
	}
	g.Dashboards = map[string]string{DashboardUID: "/d/detective/detective"}
	clk.Advance(30 * time.Minute)
	if got := r.Dashboard(ctx); got != "" || asked.Load() != 1 {
		t.Errorf("asked again within the hour: %q, %d asked", got, asked.Load())
	}
	clk.Advance(time.Hour)
	if got := r.Dashboard(ctx); got != "https://grafana.example.com/sub/d/detective/detective?orgId=1" || asked.Load() != 2 {
		t.Errorf("after the hour: %q, %d asked", got, asked.Load())
	}
	var none *Resolver
	if none.Dashboard(ctx) != "" {
		t.Error("a nil Resolver has a dashboard")
	}
}

// explorePane is one pane of an Explore link.
type explorePane struct {
	Datasource string           `json:"datasource"`
	Queries    []map[string]any `json:"queries"`
	Range      struct{ From, To string }
}

// pane decodes an Explore link's only pane.
func pane(t *testing.T, link string) (*url.URL, explorePane) {
	t.Helper()
	var p explorePane
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	var panes map[string]json.RawMessage
	if err := json.Unmarshal([]byte(u.Query().Get("panes")), &panes); err != nil || len(panes) != 1 {
		t.Fatalf("panes in %s: %v", link, err)
	}
	if err := json.Unmarshal(panes["a"], &p); err != nil || len(p.Queries) != 1 {
		t.Fatalf("pane in %s: %v", link, err)
	}
	return u, p
}

func TestSignalLinks(t *testing.T) {
	base, _ := url.Parse("https://grafana.example.com")
	b := NewBuilder(base, 1, []Datasource{
		{Source: "prometheus", UID: "mimir-uid", Type: "prometheus", From: FromURL},
		{Source: "loki", UID: "loki-uid", Type: "loki", From: FromUIDs},
	})
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	now := start.Add(3 * time.Hour)
	web := inventory.Entity{
		Scope: inventory.Ref{Label: "host", Value: "web1.example.com"}, Workload: inventory.Ref{Label: "container_name", Value: "api"},
	}

	metric := detect.Signal{
		Source: inventory.SourceMetrics, Start: start, End: start.Add(25 * time.Minute), Entity: web,
		Labels: map[string]string{"host": "web1.example.com", "container_name": "api"},
		Query:  "sum by (host, container_name) (rate(container_cpu_usage_seconds_total[4m]))",
	}
	ls := b.Signal(metric, now)
	if len(ls) != 1 || ls[0].Name != Query {
		t.Fatalf("metric signal links = %+v", ls)
	}
	u, p := pane(t, ls[0].URL)
	if u.Path != "/explore" || u.Query().Get("orgId") != "1" || u.Query().Get("schemaVersion") != "1" || p.Datasource != "mimir-uid" {
		t.Errorf("link = %s", u)
	}
	q := p.Queries[0]
	if q["expr"] != `sum by (host, container_name) (rate(container_cpu_usage_seconds_total{container_name="api", host="web1.example.com"}[4m]))` ||
		q["refId"] != "A" || q["datasource"].(map[string]any)["uid"] != "mimir-uid" {
		t.Errorf("query = %v", q)
	}
	if p.Range.From != ms(start.Add(-time.Hour)) || p.Range.To != ms(start.Add(55*time.Minute)) {
		t.Errorf("range = %+v: want an hour before to half an hour after", p.Range)
	}

	// A learned model's signal carries its metric's name as a label, which its query has already.
	learned := metric
	learned.Labels = map[string]string{"__name__": "queue_depth", "host": "web1.example.com", "job": "shop"}
	learned.Query = `queue_depth{host="web1.example.com", job="shop"}`
	if ls := b.Signal(learned, now); len(ls) != 1 {
		t.Errorf("learned model's signal links = %+v", ls)
	} else if _, p := pane(t, ls[0].URL); p.Queries[0]["expr"] != learned.Query {
		t.Errorf("learned model's query = %v, want %s", p.Queries[0]["expr"], learned.Query)
	}

	// A log template signal has no query: its entity's streams, up to now while it's active.
	template := detect.Signal{Source: inventory.SourceLoki, Start: start, Entity: web, Labels: map[string]string{"host": "web1.example.com"}}
	ls = b.Signal(template, now)
	if len(ls) != 1 || ls[0].Name != Logs {
		t.Fatalf("template signal links = %+v", ls)
	}
	if _, p := pane(t, ls[0].URL); p.Queries[0]["expr"] != `{container_name="api", host="web1.example.com"}` || p.Queries[0]["queryType"] != "range" ||
		p.Range.To != ms(now) {
		t.Errorf("logs pane = %+v", p)
	}

	// A log volume signal has both.
	volume := template
	volume.Query = `sum by (host, container_name) (rate({job="docker"}[5m]))`
	if ls := b.Signal(volume, now); len(ls) != 2 || ls[0].Name != Query || ls[1].Name != Logs {
		t.Errorf("volume signal links = %+v", ls)
	} else if _, p := pane(t, ls[0].URL); p.Queries[0]["expr"] != `sum by (host, container_name) (rate({job="docker", container_name="api", host="web1.example.com"}[5m]))` {
		t.Errorf("volume query = %v", p.Queries[0]["expr"])
	}

	// No Tempo datasource: no trace link. No builder: no links.
	if b.Trace("4bf92f3577b34da6a3ce929d0e0e4736", start, now) != "" {
		t.Error("a trace link without a Tempo datasource")
	}
	// A signal left without an end in a candidate that ended stops where the candidate did.
	unended := metric
	unended.End = time.Time{}
	if ls := b.Signals([]detect.Signal{unended}, start.Add(40*time.Minute), now); len(ls) != 1 {
		t.Errorf("signals = %+v", ls)
	} else if _, p := pane(t, ls[0][0].URL); p.Range.To != ms(start.Add(70*time.Minute)) {
		t.Errorf("range = %+v: want half an hour after the candidate's end", p.Range)
	}

	var none *Builder
	if ls := none.Signals([]detect.Signal{metric}, time.Time{}, now); len(ls) != 1 || ls[0] == nil || len(ls[0]) != 0 || none.Trace("x", start, now) != "" {
		t.Errorf("nil builder: %+v", ls)
	}
}

func TestTraceLink(t *testing.T) {
	base, _ := url.Parse("https://grafana.example.com")
	b := NewBuilder(base, 1, []Datasource{{Source: "tempo", UID: "tempo-uid", Type: "tempo"}})
	start := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	_, p := pane(t, b.Trace("4bf92f3577b34da6a3ce929d0e0e4736", start, start.AddDate(0, 0, 3)))
	if q := p.Queries[0]; q["queryType"] != "traceql" || q["query"] != "4bf92f3577b34da6a3ce929d0e0e4736" || p.Range.To != ms(start.Add(24*time.Hour)) {
		t.Errorf("trace pane = %+v", p)
	}
}
