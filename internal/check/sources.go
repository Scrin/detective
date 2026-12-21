package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/source/tempo"
)

// noMatchSelector selects no streams, so feature probes cost the backend nothing.
const noMatchSelector = `{detective_probe="1"}`

// historyDepths are how far back history is looked for. Seasonal baselines need several weeks.
var historyDepths = []time.Duration{24 * time.Hour, 7 * 24 * time.Hour, 28 * 24 * time.Hour, 90 * 24 * time.Hour, 365 * 24 * time.Hour}

const baselineHistory = 28 * 24 * time.Hour

func (c *Checker) checkSource(ctx context.Context, name string, s *config.Source, grafana *conn.Endpoint) *report.Section {
	res := &report.Section{Name: name, URL: s.URL}
	if s.ViaGrafana() {
		res.URL = c.cfg.Sources.Grafana.URL
		res.Via = "Grafana datasource " + s.GrafanaDatasourceUID
		if grafana == nil {
			res.Add(report.Item{Name: stepProxy, Status: report.Skip, Detail: "Grafana isn't usable; see its check"})
			return res
		}
	}
	ep, err := conn.NewSource(name, s, grafana)
	if err != nil {
		buildFailed(res, err)
		return res
	}
	now := c.clock.Now()
	var probe apiProbe
	switch name {
	case conn.Loki:
		probe = lokiProbe(now)
	case conn.Prometheus:
		probe = promProbe
	case conn.Tempo:
		probe = tempoProbe
	}
	if _, ok := c.connect(ctx, res, ep, probe); !ok {
		return res
	}
	switch name {
	case conn.Loki:
		c.lokiCaps(ctx, res, loki.New(ep))
	case conn.Prometheus:
		cl, err := prom.New(ep)
		if err != nil {
			res.AddCap(report.Item{Name: "client", Status: report.Fail, Detail: err.Error()})
			break
		}
		c.promCaps(ctx, res, cl)
	case conn.Tempo:
		c.tempoCaps(ctx, res, tempo.New(ep))
	}
	return res
}

func lokiProbe(now time.Time) apiProbe {
	return apiProbe{
		api:  "the Loki API",
		path: "/loki/api/v1/labels",
		query: url.Values{
			"start": {strconv.FormatInt(now.Add(-5*time.Minute).UnixNano(), 10)},
			"end":   {strconv.FormatInt(now.UnixNano(), 10)},
		},
		parse: func(b []byte) (string, error) {
			var r struct {
				Status string   `json:"status"`
				Data   []string `json:"data"`
			}
			if err := json.Unmarshal(b, &r); err != nil || r.Status != "success" {
				return "", errors.New("not a Loki labels response")
			}
			return fmt.Sprintf("Loki API: %d labels in the last 5 minutes", len(r.Data)), nil
		},
		pathHint: func(base *url.URL) string {
			if strings.HasSuffix(strings.TrimSuffix(base.Path, "/"), "/loki") {
				return "remove /loki from the URL; Detective adds /loki/api/v1 itself"
			}
			return "the URL should be where Loki's /loki/api/v1 is served from, including any path prefix of a proxy in front"
		},
	}
}

var promProbe = apiProbe{
	api:   "the Prometheus API",
	path:  "/api/v1/query",
	query: url.Values{"query": {"vector(1)"}},
	parse: func(b []byte) (string, error) {
		var r struct {
			Status string `json:"status"`
			Data   struct {
				ResultType string `json:"resultType"`
			} `json:"data"`
		}
		if err := json.Unmarshal(b, &r); err != nil || r.Status != "success" || r.Data.ResultType == "" {
			return "", errors.New("not a Prometheus query response")
		}
		return "Prometheus query API", nil
	},
	pathHint: func(base *url.URL) string {
		p := strings.TrimSuffix(base.Path, "/")
		switch {
		case strings.HasSuffix(p, "/api/v1"):
			return "remove /api/v1 from the URL; Detective adds it itself"
		case !strings.HasSuffix(p, "/prometheus"):
			return "Mimir and Cortex serve the Prometheus API under /prometheus: try " + base.JoinPath("prometheus").String()
		}
		return "the URL should be the Prometheus API root, including any path prefix of a proxy in front"
	},
}

var tempoProbe = apiProbe{
	api:   "the Tempo API",
	path:  "/api/v2/search/tags",
	query: url.Values{"scope": {"resource"}},
	parse: func(b []byte) (string, error) {
		var r struct {
			Scopes *[]json.RawMessage `json:"scopes"`
		}
		if err := json.Unmarshal(b, &r); err != nil || r.Scopes == nil {
			return "", errors.New("not a Tempo tags response")
		}
		return "Tempo search API", nil
	},
	pathHint: func(*url.URL) string {
		return "the URL should be Tempo's HTTP API root (where /api/search is served), including any path prefix of a proxy in front"
	},
}

