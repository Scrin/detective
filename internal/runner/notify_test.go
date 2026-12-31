package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// alertSink is an Alertmanager that refuses alerts while down, and records those it takes.
type alertSink struct {
	mu   sync.Mutex
	down bool
	got  [][]alertmanager.Alert
}

func (a *alertSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	var alerts []alertmanager.Alert
	_ = json.NewDecoder(r.Body).Decode(&alerts)
	a.got = append(a.got, alerts)
}

func (a *alertSink) set(down bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down = down
}

func (a *alertSink) received() [][]alertmanager.Alert {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.got
}

func notifyRunner(t *testing.T, sink http.Handler, t0 time.Time) *Runner {
	t.Helper()
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	ep, err := conn.New("alertmanager", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Default()
	cfg.Location, cfg.Notify.Shadow = time.UTC, false
	return &Runner{
		cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clock.NewManual(t0), st: st, m: newMetrics(prometheus.NewRegistry()),
		work: newWorker(), notifier: finding.NewNotifier([]*alertmanager.Client{alertmanager.New(ep)}, cfg.Notify.Alertmanager),
		pending: map[string]*pendingTriage{}, findings: map[string]*finding.Finding{}, lastSeen: map[string]correlate.Candidate{},
		annIDs: map[string]int64{}, annotated: map[string]annotated{}, capped: map[string]int{}, failing: map[string]readFailure{},
		unsent: map[string]bool{}, corr: correlate.New(time.UTC),
	}
}

// TestNotifyMarksCandidate: a finding that notifies marks its candidate, as does one that would in shadow mode, so the
// correlator never folds it into another; one that doesn't qualify leaves its candidate unmarked.
func TestNotifyMarksCandidate(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	r := notifyRunner(t, &alertSink{}, t0)
	var signals []detect.Signal
	for i, host := range []string{"db1", "db2", "db3"} {
		signals = append(signals, detect.Signal{
			ID: "disk_" + host, Detector: "saturation", Start: t0.Add(time.Duration(i) * time.Minute),
			Entity: inventory.Entity{Scope: inventory.Ref{Label: "host", Value: host}},
		})
	}
	r.corr.Update(detect.Result{Opened: signals}, t0.Add(3*time.Minute))
	ids := map[string]string{}
	for _, c := range r.corr.Open() {
		ids[c.Signals[0].ID] = c.ID
	}
	f := func(signal, verdict string) *finding.Finding {
		return &finding.Finding{ID: ids[signal], Start: t0, Verdict: agent.Verdict{Verdict: verdict, Severity: "warning", Confidence: "high", Title: signal}}
	}
	r.notify(ctx, f("disk_db1", "anomaly"), t0.Add(4*time.Minute))
	r.cfg.Notify.Shadow = true
	r.notify(ctx, f("disk_db2", "anomaly"), t0.Add(4*time.Minute))
	r.notify(ctx, f("disk_db3", "expected"), t0.Add(4*time.Minute))
	marked := map[string]bool{}
	for _, c := range r.corr.Open() {
		marked[c.Signals[0].ID] = c.Notified
	}
	if want := map[string]bool{"disk_db1": true, "disk_db2": true, "disk_db3": false}; !maps.Equal(marked, want) {
		t.Errorf("marked %v, want %v: the sent one and the shadowed one", marked, want)
	}
}

// TestNotifyRetries sends a finding whose first notification failed once Alertmanager takes alerts again, and drops
// one whose candidate ended first.
func TestNotifyRetries(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{down: true}
	r := notifyRunner(t, sink, t0)
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
	c := correlate.Candidate{ID: "disk@1", Fingerprint: "disk", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "disk", Entity: host, Start: t0}}}
	r.pending[c.ID] = &pendingTriage{due: t0.Add(settleFor), first: t0, signals: 1}
	r.triage(ctx, t0.Add(3*time.Minute), []correlate.Candidate{c}, nil)
	job := <-r.work.triage
	r.work.triaged <- triaged{candidate: job.candidate, cs: &agent.Case{Candidate: c.ID, Verdict: &agent.Verdict{
		Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "disk full by noon", Summary: "S.",
	}}}
	r.triage(ctx, t0.Add(4*time.Minute), []correlate.Candidate{c}, nil)
	if !r.unsent[c.ID] || r.findings[c.ID].Notified {
		t.Fatalf("after a failed send: unsent %v, finding %+v", r.unsent, r.findings[c.ID])
	}
	r.sendUnsent(ctx, t0.Add(5*time.Minute))
	if !r.unsent[c.ID] || len(sink.received()) != 0 {
		t.Fatalf("sent while Alertmanager was down: %v", sink.received())
	}
	sink.set(false)
	r.sendUnsent(ctx, t0.Add(6*time.Minute))
	stored, err := r.st.FindingOf(ctx, c.ID)
	if err != nil || r.unsent[c.ID] || !stored.Notified || len(sink.received()) != 1 || sink.received()[0][0].Labels["severity"] != "warning" {
		t.Fatalf("after Alertmanager came back: unsent %v, stored %+v, %v, alerts %v", r.unsent, stored, err, sink.received())
	}

	// A finding whose candidate ends before it could be sent isn't sent.
	r.unsent["gone@1"] = true
	r.sendUnsent(ctx, t0.Add(7*time.Minute))
	if r.unsent["gone@1"] || len(sink.received()) != 1 {
		t.Errorf("a finding no longer open: unsent %v, alerts %d", r.unsent, len(sink.received()))
	}
}

