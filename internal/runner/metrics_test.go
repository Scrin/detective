package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// TestExemplars serves a traced query's and LLM request's durations with their trace as an exemplar, in the
// OpenMetrics format a scraper asks for, and an untraced one without.
func TestExemplars(t *testing.T) {
	tracingtest.Record(t)
	reg := prometheus.NewRegistry()
	m := newMetrics(reg)
	ctx, span := tracing.Start(t.Context(), "query prometheus")
	m.observeQuery(ctx, query.Request{Backend: "prometheus", Took: 2 * time.Second})
	m.observeLLM(ctx, "triage", 30*time.Second, nil)
	m.observeQuery(context.Background(), query.Request{Backend: "loki", Took: time.Second})
	span.End()

	srv := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true}))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept", "application/openmetrics-text;version=1.0.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	id := span.SpanContext().TraceID().String()
	for _, want := range []string{
		`detective_query_duration_seconds_bucket{backend="prometheus",le="2.5"} 1 # {trace_id="` + id + `"} 2`,
		`detective_llm_request_duration_seconds_bucket{purpose="triage",result="ok",le="30.0"} 1 # {trace_id="` + id + `"} 30`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("no %s in\n%s", want, grep(string(body), "_bucket"))
		}
	}
	if strings.Contains(grep(string(body), `backend="loki"`), "trace_id") {
		t.Error("an untraced query has an exemplar")
	}
}

// desc is c's description, which names it.
func desc(c prometheus.Collector) string {
	ch := make(chan *prometheus.Desc, 1)
	c.Describe(ch)
	return (<-ch).String()
}

