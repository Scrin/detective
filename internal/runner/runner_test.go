package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pconfig "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/store"
)

// TestResumeLeftOpen restarts with two candidates the earlier run left open: one still active and triaged, one whose
// signal had ended. Both go back in the correlator with their annotations and the finding, unchanged while they
// linger; once nothing has come back for correlate.Linger, the active one ends at the earlier run's last evaluation
// and keeps its verdict on the annotation, and the quiet one ends where it went quiet.
func TestResumeLeftOpen(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	requests := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requests[r.Method+" "+r.URL.Path] = body
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	ep, err := conn.New("grafana annotations", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "detective.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	t0 := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	web := inventory.Entity{Scope: inventory.Ref{Label: "service", Value: "web"}}
	still := correlate.Candidate{
		ID: "still", Start: t0, LastActive: t0, Title: "web latency rose",
		Signals: []detect.Signal{{ID: "a", Detector: "shift", Entity: web, Start: t0, Summary: "p95 rose"}},
	}
	// The burst ended a quarter of an hour before the stop, so it was lingering.
	quiet := correlate.Candidate{
		ID: "quiet", Start: t0, LastActive: t0.Add(45 * time.Minute), Title: "web log burst",
		Signals: []detect.Signal{{ID: "b", Detector: "deviation", Entity: web, Start: t0, End: t0.Add(45 * time.Minute), Summary: "more lines"}},
	}
	for id, c := range map[int64]correlate.Candidate{5: still, 6: quiet} {
		if err := st.SaveCandidate(ctx, c, id, t0); err != nil {
			t.Fatal(err)
		}
	}
	cs := &agent.Case{Candidate: "still", Verdict: &agent.Verdict{
		Verdict: "anomaly", Severity: "warning", Confidence: "medium", Title: "web p95 stuck at a second", Summary: "Slow.",
	}}
	if err := st.SaveFinding(ctx, finding.New(still, cs), cs, t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	evaluated := t0.Add(time.Hour)
	if err := st.SetCursor(ctx, "evaluated", evaluated); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Location = time.UTC
	set := detect.NewSettings(cfg.Detect, time.UTC, time.Minute)
	clk := clock.NewManual(evaluated.Add(2 * time.Minute))
	r := &Runner{
		cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clk, st: st, set: set,
		m: newMetrics(prometheus.NewRegistry()), ann: finding.NewAnnotator(ep, []string{"detective"}, ""),
		corr: correlate.New(time.UTC), engine: detect.New(set, detect.Sources{}, inventory.Mapping{}, nil, nil), load: query.NewLoad(time.Hour),
		annotated: map[string]annotated{}, annIDs: map[string]int64{}, findings: map[string]*finding.Finding{}, pending: map[string]*pendingTriage{},
		lastSeen: map[string]correlate.Candidate{},
	}
	if err := r.resumeLeftOpen(ctx); err != nil {
		t.Fatal(err)
	}
	if open := r.corr.Open(); len(open) != 2 || r.findings["still"] == nil || r.annotated["still"].id != 5 || r.annotated["quiet"].id != 6 {
		t.Fatalf("resumed: open %d, findings %v, annotated %v", len(open), r.findings, r.annotated)
	}

	// While they linger, nothing about them changes.
	r.tick(ctx, evaluated.Add(time.Minute), evaluated.Add(2*time.Minute))
	if len(requests) != 0 || len(r.corr.Open()) != 2 {
		t.Fatalf("while lingering: requests %v, open %d", requests, len(r.corr.Open()))
	}

	clk.Set(evaluated.Add(correlate.Linger + time.Minute))
	r.tick(ctx, evaluated.Add(2*time.Minute), evaluated.Add(correlate.Linger))
	a := requests["PATCH /api/annotations/5"]
	tags, _ := json.Marshal(a["tags"])
	if a["timeEnd"] != float64(evaluated.UnixMilli()) {
		t.Errorf("the active candidate's annotation ends at %v, want the last evaluation %d", a["timeEnd"], evaluated.UnixMilli())
	}
	if !strings.Contains(string(tags), `"severity:warning"`) || !strings.Contains(string(tags), `"verdict:anomaly"`) {
		t.Errorf("the active candidate's annotation lost its verdict: tags %s", tags)
	}
	if text, _ := a["text"].(string); !strings.HasPrefix(text, "web p95 stuck at a second") {
		t.Errorf("the active candidate's annotation lost its finding: %q", text)
	}
	b := requests["PATCH /api/annotations/6"]
	if b["timeEnd"] != float64(quiet.LastActive.UnixMilli()) {
		t.Errorf("the quiet candidate's annotation ends at %v, want where it was last active", b["timeEnd"])
	}
	if tags, _ := b["tags"].([]any); slices.ContainsFunc(tags, func(t any) bool { return strings.HasPrefix(t.(string), "severity:") }) {
		t.Errorf("an untriaged candidate's annotation has a severity: %v", tags)
	}
	if _, ok := requests["POST /api/annotations"]; ok {
		t.Error("a resumed candidate got a new annotation")
	}

	if open, err := st.OpenCandidates(ctx); err != nil || len(open) != 0 {
		t.Errorf("open candidates after they ended: %v, %v", open, err)
	}
	f, kept, err := st.Finding(ctx, "still")
	if err != nil {
		t.Fatal(err)
	}
	if !f.End.Equal(evaluated) {
		t.Errorf("the finding ends at %v, want %v", f.End, evaluated)
	}
	if kept.Verdict == nil {
		t.Error("ending the finding dropped its case")
	}
}

// TestSummary counts a period's work from Detective's own metrics, so the summary agrees with /metrics.
func TestSummary(t *testing.T) {
	var buf bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}})
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	t0 := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	r := &Runner{
		cfg: &config.Config{Log: config.Log{SummaryEvery: model.Duration(time.Hour)}}, logs: newLoggers(log), reg: reg, m: newMetrics(reg),
		corr: correlate.New(time.UTC), pending: map[string]*pendingTriage{},
	}
	r.log = r.logs.runner
	r.m.evaluations.WithLabelValues("ok").Add(3) // before the period: not counted
	r.startSummary(t0)
	r.m.evaluations.WithLabelValues("ok").Add(60)
	r.m.evaluations.WithLabelValues("error").Inc()
	r.m.findings.WithLabelValues("expected", "info").Add(2)
	r.m.findings.WithLabelValues("anomaly", "warning").Inc()
	r.m.feedback.WithLabelValues("useful").Inc()
	r.summary.wouldNotify = 1
	r.maybeSummarise(t0.Add(59 * time.Minute))
	if buf.Len() != 0 {
		t.Fatalf("a summary before its period was up: %s", buf.String())
	}
	r.maybeSummarise(t0.Add(time.Hour))
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("%s: %v", buf.String(), err)
	}
	findings, _ := line["findings"].(map[string]any)
	if line["msg"] != "summary" || line["level"] != "INFO" || line["period"] != "1h0m0s" || line["evaluations"] != float64(60) ||
		line["evaluations_failed"] != float64(1) || findings["expected"] != float64(2) || findings["anomaly"] != float64(1) ||
		line["would_notify"] != float64(1) || line["feedback"] != float64(1) {
		t.Errorf("summary = %v", line)
	}
	if r.summary.wouldNotify != 0 || !r.summary.at.Equal(t0.Add(time.Hour)) {
		t.Errorf("the next period didn't start: %+v", r.summary)
	}
}

