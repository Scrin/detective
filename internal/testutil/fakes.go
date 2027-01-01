package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func distinct(sets []map[string]string, labels []string) []map[string]string {
	var out []map[string]string
	seen := map[string]bool{}
	for _, s := range sets {
		m := map[string]string{}
		var key strings.Builder
		for _, l := range labels {
			if v, ok := s[l]; ok {
				m[l] = v
				fmt.Fprintf(&key, "%s=%q,", l, v)
			}
		}
		if !seen[key.String()] {
			seen[key.String()] = true
			out = append(out, m)
		}
	}
	return out
}

func labelNames(sets []map[string]string) []string {
	var names []string
	for _, s := range sets {
		for k := range s {
			if !slices.Contains(names, k) {
				names = append(names, k)
			}
		}
	}
	slices.Sort(names)
	return names
}

// FakeLoki serves the parts of the Loki API Detective uses.
type FakeLoki struct {
	Streams  []map[string]string
	Patterns bool
	Volume   bool
	// HistoryDays is how far back data goes; 0 means 400 days.
	HistoryDays int
}

func (f *FakeLoki) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch p := r.URL.Path; {
	case p == "/loki/api/v1/status/buildinfo":
		writeJSON(w, map[string]string{"version": "3.5.0"})
	case p == "/loki/api/v1/labels":
		names := labelNames(f.Streams)
		if f.before(r.URL.Query().Get("end")) {
			names = nil
		}
		writeJSON(w, map[string]any{"status": "success", "data": names})
	case strings.HasPrefix(p, "/loki/api/v1/label/") && strings.HasSuffix(p, "/values"):
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/loki/api/v1/label/"), "/values")
		var vals []string
		for _, s := range f.Streams {
			if v, ok := s[name]; ok && !slices.Contains(vals, v) {
				vals = append(vals, v)
			}
		}
		writeJSON(w, map[string]any{"status": "success", "data": vals})
	case p == "/loki/api/v1/series":
		var out []map[string]string
		for _, s := range f.Streams {
			for _, m := range r.URL.Query()["match[]"] {
				if selectorMatches(m, s) {
					out = append(out, s)
					break
				}
			}
		}
		writeJSON(w, map[string]any{"status": "success", "data": out})
	case p == "/loki/api/v1/index/stats":
		writeJSON(w, map[string]int{"streams": 0, "chunks": 0, "entries": 0, "bytes": 0})
	case p == "/loki/api/v1/index/volume" && f.Volume:
		writeJSON(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": []any{}}})
	case p == "/loki/api/v1/patterns" && f.Patterns:
		writeJSON(w, map[string]any{"status": "success", "data": []any{}})
	default:
		http.NotFound(w, r)
	}
}

// before reports whether the nanosecond timestamp end is older than the fake's history.
func (f *FakeLoki) before(end string) bool {
	days := f.HistoryDays
	if days == 0 {
		days = 400
	}
	var ns int64
	if _, err := fmt.Sscan(end, &ns); err != nil || ns == 0 {
		return false
	}
	return time.Unix(0, ns).Before(time.Now().Add(-time.Duration(days) * 24 * time.Hour))
}

var matcherRE = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|=)\s*"([^"]*)"`)

// selectorMatches evaluates simple selectors with = and =~ matchers.
func selectorMatches(sel string, labels map[string]string) bool {
	for _, m := range matcherRE.FindAllStringSubmatch(sel, -1) {
		v, ok := labels[m[1]]
		switch m[2] {
		case "=":
			if v != m[3] {
				return false
			}
		case "=~":
			re, err := regexp.Compile("^(?:" + m[3] + ")$")
			if err != nil || !ok && !re.MatchString("") || !re.MatchString(v) {
				return false
			}
		}
	}
	return true
}

// FakeProm serves the parts of the Prometheus API Detective uses, over a fixed set of series.
// Series carry their metric name in __name__.
type FakeProm struct {
	Series []map[string]string
	// HistoryDays is how far back data goes; 0 means 400 days.
	HistoryDays int
}

var groupByRE = regexp.MustCompile(`^group by \(([^)]*)\) \((.*)\)$`)