func grep(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// TestDecisionsCounted turns what an evaluation, the intake, the classifier, the store and the LLM report into
// their metrics.
func TestDecisionsCounted(t *testing.T) {
	m := newMetrics(prometheus.NewRegistry())
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	res := detect.Result{
		Closed:       []detect.Signal{{Detector: "deviation"}, {Detector: "template"}},
		HeldBack:     []detect.NearMiss{{Detector: "shift", Reason: detect.HeldInconsistent}, {Detector: "shift", Reason: detect.HeldInconsistent}},
		SeriesEvents: []string{detect.SeriesAppeared, detect.SeriesGone, detect.SeriesGone},
		Signals:      []detect.SignalStat{{Name: "cpu", Series: 12, Took: 1500 * time.Millisecond}},
	}
	m.observe(res, now, now, now, nil, nil, nil)
	m.intake(detect.IntakeStats{
		Lines: map[string]int{"web": 40}, ReadsOK: map[string]int{"web": 2}, ReadsFailed: map[string]int{"db": 1},
		Truncated: map[string]int{"web": 1}, NewTemplates: map[string]int{"web": 3}, Signatures: map[string]int{"oom_killed": 2}, FellBack: 1,
	}, map[string]time.Time{"web": now.Add(-90 * time.Second)}, now)
	m.classes([]string{"a", "b", "c"}, map[string]string{"a": "error", "b": "info"})
	m.stored(store.Stats{Bytes: map[string]int64{"findings": 4096}, Rows: map[string]int{"findings": 7}, Snapshots: map[string]int64{"baselines": 100}})
	m.observeStore(t.Context(), store.OpRead, time.Millisecond, nil)
	m.observeStore(t.Context(), store.OpRead, time.Millisecond, nil)
	m.observeStore(t.Context(), store.OpCandidate, time.Second, errors.New("connection refused"))
	m.observeLLM(t.Context(), "classify", time.Second, &conn.HTTPError{StatusCode: 429})

	for _, c := range []struct {
		c    prometheus.Collector
		want map[string]float64
	}{
		{m.signalsClosed, map[string]float64{`detector="deviation"`: 1, `detector="template"`: 1}},
		{m.heldBack, map[string]float64{`detector="shift",reason="inconsistent"`: 2}},
		{m.seriesEvents, map[string]float64{`event="appeared"`: 1, `event="gone"`: 2}},
		{m.signalSeries, map[string]float64{`signal="cpu"`: 12}},
		{m.signalSeconds, map[string]float64{`signal="cpu"`: 1.5}},
		{m.logLines, map[string]float64{`scope="web"`: 40}},
		{m.logReads, map[string]float64{`result="ok",scope="web"`: 2, `result="error",scope="db"`: 1}},
		{m.logTruncated, map[string]float64{`scope="web"`: 1}},
		{m.templatesCreated, map[string]float64{`scope="web"`: 3}},
		{m.signatures, map[string]float64{`signature="oom_killed"`: 2}},
		{m.fellBack, map[string]float64{"": 1}},
		{m.logReadLag, map[string]float64{`scope="web"`: 90}},
		{m.classified, map[string]float64{`class="error"`: 1, `class="info"`: 1, `class="unanswered"`: 1}},
		{m.storeBytes, map[string]float64{`table="findings"`: 4096}},
		{m.storeRows, map[string]float64{`table="findings"`: 7}},
		{m.storeSeconds, map[string]float64{`op="read",result="ok"`: 2, `op="candidate",result="error"`: 1}},
		{m.snapshotBytes, map[string]float64{`kind="baselines"`: 100}},
		{m.llmErrors, map[string]float64{`class="rate_limited",purpose="classify"`: 1}},
	} {
		if got := series(c.c); !maps.Equal(got, c.want) {
			t.Errorf("%s = %v, want %v", desc(c.c), got, c.want)
		}
	}
}

// TestCountersStartAtZero: the series the shipped alert rules count are there at 0 from the start, as a series made
// at its first event starts at 1, which increase() doesn't see: after a restart, a single ERROR logged, store failure
// or cap reached wouldn't alert. And every value set at 0 that the code fixes is one the metrics reference lists for
// that metric, so the lists here keep to what the reference says the code counts.
// TestHistoryTakenUp: a start that read some signals' history whole counts the others as restored, not fewer (as at
// the v0.4.0 upgrade, which counted 3 restored and 30 read whole as -27 restored).
func TestHistoryTakenUp(t *testing.T) {
	m := newMetrics(prometheus.NewRegistry())
	cold := map[string]string{}
	for i := range 30 {
		cold[fmt.Sprint("signal", i)] = "the signal's query or the history settings changed"
	}
	m.historyTakenUp(detect.Restored{Signals: []string{"a", "b", "c"}, Cold: cold})
	if got := series(m.startHistory); got[`how="restored"`] != 3 || got[`how="read_whole"`] != 30 {
		t.Errorf("start history %v, want 3 restored and 30 read whole", got)
	}
}

func TestCountersStartAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newMetrics(reg)
	m.zero(&config.Config{
		Scopes:        []config.Scope{{Name: "app"}},
		Suppress:      []config.Suppress{{Name: "noise", Action: config.SuppressQuiet}},
		Alertmanagers: make([]config.Alertmanager, 2),
	})
	m.zeroTriage("triage/1", []llm.Tool{{Function: llm.ToolFunction{Name: "query_metrics"}}})
	newMLMetrics(reg)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string][]map[string]string{}
	for _, mf := range mfs {
		for _, s := range mf.GetMetric() {
			ls := map[string]string{}
			for _, l := range s.GetLabel() {
				ls[l.GetName()] = l.GetValue()
			}
			series[mf.GetName()] = append(series[mf.GetName()], ls)
		}
	}
	if got := series["detective_judgements_total"]; len(got) == 0 {
		t.Fatal("no judgements' series at the start")
	}

	rules, err := os.ReadFile("../../deploy/prometheus/detective-rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The server's own, which its tests check.
	elsewhere := map[string]bool{"detective_auth_refused_total": true}
	selector := regexp.MustCompile(`(detective_\w+_total)(\{[^}]*\})?\[`)
	matcher := regexp.MustCompile(`(\w+)=(~?)"([^"]*)"`)
	for _, sel := range selector.FindAllStringSubmatch(string(rules), -1) {
		name := sel[1]
		if elsewhere[name] {
			continue
		}
		if len(series[name]) == 0 {
			t.Errorf("%s: no series at the start", name)
			continue
		}
		for _, mt := range matcher.FindAllStringSubmatch(sel[2], -1) {
			values := []string{mt[3]}
			if mt[2] == "~" {
				values = strings.Split(mt[3], "|")
			}
			for _, v := range values {
				if !slices.ContainsFunc(series[name], func(ls map[string]string) bool { return ls[mt[1]] == v }) {
					t.Errorf("%s{%s=%q}: no series at the start, which an alert rule counts", name, mt[1], v)
				}
			}
		}
	}

	doc, err := os.ReadFile("../../docs/technical/metrics.md")
	if err != nil {
		t.Fatal(err)
	}
	// Labels whose values come from the configuration, the prompt or the tools, which the reference names but doesn't
	// list.
	configured := map[string]bool{"scope": true, "rule": true, "alertmanager": true, "component": true, "prompt": true, "tool": true}
	rows := slices.Collect(strings.Lines(string(doc)))
	// listed reports whether the metric's row lists value, or, where the row only names the label, as
	// detective_llm_retries_total's purpose, a row that lists the label's values does.
	listed := func(name, label, value string) bool {
		for _, row := range rows {
			if strings.HasPrefix(row, "| `"+name+"` |") && strings.Contains(row, "`"+value+"`") {
				return true
			}
		}
		for _, row := range rows {
			if strings.Contains(row, "`"+label+"`: ") && strings.Contains(row, "`"+value+"`") {
				return true
			}
		}
		return false
	}
	missing := map[string]bool{}
	for _, mf := range mfs {
		if mf.GetType() != dto.MetricType_COUNTER || !strings.HasPrefix(mf.GetName(), "detective_") {
			continue
		}
		for _, s := range mf.GetMetric() {
			for _, l := range s.GetLabel() {
				if !configured[l.GetName()] && !listed(mf.GetName(), l.GetName(), l.GetValue()) {
					missing[fmt.Sprintf("%s{%s=%q}", mf.GetName(), l.GetName(), l.GetValue())] = true
				}
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(missing)) {
		t.Errorf("%s is set at 0, but the metrics reference doesn't list it", k)
	}
}
