package runner

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// tempoSeries is one TraceQL metrics series in Tempo's JSON: an error pattern of service, n spans at t.
func tempoSeries(t *testing.T, service, name, message string, at time.Time, n int) any {
	t.Helper()
	var v any
	b, _ := json.Marshal(map[string]any{
		"labels": []map[string]any{
			{"key": "resource.service.name", "value": map[string]string{"stringValue": service}},
			{"key": "name", "value": map[string]string{"stringValue": name}},
			{"key": "statusMessage", "value": map[string]string{"stringValue": message}},
		},
		"samples": []map[string]any{{"timestampMs": strconv.FormatInt(at.UnixMilli(), 10), "value": n}},
	})
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestTracesStart: without TraceQL metrics in Tempo the trace detector stays off, saying why on the Status page; with
// them, a first start reads the history before any pattern is new, the patterns it knows are kept in the store, the
// next start takes them up rather than reading again, and a pattern Tempo hasn't shown raises a signal.
func TestTracesStart(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	start := func(f *testutil.FakeTempo) (*Runner, *testutil.FakeTempo) {
		t.Helper()
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		ep, err := conn.New("tempo", srv.URL, pconfig.DefaultHTTPClientConfig, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Detect: config.DefaultDetect(), Sources: config.Sources{Tempo: &config.Source{URL: srv.URL}}}
		r := &Runner{cfg: cfg, st: st, clk: clock.NewManual(now), logs: newLoggers(nil), reg: prometheus.NewRegistry(), m: newMetrics(prometheus.NewRegistry())}
		r.set = detect.NewSettings(cfg.Detect, time.UTC, time.Minute)
		if err := r.startTraces(ctx, &conn.Endpoints{Tempo: ep}, nil, mapping, now); err != nil {
			t.Fatal(err)
		}
		return r, f
	}

	off, _ := start(&testutil.FakeTempo{})
	if off.traces != nil || !off.tracesOff.Equal(now) {
		t.Fatalf("without TraceQL metrics: detector %v, off since %v", off.traces != nil, off.tracesOff)
	}
	if ps := off.problems(now); len(ps) != 1 || ps[0].Kind != ProblemTracesOff || !strings.Contains(ps[0].Text, "detect.traces.enabled: false") {
		t.Errorf("problems %+v", ps)
	}

	history := []any{tempoSeries(t, "checkout", "GET /cart", "context canceled", now.Add(-30*time.Hour), 4)}
	first, f := start(&testutil.FakeTempo{TraceQLMetric: true, MetricSeries: history})
	if first.traces == nil {
		t.Fatal("with TraceQL metrics, the detector is off")
	}
	if _, known := first.traces.d.Stats(); known != 1 {
		t.Fatalf("%d patterns known after reading the history, want 1", known)
	}
	if !strings.Contains(f.Queries[0], "!<< { status = error }") {
		t.Errorf("the probe's query %q", f.Queries[0])
	}
	first.saveTraces(ctx)

	next, f := start(&testutil.FakeTempo{TraceQLMetric: true})
	if _, known := next.traces.d.Stats(); known != 1 || len(f.Queries) != 1 {
		t.Fatalf("after a restart: %d known after %d queries; want the saved pattern, and only the probe", known, len(f.Queries))
	}
	// Counted in the minute after now, which Tempo dates at its end.
	f.MetricSeries = []any{
		tempoSeries(t, "checkout", "GET /cart", "context canceled", now.Add(time.Minute), 2),
		tempoSeries(t, "checkout", "POST /pay", "gateway timeout", now.Add(time.Minute), 3),
	}
	var res detect.Result
	next.evaluateTraces(ctx, now, now.Add(time.Minute), &res)
	if len(res.Opened) != 1 || !strings.Contains(res.Opened[0].Summary, `POST /pay failing with "gateway timeout"`) || !res.Opened[0].JoinOnly {
		t.Fatalf("opened %+v: want one join-only signal, for the new pattern", res.Opened)
	}
	if got := gauge(t, next.reg, "detective_trace_patterns"); got != 2 {
		t.Errorf("detective_trace_patterns = %v, want 2", got)
	}

	// Stopped with that signal open: the next run has it going on, and hands it to the candidate that holds it.
	next.saveTraces(ctx)
	last, _ := start(&testutil.FakeTempo{TraceQLMetric: true})
	key := res.Opened[0].Key()
	if kept := last.keepTraces(func(s detect.Signal) bool { return s.Key() == key }); len(kept) != 1 || len(last.traceSignals()) != 1 {
		t.Errorf("after a restart %d signals go on in their candidate, of %d open; want the one", len(kept), len(last.traceSignals()))
	}
}

// TestWorkerSpans: with Tempo, the live loop's evidence for a service's failing requests asks it what failed, through the
// query layer, which counts Detective's own requests.
func TestWorkerSpans(t *testing.T) {
	st, err := store.Open(t.Context(), pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	f := &testutil.FakeTempo{TraceQLMetric: true, MetricSeries: []any{tempoSeries(t, "orders", "PlaceOrder", "", now, 12)}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ep, err := conn.New("tempo", srv.URL, pconfig.DefaultHTTPClientConfig, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Detect: config.DefaultDetect(), Location: time.UTC, Sources: config.Sources{Tempo: &config.Source{URL: srv.URL}},
		LLM: &config.LLM{BaseURL: srv.URL, Model: "m"},
	}
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: cfg, st: st, clk: clock.NewManual(now), logs: newLoggers(nil), m: newMetrics(prometheus.NewRegistry()), red: red, load: query.NewLoad(time.Hour)}
	r.engine = detect.New(detect.NewSettings(cfg.Detect, time.UTC, time.Minute), detect.Sources{}, inventory.NewMapping(config.Entities{Preset: "compose"}), nil, nil)
	observed := ""
	if err := r.startWorker(t.Context(), &conn.Endpoints{Tempo: ep}, func(_ context.Context, req query.Request) { observed = req.Backend }); err != nil {
		t.Fatal(err)
	}
	c := correlate.Candidate{ID: "c", Start: now.Add(-10 * time.Minute), Signals: []detect.Signal{{
		ID: "s", Detector: config.DetectorDeviation, Name: "span_errors", Source: inventory.SourceMetrics, Labels: map[string]string{"service": "orders"},
		Start: now.Add(-10 * time.Minute), Query: `sum by (service) (rate(traces_spanmetrics_calls_total{status_code="STATUS_CODE_ERROR"}[4m]))`,
	}}}
	got := ""
	for _, it := range r.work.builder.Build(t.Context(), c, nil, now).Items {
		if it.Kind == "operations" {
			got = it.Text
		}
	}
	if !strings.Contains(got, "12 × PlaceOrder") || observed != query.BackendTempo {
		t.Errorf("the evidence says %q, and a request to %q was observed", got, observed)
	}
}