func (f *FakeProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	switch r.URL.Path {
	case "/api/v1/status/buildinfo":
		writeJSON(w, map[string]any{"status": "success", "data": map[string]string{"application": "Grafana Mimir", "version": "2.17.0"}})
	case "/api/v1/labels":
		writeJSON(w, map[string]any{"status": "success", "data": labelNames(f.Series)})
	case "/api/v1/query":
		f.query(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *FakeProm) query(w http.ResponseWriter, r *http.Request) {
	q := r.Form.Get("query")
	ts := float64(time.Now().Unix())
	if t := r.Form.Get("time"); t != "" {
		_, _ = fmt.Sscan(t, &ts)
	}
	days := f.HistoryDays
	if days == 0 {
		days = 400
	}
	old := time.Unix(int64(ts), 0).Before(time.Now().Add(-time.Duration(days) * 24 * time.Hour))
	sample := func(metric map[string]string, v string) map[string]any {
		if metric == nil {
			metric = map[string]string{}
		}
		return map[string]any{"metric": metric, "value": []any{ts, v}}
	}
	var result []any
	ups := 0
	for _, s := range f.Series {
		if s["__name__"] == "up" {
			ups++
		}
	}
	switch {
	case q == "vector(1)":
		result = append(result, sample(nil, "1"))
	case q == "count(up)":
		if ups > 0 && !old {
			result = append(result, sample(nil, fmt.Sprint(ups)))
		}
	case q == "quantile(0.5, count_over_time(up[10m]))":
		if ups > 0 {
			result = append(result, sample(nil, "10"))
		}
	case groupByRE.MatchString(q):
		m := groupByRE.FindStringSubmatch(q)
		by := strings.Split(m[1], ",")
		for i := range by {
			by[i] = strings.TrimSpace(by[i])
		}
		var matching []map[string]string
		for _, s := range f.Series {
			if seriesMatches(m[2], s) {
				matching = append(matching, s)
			}
		}
		for _, d := range distinct(matching, by) {
			result = append(result, sample(d, "1"))
		}
	default:
		writeJSON(w, map[string]any{"status": "error", "errorType": "bad_data", "error": "fake can't evaluate " + q})
		return
	}
	writeJSON(w, map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
}

// seriesMatches evaluates a bare metric name or a {__name__=~"..."} selector.
func seriesMatches(sel string, s map[string]string) bool {
	if strings.HasPrefix(sel, "{") {
		return selectorMatches(sel, s)
	}
	return s["__name__"] == sel
}

// FakeTempo serves the parts of the Tempo API Detective uses. With TraceQLMetric, a metrics query answers MetricSeries,
// series in Tempo's JSON form; Queries records the TraceQL each was asked, a search answers SearchTraces, and a trace's
// ID the trace in Traces, as JSON.
type FakeTempo struct {
	Services      []string
	TraceQLMetric bool
	MetricSeries  []any
	SearchTraces  []map[string]any
	Traces        map[string]json.RawMessage
	Queries       []string
}

func (f *FakeTempo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/status/buildinfo":
		writeJSON(w, map[string]string{"version": "v2.8.0"})
	case "/api/v2/search/tags":
		writeJSON(w, map[string]any{"scopes": []map[string]any{{"name": "resource", "tags": []string{"service.name", "host.name"}}}})
	case "/api/v2/search/tag/resource.service.name/values":
		var vals []map[string]string
		for _, s := range f.Services {
			vals = append(vals, map[string]string{"type": "string", "value": s})
		}
		writeJSON(w, map[string]any{"tagValues": vals})
	case "/api/metrics/query_range":
		if !f.TraceQLMetric {
			http.NotFound(w, r)
			return
		}
		f.Queries = append(f.Queries, r.URL.Query().Get("q"))
		series := f.MetricSeries
		if series == nil {
			series = []any{}
		}
		writeJSON(w, map[string]any{"series": series})
	case "/api/search":
		f.Queries = append(f.Queries, r.URL.Query().Get("q"))
		traces := f.SearchTraces
		if traces == nil {
			traces = []map[string]any{}
		}
		writeJSON(w, map[string]any{"traces": traces})
	default:
		id, ok := strings.CutPrefix(r.URL.Path, "/api/v2/traces/")
		if trace := f.Traces[id]; ok && trace != nil {
			writeJSON(w, map[string]any{"trace": trace})
			return
		}
		http.NotFound(w, r)
	}
}

// FakeGrafana serves the parts of the Grafana API Detective uses, and proxies datasources to handlers.
type FakeGrafana struct {
	OrgID       int64
	Datasources []map[string]string
	// Proxied maps a datasource UID to the handler behind it.
	Proxied     map[string]http.Handler
	Permissions map[string][]string
	// Dashboards maps a dashboard's UID to its URL path, such as /d/detective/detective.
	Dashboards map[string]string
}

func (f *FakeGrafana) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := r.Header.Get("X-Grafana-Org-Id"); h != "" && h != fmt.Sprint(f.OrgID) {
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(w, map[string]string{"message": "API key does not belong to the requested organization"})
		return
	}
	p := r.URL.Path
	if rest, ok := strings.CutPrefix(p, "/api/datasources/proxy/uid/"); ok {
		uid, _, _ := strings.Cut(rest, "/")
		h, ok := f.Proxied[uid]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]string{"message": "Unable to find datasource"})
			return
		}
		http.StripPrefix("/api/datasources/proxy/uid/"+uid, h).ServeHTTP(w, r)
		return
	}
	switch {
	case p == "/api/health":
		writeJSON(w, map[string]string{"database": "ok", "version": "12.2.0"})
	case p == "/api/org":
		writeJSON(w, map[string]any{"id": f.OrgID, "name": "Main Org."})
	case p == "/api/datasources":
		writeJSON(w, f.Datasources)
	case strings.HasPrefix(p, "/api/datasources/uid/"):
		uid := strings.TrimPrefix(p, "/api/datasources/uid/")
		for _, ds := range f.Datasources {
			if ds["uid"] == uid {
				writeJSON(w, ds)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]string{"message": "Data source not found"})
	case p == "/api/access-control/user/permissions":
		writeJSON(w, f.Permissions)
	case strings.HasPrefix(p, "/api/dashboards/uid/"):
		u, ok := f.Dashboards[strings.TrimPrefix(p, "/api/dashboards/uid/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]string{"message": "Dashboard not found"})
			return
		}
		writeJSON(w, map[string]any{"meta": map[string]string{"url": u}})
	default:
		http.NotFound(w, r)
	}
}

// FakeAlertmanager serves Alertmanager's status with a configuration file.
type FakeAlertmanager struct {
	Config string
	Peers  int
}

func (f *FakeAlertmanager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v2/status" {
		http.NotFound(w, r)
		return
	}
	peers := make([]map[string]string, f.Peers)
	for i := range peers {
		peers[i] = map[string]string{"name": fmt.Sprint("peer", i), "address": fmt.Sprintf("10.0.0.%d:9094", i)}
	}
	writeJSON(w, map[string]any{
		"cluster":     map[string]any{"name": "self", "status": "ready", "peers": peers},
		"config":      map[string]string{"original": f.Config},
		"versionInfo": map[string]string{"version": "0.28.1"},
		"uptime":      "2026-10-30T00:00:00Z",
	})
}