func (c *Checker) lokiCaps(ctx context.Context, res *report.Section, cl *loki.Client) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	now := c.clock.Now()

	bi, err := cl.BuildInfo(ctx)
	res.AddCap(versionItem("Loki", bi.Version, err))

	_, err = cl.IndexStats(ctx, noMatchSelector, now.Add(-time.Hour), now)
	res.AddCap(featureItem("index stats", err, "large queries are sized before they run", "queries are bounded by time range only"))
	_, err = cl.Volume(ctx, noMatchSelector, now.Add(-time.Hour), now, nil)
	res.AddCap(featureItem("volume API", err, "", "not needed; entities come from the series API"))
	err = cl.Patterns(ctx, noMatchSelector, now.Add(-time.Hour), now)
	res.AddCap(featureItem("patterns API", err, "Loki's log patterns are used", "Detective mines log templates itself"))

	res.AddCap(historyItem(now, func(t time.Time) (bool, error) {
		labels, err := cl.Labels(ctx, t.Add(-time.Hour), t)
		return len(labels) > 0, err
	}))
}

func (c *Checker) promCaps(ctx context.Context, res *report.Section, cl *prom.Client) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	now := c.clock.Now()

	bi, err := cl.BuildInfo(ctx)
	product := bi.Application
	if product == "" {
		product = "Prometheus"
	}
	res.AddCap(versionItem(product, bi.Version, err))

	res.AddCap(scrapeIntervalItem(ctx, cl, now))
	res.AddCap(metricFamiliesItem(ctx, cl, now))

	if v, _, _, err := cl.Query(ctx, "count(up)", now); err == nil && vectorLen(v) == 0 {
		res.AddCap(report.Item{Name: "history", Status: report.Info, Detail: "unknown: there are no `up` series to look for"})
		return
	}
	res.AddCap(historyItem(now, func(t time.Time) (bool, error) {
		v, _, _, err := cl.Query(ctx, "count(up)", t)
		return vectorLen(v) > 0, err
	}))
}

func scrapeIntervalItem(ctx context.Context, cl *prom.Client, now time.Time) report.Item {
	const window = 10 * time.Minute
	v, _, _, err := cl.Query(ctx, "quantile(0.5, count_over_time(up[10m]))", now)
	if err != nil {
		return report.Item{Name: "scrape", Status: report.Warn, Detail: "can't tell the scrape interval: " + err.Error()}
	}
	vec, ok := v.(model.Vector)
	if !ok || len(vec) == 0 || vec[0].Value < 1 {
		return report.Item{Name: "scrape", Status: report.Info, Detail: "can't tell the scrape interval: no `up` samples in the last 10 minutes"}
	}
	interval := time.Duration(float64(window) / float64(vec[0].Value)).Round(time.Second)
	return report.Item{Name: "scrape", Status: report.Info, Detail: fmt.Sprintf("interval ≈ %s (median of `up`); rate windows and steps follow it", interval)}
}

// metricFamilies are the exporter families the detector catalogue builds on, and a metric that identifies each.
var metricFamilies = []struct{ name, metric string }{
	{"node_exporter", "node_uname_info"},
	{"container metrics", "container_cpu_usage_seconds_total"},
	{"kube-state-metrics", "kube_pod_info"},
	{"span metrics", "traces_spanmetrics_calls_total"},
	{"span metrics", "traces_span_metrics_calls_total"},
	{"service graphs", "traces_service_graph_request_total"},
}

func metricFamiliesItem(ctx context.Context, cl *prom.Client, now time.Time) report.Item {
	names := make([]string, 0, len(metricFamilies))
	for _, f := range metricFamilies {
		names = append(names, f.metric)
	}
	v, _, _, err := cl.Query(ctx, `group by (__name__) ({__name__=~"`+strings.Join(names, "|")+`"})`, now)
	if err != nil {
		return report.Item{Name: "metrics", Status: report.Warn, Detail: "can't look for exporter families: " + err.Error()}
	}
	present := map[string]bool{}
	if vec, ok := v.(model.Vector); ok {
		for _, s := range vec {
			present[string(s.Metric[model.MetricNameLabel])] = true
		}
	}
	var found, missing []string
	seen := map[string]bool{}
	for _, f := range metricFamilies {
		if present[f.metric] && !seen[f.name] {
			found = append(found, f.name)
			seen[f.name] = true
		}
	}
	for _, f := range metricFamilies {
		if !seen[f.name] {
			missing = append(missing, f.name)
			seen[f.name] = true
		}
	}
	detail := "found: " + orNone(found)
	if len(missing) > 0 {
		detail += "; not found: " + strings.Join(missing, ", ")
	}
	return report.Item{Name: "metrics", Status: report.Info, Detail: detail}
}