// TestNotifyUntriaged notifies a critical candidate the LLM hasn't judged after half an hour, as untriaged and
// critical; the triage that comes later follows it as a judgement again, and resolves the alert when it's harmless.
func TestNotifyUntriaged(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
	c := correlate.Candidate{
		ID: "oom@1", Fingerprint: "oom", Start: t0, Critical: true, Title: "the OOM killer ran on db1",
		Signals: []detect.Signal{{ID: "oom", Entity: host, Start: t0, Critical: true}},
	}
	r.pending[c.ID] = &pendingTriage{due: t0.Add(settleFor), first: t0, signals: 1}
	r.triage(ctx, t0.Add(3*time.Minute), []correlate.Candidate{c}, nil)
	job := <-r.work.triage // the LLM doesn't answer for now
	r.triage(ctx, t0.Add(29*time.Minute), []correlate.Candidate{c}, nil)
	if r.findings[c.ID] != nil {
		t.Fatalf("notified before half an hour: %+v", r.findings[c.ID])
	}
	r.triage(ctx, t0.Add(30*time.Minute), []correlate.Candidate{c}, nil)
	f := r.findings[c.ID]
	if f == nil || f.Verdict.Verdict != finding.VerdictUntriaged || f.Verdict.Severity != "critical" || !f.Notified ||
		len(sink.received()) != 1 || sink.received()[0][0].Labels["severity"] != "critical" {
		t.Fatalf("after half an hour: finding %+v, alerts %v", f, sink.received())
	}

	// The LLM answers: harmless. The finding has its verdict now, and the alert is resolved, saying so.
	r.work.triaged <- triaged{candidate: job.candidate, cs: &agent.Case{Candidate: c.ID, Verdict: &agent.Verdict{
		Verdict: "expected", Severity: "info", Confidence: "high", Title: "a batch job hit its own limit", Summary: "S.",
	}}}
	r.triage(ctx, t0.Add(31*time.Minute), []correlate.Candidate{c}, nil)
	f = r.findings[c.ID]
	earlier, err := r.st.Judgements(ctx, c.ID)
	if f.Judgements() != 2 || f.Verdict.Verdict != "expected" || !f.Notified || f.Alerted == nil || f.Alerted.Severity != "critical" ||
		f.Firing() || err != nil || len(earlier) != 1 || earlier[0].Verdict.Verdict != finding.VerdictUntriaged || len(sink.received()) != 2 {
		t.Fatalf("after the triage: finding %+v, earlier %+v %v, alerts %d", f, earlier, err, len(sink.received()))
	}
	if a := sink.received()[1]; len(a) != 1 || a[0].Labels["severity"] != "critical" || !a[0].EndsAt.Equal(t0.Add(31*time.Minute)) ||
		a[0].Annotations["summary"] != "Triaged as expected, info: a batch job hit its own limit" {
		t.Errorf("the resolve: %+v", a)
	}
	// Both judgements counted: the untriaged one, notifying, and the LLM's first triage, not.
	want := map[string]float64{
		`kind="untriaged",prompt="none",verdict="untriaged",would_notify="true"`: 1,
		`kind="first",prompt="none",verdict="expected",would_notify="false"`:     1,
	}
	if got := series(r.m.judgements); !maps.Equal(got, want) {
		t.Errorf("judgements %v, want %v", got, want)
	}
}

// TestReadErrorsLogged logs a part's failing reads when they start and when they recover, not every evaluation.
func TestReadErrorsLogged(t *testing.T) {
	var buf bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}})
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{logs: newLoggers(log), failing: map[string]readFailure{}, m: newMetrics(prometheus.NewRegistry())}
	r.log = r.logs.runner
	t0 := time.Date(2026, 11, 9, 14, 50, 0, 0, time.UTC)
	refused := &detect.ReadError{Part: "node_cpu", Err: errors.New("client error: 401")}
	for i := range 3 {
		r.logReadErrors(context.Background(), t0.Add(time.Duration(i)*time.Minute), []error{refused})
	}
	if got := series(r.m.readsFailing); len(got) != 1 || got[`part="node_cpu"`] != 1 {
		t.Errorf("while node_cpu's reads fail: detective_reads_failing %v", got)
	}
	r.logReadErrors(context.Background(), t0.Add(3*time.Minute), nil)
	if got := series(r.m.readsFailing); len(got) != 0 {
		t.Errorf("after they recovered: detective_reads_failing %v, want none", got)
	}
	var msgs []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var line map[string]any
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		msgs = append(msgs, line["level"].(string)+" "+line["msg"].(string)+" "+line["part"].(string))
		if line["msg"] == "reads recovered" && line["failed_for"] != "3m0s" {
			t.Errorf("failed_for = %v", line["failed_for"])
		}
	}
	if strings.Join(msgs, "; ") != "WARN reads failing node_cpu; NOTICE reads recovered node_cpu" {
		t.Errorf("logged %v", msgs)
	}
}

