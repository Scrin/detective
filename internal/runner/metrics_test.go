package runner

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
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