func (c *Checker) tempoCaps(ctx context.Context, res *report.Section, cl *tempo.Client) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	now := c.clock.Now()

	bi, err := cl.BuildInfo(ctx)
	res.AddCap(versionItem("Tempo", bi.Version, err))

	services, err := cl.TagValues(ctx, "resource.service.name", now.Add(-time.Hour), now)
	if err != nil {
		res.AddCap(report.Item{Name: "services", Status: report.Warn, Detail: "can't list services: " + err.Error()})
	} else {
		res.AddCap(report.Item{Name: "services", Status: report.Info, Detail: fmt.Sprintf("%d with traces in the last hour", len(services))})
	}

	_, err = cl.MetricsQueryRange(ctx, "{} | count_over_time()", now.Add(-5*time.Minute), now, 5*time.Minute, 0)
	res.AddCap(featureItem("TraceQL metrics", err, "", "trace detectors use span metrics or search instead"))
}

func versionItem(product, version string, err error) report.Item {
	switch {
	case err != nil:
		return report.Item{Name: "version", Status: report.Info, Detail: "unknown: " + shortError(err)}
	case version == "":
		return report.Item{Name: "version", Status: report.Info, Detail: "unknown"}
	}
	return report.Item{Name: "version", Status: report.Info, Detail: product + " " + strings.TrimPrefix(version, "v")}
}

// featureItem reports an optional backend feature: on when the probe succeeded, off when the backend answered 404.
func featureItem(name string, err error, onNote, offNote string) report.Item {
	switch {
	case err == nil:
		d := "on"
		if onNote != "" {
			d += ": " + onNote
		}
		return report.Item{Name: name, Status: report.OK, Detail: d}
	case conn.StatusCode(err) == 404:
		d := "off"
		if offNote != "" {
			d += ": " + offNote
		}
		return report.Item{Name: name, Status: report.Info, Detail: d}
	}
	return report.Item{Name: name, Status: report.Warn, Detail: "unknown: " + shortError(err)}
}

// historyItem finds how far back data goes, at the depths in historyDepths.
func historyItem(now time.Time, hasData func(time.Time) (bool, error)) report.Item {
	var deepest time.Duration
	for _, d := range historyDepths {
		ok, err := hasData(now.Add(-d))
		if err != nil {
			if deepest == 0 {
				return report.Item{Name: "history", Status: report.Warn, Detail: "can't tell: " + shortError(err)}
			}
			break
		}
		if !ok {
			break
		}
		deepest = d
	}
	switch {
	case deepest == 0:
		return report.Item{Name: "history", Status: report.Warn, Detail: "no data found a day back", Hint: "baselines need weeks of history; point Detective at the long-term store"}
	case deepest < baselineHistory:
		return report.Item{
			Name: "history", Status: report.Warn, Detail: fmt.Sprintf("data found %s back, but not %s", days(deepest), days(nextDepth(deepest))),
			Hint: "seasonal baselines need several weeks; a short-retention Prometheus that remote-writes elsewhere is the wrong source",
		}
	case deepest == historyDepths[len(historyDepths)-1]:
		return report.Item{Name: "history", Status: report.OK, Detail: "data found " + days(deepest) + " back"}
	}
	return report.Item{Name: "history", Status: report.OK, Detail: fmt.Sprintf("data found %s back, but not %s", days(deepest), days(nextDepth(deepest)))}
}

func nextDepth(d time.Duration) time.Duration {
	for _, h := range historyDepths {
		if h > d {
			return h
		}
	}
	return d
}

func days(d time.Duration) string {
	n := int(d.Hours() / 24)
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

func vectorLen(v model.Value) int {
	if vec, ok := v.(model.Vector); ok {
		return len(vec)
	}
	return 0
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// shortError drops the URL from an HTTP error, which the report already shows.
func shortError(err error) string {
	if he, ok := errors.AsType[*conn.HTTPError](err); ok {
		msg := conn.Message(he.Body)
		if msg == "" {
			return fmt.Sprintf("%d", he.StatusCode)
		}
		return fmt.Sprintf("%d: %s", he.StatusCode, msg)
	}
	return requestError(err)
}
