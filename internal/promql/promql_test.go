package promql

import (
	"slices"
	"testing"
)

func TestNarrowPromQL(t *testing.T) {
	by := "host, compose_project, job, container_name"
	for _, tc := range []struct {
		name, query string
		labels      map[string]string
		want        string
	}{
		{
			"metric without braces",
			"max by (" + by + ", instance) (up) == 0",
			map[string]string{"host": "web1.example.com", "job": "node", "instance": "web1:9100"},
			`max by (` + by + `, instance) (up{host="web1.example.com", instance="web1:9100", job="node"}) == 0`,
		},
		{
			"metrics in a function, under or, and times a number",
			"1 - sum by (" + by + ") (free + (clamp_min(cache - cache_min, 0) or free * 0)) / sum by (" + by + ") (total)",
			map[string]string{"host": "web1"},
			"1 - sum by (" + by + `) (free{host="web1"} + (clamp_min(cache{host="web1"} - cache_min{host="web1"}, 0) or free{host="web1"} * 0)) / sum by (` + by + `) (total{host="web1"})`,
		},
		{
			"the same metric in a function, a range and beside a number",
			"max by (" + by + ") (up unless (time() - timestamp(up)) * count_over_time(up[10m]) > 1200) == 0",
			map[string]string{"job": "node"},
			`max by (` + by + `) (up{job="node"} unless (time() - timestamp(up{job="node"})) * count_over_time(up{job="node"}[10m]) > 1200) == 0`,
		},
		{
			"braces and a range",
			`sum by (` + by + `) (rate(container_cpu_usage_seconds_total{container!="POD"}[4m]))`,
			map[string]string{"host": "web1.example.com", "container_name": "api"},
			`sum by (` + by + `) (rate(container_cpu_usage_seconds_total{container!="POD", container_name="api", host="web1.example.com"}[4m]))`,
		},
		{
			"every selector, numbers and keywords left alone",
			`histogram_quantile(0.95, sum by (service, le) (rate(traces_spanmetrics_latency_bucket{span_kind=~"SPAN_KIND_SERVER"}[4m]))) and sum by (service) (rate(traces_spanmetrics_calls_total[4m] offset 1m)) > 1e-1`,
			map[string]string{"service": "checkout"},
			`histogram_quantile(0.95, sum by (service, le) (rate(traces_spanmetrics_latency_bucket{span_kind=~"SPAN_KIND_SERVER", service="checkout"}[4m]))) and sum by (service) (rate(traces_spanmetrics_calls_total{service="checkout"}[4m] offset 1m)) > 1e-1`,
		},
		{
			"a bare selector, a matcher it has already, and a string with braces",
			`sum by (exporter) (rate({__name__=~"otelcol_.+", exporter = "otlp"}[4m])) or label_value_absent("{x}")`,
			map[string]string{"exporter": "otlp"},
			`sum by (exporter) (rate({__name__=~"otelcol_.+", exporter = "otlp"}[4m])) or label_value_absent("{x}")`,
		},
		{
			"a learned model's one series: the name isn't set twice",
			`time() - boot_time{host="web1", job="node"}`,
			map[string]string{"__name__": "boot_time", "host": "web1", "job": "node"},
			`time() - boot_time{host="web1", job="node"}`,
		},
		{
			"a learned model's mean: its family's name isn't its parts'",
			`rate(wait_seconds_sum{host="web1"}[5m]) / rate(wait_seconds_count{host="web1"}[5m])`,
			map[string]string{"__name__": "wait_seconds", "host": "web1"},
			`rate(wait_seconds_sum{host="web1"}[5m]) / rate(wait_seconds_count{host="web1"}[5m])`,
		},
		{
			"a name in quotes",
			`rate({"http.requests", host="web1"}[5m])`,
			map[string]string{"__name__": "http.requests", "host": "web1", "job": "shop"},
			`rate({"http.requests", host="web1", job="shop"}[5m])`,
		},
		{
			"selectors without one name of their own get it, a quoted label name isn't one",
			`count by (__name__) ({job="shop"}) or count by (__name__) ({"service.name"="shop", __name__=~"queue_.+"})`,
			map[string]string{"__name__": "queue_depth"},
			`count by (__name__) ({job="shop", __name__="queue_depth"}) or count by (__name__) ({"service.name"="shop", __name__=~"queue_.+", __name__="queue_depth"})`,
		},
		{
			"a join takes labels from one side: filtered after instead",
			"max by (host) (\n  a[4m]\n  - ignoring (remote_name, url) group_right\n  b[4m]\n) > 120",
			map[string]string{"host": "web1.example.com", "remote_name": "mimir"},
			"(\nmax by (host) (\n  a[4m]\n  - ignoring (remote_name, url) group_right\n  b[4m]\n) > 120\n) and on (host, remote_name) " +
				`label_replace(label_replace(vector(1), "host", "web1.example.com", "", ""), "remote_name", "mimir", "", "")`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Narrow(tc.query, tc.labels)
			if !ok || got != tc.want {
				t.Errorf("got %v\n%s\nwant\n%s", ok, got, tc.want)
			}
		})
	}
	for _, q := range []string{`up{job="x"`, `up{job="x}`, "sum(up)"} {
		labels := map[string]string{"job": "x"}
		if q == "sum(up)" {
			labels = map[string]string{"bad.name": "x"}
		}
		if got, ok := Narrow(q, labels); ok || got != q {
			t.Errorf("%q: got %q, %v; want it unchanged", q, got, ok)
		}
	}
}