// TestStoreErrorsCounted counts a store write that failed, by what it was about.
func TestStoreErrorsCounted(t *testing.T) {
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	r := notifyRunner(t, &alertSink{}, t0)
	r.st.Close()
	r.save(context.Background(), correlate.Candidate{ID: "c@1", Start: t0, Signals: []detect.Signal{{ID: "s", Start: t0}}})
	if got := counter(t, r.m.storeErrors.WithLabelValues("candidate")); got != 1 {
		t.Errorf("store errors = %v, want 1", got)
	}
}

// TestStoreCutShort: a store call that fails because Detective was asked to stop in the middle of an evaluation is no
// failure of the store: no warning, no count, no problem. Any other error warns and counts, during a stop too, and so
// does a call that's cancelled while Detective runs on.
func TestStoreCutShort(t *testing.T) {
	var buf bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelDebug}})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	r := notifyRunner(t, &alertSink{}, t0)
	r.logs = newLoggers(log)
	r.engine = detect.New(detect.Settings{Interval: time.Minute}, detect.Sources{}, inventory.Mapping{}, nil, nil)
	stopped, stop := context.WithCancel(t.Context())
	stop()

	// The store's own error for a call made after the stop.
	r.save(stopped, correlate.Candidate{ID: "c@1", Start: t0, Signals: []detect.Signal{{ID: "s", Start: t0}}})
	r.saveBaselines(stopped)
	if got := series(r.m.storeErrors); len(got) != 0 {
		t.Errorf("calls cut short by the stop counted: %v", got)
	}
	if ps := r.problems(t0); len(ps) != 0 {
		t.Errorf("calls cut short by the stop are a problem: %+v", ps)
	}
	r.storeFailed(stopped, "finding", errors.New("disk I/O error"))
	r.storeFailed(t.Context(), "cursor", context.Canceled)
	if got := series(r.m.storeErrors); len(got) != 2 || got[`op="finding"`] != 1 || got[`op="cursor"`] != 1 {
		t.Errorf("counted %v, want the finding's and the cursor's errors", got)
	}

	var got []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var line map[string]any
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		got = append(got, fmt.Sprintf("%v %v %v", line["level"], line["msg"], line["op"]))
	}
	want := []string{
		"DEBUG store call cut short by the stop candidate", "DEBUG store call cut short by the stop baselines",
		"WARN store finding", "WARN store cursor",
	}
	if !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
}

// TestNotifyDecisionsCounted counts what the notification gate decides for each kind of finding.
func TestNotifyDecisionsCounted(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	r := notifyRunner(t, &alertSink{}, t0)
	r.cfg.Notify.Alertmanager.MaxPerDay = 1
	f := func(id, verdict, severity, confidence string) *finding.Finding {
		return &finding.Finding{ID: id, Start: t0, Verdict: agent.Verdict{Verdict: verdict, Severity: severity, Confidence: confidence, Title: id}}
	}
	r.notify(ctx, f("expected@1", "expected", "info", "high"), t0)
	r.notify(ctx, f("unsure@1", "anomaly", "warning", "low"), t0)
	r.notify(ctx, f("minor@1", "anomaly", "info", "high"), t0)
	r.cfg.Notify.Shadow = true
	r.notify(ctx, f("shadowed@1", "anomaly", "warning", "high"), t0)
	r.cfg.Notify.Shadow = false
	sent := f("sent@1", "anomaly", "warning", "high")
	r.notify(ctx, sent, t0)
	sent.Verdict.Severity = "critical"
	r.notify(ctx, sent, t0.Add(time.Minute)) // judged again: the alert changes
	r.notify(ctx, f("capped@1", "anomaly", "warning", "high"), t0.Add(2*time.Minute))
	want := map[string]float64{
		`decision="not_anomaly"`: 1, `decision="low_confidence"`: 1, `decision="below_min_severity"`: 1, `decision="shadow"`: 1,
		`decision="notify"`: 1, `decision="changed"`: 1, `decision="daily_cap"`: 1,
	}
	if got := series(r.m.notifyDecisions); !maps.Equal(got, want) {
		t.Errorf("decisions %v, want %v", got, want)
	}
}