// TestCantStart checks that a start that fails is logged at CRITICAL, as JSON a log collector reads, with why.
func TestCantStart(t *testing.T) {
	var buf bytes.Buffer
	log, levels, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Location, cfg.DataDir = time.UTC, filepath.Join(file, "data") // a directory under a file can't be made
	if err := Run(t.Context(), &cfg, log, levels); err == nil {
		t.Fatal("Run started without a data directory")
	}
	var last map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if err := json.Unmarshal([]byte(l), &last); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
	}
	if last["level"] != "CRITICAL" || last["msg"] != "can't start" || !strings.Contains(last["err"].(string), "data_dir") {
		t.Errorf("last line = %v, want CRITICAL can't start, with the data_dir error", last)
	}
	if !strings.Contains(buf.String(), `"msg":"starting"`) || !strings.Contains(buf.String(), `"msg":"configuration"`) {
		t.Errorf("no starting and configuration lines before it: %s", buf.String())
	}
}

// TestSelfBackends names each backend for the evidence of Detective's own load, by the host Detective reaches it at.
func TestSelfBackends(t *testing.T) {
	cfg, err := config.Parse([]byte(`
sources:
  prometheus: { url: "https://metrics.example.com/prometheus" }
  loki: { grafana_datasource_uid: logs }
  grafana: { url: "https://grafana.example.com" }
`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got := selfBackends(cfg)
	if got["prometheus"] != "the metrics store at metrics.example.com" || got["loki"] != "Loki through Grafana at grafana.example.com" || len(got) != 2 {
		t.Errorf("backends = %v", got)
	}
}