func TestNarrowLogQL(t *testing.T) {
	q := `sum by (host, container_name) (rate({compose_project=~"web|db", level!="INFO"} |= "{" | json [5m]))`
	got, ok := NarrowLogQL(q, map[string]string{"host": "web1.example.com", "container_name": "api"})
	want := `sum by (host, container_name) (rate({compose_project=~"web|db", level!="INFO", container_name="api", host="web1.example.com"} |= "{" | json [5m]))`
	if !ok || got != want {
		t.Errorf("got %v\n%s\nwant\n%s", ok, got, want)
	}
	if got, ok := NarrowLogQL("vector(1)", map[string]string{"host": "x"}); ok || got != "vector(1)" {
		t.Errorf("without a stream selector: %q, %v", got, ok)
	}
	if sel, ok := StreamSelector(map[string]string{"host": "web1.example.com", "unit": `a"b`}); !ok || sel != `{host="web1.example.com", unit="a\"b"}` {
		t.Errorf("stream selector = %s", sel)
	}
}

func TestSelectors(t *testing.T) {
	q := `histogram_quantile(0.95, sum by (service, le) (rate(traces_spanmetrics_latency_bucket{span_kind="SERVER"}[4m])))
and sum by (service) (rate(traces_spanmetrics_calls_total {span_kind="SERVER"}[4m])) > 0.1
or sum by (service) (rate({__name__=~"otel_.+"}[4m])) or up`
	got, ok := Selectors(q, map[string]string{"service": "checkout"})
	want := []string{
		`traces_spanmetrics_latency_bucket{span_kind="SERVER", service="checkout"}`,
		`traces_spanmetrics_calls_total{span_kind="SERVER", service="checkout"}`,
		`{__name__=~"otel_.+", service="checkout"}`,
		`up{service="checkout"}`,
	}
	if !ok || !slices.Equal(got, want) {
		t.Errorf("got %v %q\nwant %q", ok, got, want)
	}
	named := map[string]string{"__name__": "up", "job": "node"}
	if got, ok := Selectors(`up{job="node"}`, named); !ok || !slices.Equal(got, []string{`up{job="node"}`}) {
		t.Errorf("with the metric's name as a label: %q, %v", got, ok)
	}
	if got, ok := Selectors("up + up", nil); !ok || !slices.Equal(got, []string{"up"}) {
		t.Errorf("without labels: %q, %v", got, ok)
	}
	if _, ok := Selectors("vector(1)", nil); ok {
		t.Error("a query without selectors: ok")
	}
}

// TestReadsLogs: log queries given as PromQL are told from metric queries, those over several metrics or all of a small
// exporter's included.
func TestReadsLogs(t *testing.T) {
	for _, q := range []string{
		`sum(rate({job="api"}[5m]))`,
		`topk(5, sum by (level) (count_over_time({project="shop", container="api"} [5m])))`,
		`sum by (level) (count_over_time({project="shop"} |= "level=error" [5m]))`,
		`{job="api"} |~ "timeout|refused"`,
		`sum by (level) (rate({project="shop"} | json level="level" |= "" [5m]))`,
		`count_over_time({job="api"} != "health" [1h])`,
		`count_over_time({job="api"} !~ "health.*" [1h])`,
		`sum(rate({job="api"} |= "unfinished [5m]))`, // a string without its end
		`rate({__name__=~".+", job="api"}[5m])`,
		`up{job="api"} * on (host) rate({host="web1"}[5m])`,
	} {
		if !ReadsLogs(q) {
			t.Errorf("not taken for a log query: %s", q)
		}
	}
	for _, q := range []string{
		`sum(rate(http_requests_total{job="api"}[5m]))`,
		`rate(http_requests_total[5m]) or up`,
		`{job="weather-station"}`,
		`count by (__name__) ({job="weather-station"})`,
		`{job="weather-station"} != 0`,
		`rate({__name__="http_requests_total", job="api"}[5m])`,
		`rate({__name__=~"http_(requests|errors)_total", job="api"}[5m])`,
		`rate({"http.requests", job="api"}[5m])`,
		`max_over_time((time() - job_last_success_seconds{job="backup"})[1h:5m])`,
		`http_requests_total{path="{job}[5m] |= x"}`,
	} {
		if ReadsLogs(q) {
			t.Errorf("taken for a log query: %s", q)
		}
	}
}

// TestFollows: only a query that does no more than aggregate a metric has series for exactly as long.
func TestMetrics(t *testing.T) {
	for q, want := range map[string][]string{
		"node_boot_time_seconds": {"node_boot_time_seconds"},
		`time() - max by (host) (node_boot_time_seconds{job="node"} offset 5m)`: {"node_boot_time_seconds"},
		`up{job="a"} * on (host) build_info or up{job="b"}`:                     {"up", "build_info"},
		`{__name__="up", job="api"}`:                                            {"up"},
		`{job="api"}`:                                                           nil,
		`up + rate(requests_total{job="a`:                                       {"up"},
	} {
		if got := Metrics(q); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
}

func TestFollows(t *testing.T) {
	for _, q := range []string{
		"up", `up{job!="lab"}`, "max by (host, job) (up)", `sum without (instance) (up{job=~"api|web"})`, `max(up{zone="a"}) by (job)`, `{__name__="up"}`,
	} {
		if !Follows(q, "up") {
			t.Errorf("doesn't follow up: %s", q)
		}
	}
	for _, q := range []string{
		"up == 1", "max by (job) (up) > 0", "max by (job) (up != 0)", `up unless on (host) node_reboot_required`, "up and on (job) build_info",
		"max by (job) (up or probe_success)", "absent(up)", "topk(3, up)", "probe_success", "vector(1)", `up{job="a`, `{__name__=~"up|probe_success"}`, "",
	} {
		if Follows(q, "up") {
			t.Errorf("follows up: %s", q)
		}
	}
}
