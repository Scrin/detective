package webapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/links"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/suppress"
	"github.com/Scrin/detective/internal/testutil"
	"github.com/Scrin/detective/internal/testutil/pgtest"
	"github.com/Scrin/detective/internal/webapi"
)

// update rewrites the golden files in testdata, which the web UI's tests load as the API's responses.
var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// TestAPI stores a finding whose candidate ended without it, and an earlier one with the same fingerprint and
// feedback, then checks what the API makes of them.
func TestAPI(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 11, 6, 9, 35, 0, 0, time.UTC)
	checkout := inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "checkout"}}
	db := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1.example.com"}, Workload: inventory.Ref{Label: "container_name", Value: "postgres"}}
	c := correlate.Candidate{
		ID: "shift/span_latency/service=checkout@1793957700", Fingerprint: "shift/span_latency/service=checkout",
		Start: t0, LastActive: t0.Add(25 * time.Minute), Title: "p95 latency of checkout rose (+1 related)",
		Signals: []detect.Signal{
			{
				ID: "shift/span_latency/service=checkout", Detector: "shift", Name: "span_latency", Entity: checkout,
				Labels: map[string]string{"service": "checkout"}, Start: t0, End: t0.Add(25 * time.Minute),
				Value: 0.972, Baseline: 0.049, Score: 22.1, Source: "metrics",
				Summary: "95th percentile duration of a service's requests (service=checkout) rose to 972 ms from 49 ms over the last half hour and stayed there",
				Query:   `histogram_quantile(0.95, sum by (service, le) (rate(traces_spanmetrics_latency_bucket[4m])))`,
			},
			{
				ID: "template/rate/41/host=db1.example.com/container_name=postgres", Detector: "template", Name: "rate/41", Entity: db,
				Start: t0.Add(2 * time.Minute), End: t0.Add(20 * time.Minute), Value: 120, Baseline: 2, Score: 9.4, Source: "loki",
				Summary:  "postgres on db1.example.com logs \"canceling statement due to statement timeout\" 120 times an hour, usually 2",
				Examples: []string{`2026-11-06 09:37:12 UTC [812] ERROR:  canceling statement due to statement timeout`},
			},
		},
		Changes:    []detect.Change{{At: t0.Add(-20 * time.Minute), Kind: detect.ChangeVersion, Name: "image", Entity: checkout, Detail: "checkout changed from 1.41.0 to 1.42.0"}},
		Recurrence: []time.Time{t0.AddDate(0, 0, -3)},
	}
	cs := &agent.Case{
		Candidate: c.ID, Model: "example-model", Prompt: "triage/2",
		Pack: &agent.Pack{Candidate: c.ID, Items: []agent.Evidence{
			{ID: "E1", Kind: "signal", Title: "95th percentile duration of checkout's requests", Text: c.Signals[0].Summary + "\ndetector shift, signal span_latency, entity service=checkout"},
			{ID: "E2", Kind: "change", Title: "changes before it", Text: "09:15 checkout changed from 1.41.0 to 1.42.0"},
			{ID: "E3", Kind: "logs", Title: "postgres on db1.example.com", Text: c.Signals[1].Examples[0] + "\nclient <ip:3f2a9c> disconnected", Untrusted: true},
		}},
		Transcript: []llm.Message{
			{Role: "system", Content: "You triage candidate incidents."},
			{Role: "user", Content: "Evidence E1–E3 follow."},
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "query_metrics", Arguments: `{"query": "rate(http_requests_total{service=\"checkout\"}[5m])"}`}}}},
			{Role: "tool", ToolCallID: "call_1", Content: "E4: request rate steady at 41/s"},
			{Role: "assistant", Content: `{"verdict": "anomaly"}`},
		},
		Verdict: &agent.Verdict{
			Verdict: "anomaly", Severity: "warning", Confidence: "medium",
			Title:   "checkout p95 at about 1 s since the 1.42.0 deploy",
			Summary: "Checkout's 95th percentile latency rose twentyfold after version 1.42.0 and postgres started cancelling statements.",
			Causes: []agent.Cause{
				{Text: "The 1.42.0 deploy made checkout's queries slower, so postgres times them out.", Evidence: []string{"E1", "E2", "E3"}, Quotes: []string{"statement timeout"}},
			},
			NextChecks: []string{"Compare checkout's slowest queries before and after 1.42.0."},
		},
		Problems: []string{"cause 2 dropped: the number 95 isn't in E1"}, ToolCalls: 1,
		Usage: agent.Usage{
			Requests: 2, PromptTokens: 9120, CompletionTokens: 640, CachedTokens: 5400, ReasoningTokens: 410,
			Cost: 0.000763, Currency: "EUR", CostFrom: "prices",
		},
	}
	// The model's answer had a second cause, which the verifier dropped.
	answer := *cs.Verdict
	answer.Causes = append(slices.Clone(answer.Causes), agent.Cause{Text: "Checkout's p95 peaked at 95 s.", Evidence: []string{"E1"}})
	cs.Answer = &answer
	// It was judged first on the latency alone, which a person marked noise; then postgres's timeouts joined, and the
	// candidate was judged again.
	first := c
	first.Signals = c.Signals[:1]
	firstCase := &agent.Case{Candidate: c.ID, Model: "example-model", Prompt: "triage/2", Verdict: &agent.Verdict{
		Verdict: "expected", Severity: "info", Confidence: "medium", Title: "checkout p95 up after the 1.42.0 deploy, settling",
		Summary: "Latency rose with the deploy and is expected to settle.",
	}}
	f1 := finding.New(first, firstCase)
	f1.Judgement, f1.JudgedAt, f1.Signals = 1, t0.Add(3*time.Minute), finding.SignalIDs(first)
	f := finding.New(c, cs)
	f.TraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	f.Judgement, f.JudgedAt, f.Signals, f.Added = 2, t0.Add(8*time.Minute), finding.SignalIDs(c), []string{c.Signals[1].ID}
	c.Ordinary = &correlate.Ordinary{
		From: t0, Released: t0.Add(4 * time.Minute),
		Why: "rate/41 (host=db1.example.com/container_name=postgres) isn't a burst: the template detector found it.",
	}
	c.End = c.LastActive // the candidate ended later, without its finding: a restart before Detective ended both
	if err := st.SaveCandidate(ctx, c, 42, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFinding(ctx, f1, firstCase, f1.JudgedAt); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFeedback(ctx, c.ID, finding.Noise, "latency settles after deploys", t0.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := st.Rejudged(ctx, f, cs, f.JudgedAt); err != nil {
		t.Fatal(err)
	}
	earlier := c
	earlier.ID, earlier.Start, earlier.End = "shift/span_latency/service=checkout@1793698500", t0.AddDate(0, 0, -3), t0.AddDate(0, 0, -3).Add(10*time.Minute)
	ecs := &agent.Case{Verdict: &agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "high", Title: "checkout p95 blip during the nightly batch", Summary: "Brief."}}
	if err := st.SaveCandidate(ctx, earlier, 0, earlier.Start); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFinding(ctx, finding.New(earlier, ecs), ecs, earlier.Start); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFeedback(ctx, earlier.ID, finding.Noise, "the nightly batch", earlier.Start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Candidates without a finding: one young enough to be waiting for triage, one too old, never triaged.
	waiting := correlate.Candidate{
		ID: "health/container_stopped/host=db1.example.com/container_name=backup@1793968500", Fingerprint: "health/container_stopped/host=db1.example.com/container_name=backup",
		Start: t0.Add(2*time.Hour + 55*time.Minute), LastActive: t0.Add(3 * time.Hour), Title: "backup on db1.example.com stopped",
		Signals: []detect.Signal{{
			ID: "health/container_stopped/host=db1.example.com/container_name=backup", Detector: "health", Name: "container_stopped",
			Entity: inventory.Entity{Scope: db.Scope, Workload: inventory.Ref{Label: "container_name", Value: "backup"}},
			Labels: map[string]string{"host": "db1.example.com", "container_name": "backup"}, Start: t0.Add(2*time.Hour + 55*time.Minute),
			Value: 1, Score: 1, Source: "metrics", Summary: "a container that has stopped (host=db1.example.com/container_name=backup) is 1",
			Query: `max by (host, container_name) (container_info{container_state=~"exited|dead"})`,
		}},
	}
	missed := waiting
	missed.ID, missed.Start, missed.End, missed.LastActive = "health/container_stopped/host=db1.example.com/container_name=backup@1793925000", t0.Add(-10*time.Hour), t0.Add(-9*time.Hour), t0.Add(-9*time.Hour)
	for _, c := range []correlate.Candidate{waiting, missed} {
		if err := st.SaveCandidate(ctx, c, 0, c.Start); err != nil {
			t.Fatal(err)
		}
	}

	loc, _ := time.LoadLocation("Europe/Helsinki")
	cfg := &config.Config{Location: loc, LLM: &config.LLM{Currency: "EUR"}, Notify: config.Notify{Shadow: true, Alertmanager: config.NotifyAlertmanager{MinSeverity: config.SeverityWarning, MaxPerDay: 3}}}
	// Links name every datasource, so finding them needs no request to Grafana; the Grafana here only has the dashboard.
	grafana := httptest.NewServer(&testutil.FakeGrafana{OrgID: 1, Dashboards: map[string]string{links.DashboardUID: "/d/detective/detective"}})
	defer grafana.Close()
	cfg.Sources.Grafana = &config.Grafana{URL: grafana.URL, OrgID: 1, Links: &config.GrafanaLinks{
		URL: "https://grafana.example.com", DatasourceUIDs: map[string]string{"prometheus": "mimir-uid", "loki": "loki-uid", "tempo": "tempo-uid"},
	}}
	var given []string
	var logged bytes.Buffer
	clk := clock.NewManual(t0.Add(3 * time.Hour))
	log, levels, err := logging.New(logging.Options{Writer: &logged, Levels: logging.Levels{Level: logging.LevelInfo}, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := links.NewResolver(cfg, clk, nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &webapi.API{
		Store: st, Clock: clk, Config: cfg, OnFeedback: func(fb string) { given = append(given, fb) },
		Log: log, Levels: levels, Links: resolver,
	}

	items, next, err := api.Findings(ctx, 7*24*time.Hour, "", 0)
	if err != nil || next != "" {
		t.Fatalf("findings: next %q, err %v", next, err)
	}
	// A page at a time: the same findings in the same order, then no next page; a cursor the API didn't give is refused.
	var paged []string
	for after, pages := "", 0; pages == 0 || after != ""; pages++ {
		page, n, err := api.Findings(ctx, 7*24*time.Hour, after, 1)
		if err != nil || len(page) != 1 || pages > 2 {
			t.Fatalf("page %d after %q: %d findings, %v", pages, after, len(page), err)
		}
		paged, after = append(paged, page[0].ID), n
	}
	if len(items) != 2 || !slices.Equal(paged, []string{items[0].ID, items[1].ID}) {
		t.Errorf("paged %v, want %v and %v", paged, items[0].ID, items[1].ID)
	}
	if _, _, err := api.Findings(ctx, 7*24*time.Hour, "nonsense", 1); !errors.Is(err, server.ErrInvalid) {
		t.Errorf("a cursor the API didn't give: %v, want server.ErrInvalid", err)
	}
	if len(items) != 2 || items[0].ID != c.ID || items[0].ShortID != f.Short() || !items[0].End.Equal(c.End) || !items[0].WouldNotify ||
		items[0].Feedback != "" || items[0].Judgement != 2 || items[1].WouldNotify || items[1].Feedback != finding.Noise ||
		!slices.Equal(items[0].Detectors, []string{"shift", "template"}) || !slices.Equal(items[0].SignalNames, []string{"span_latency", "rate/41"}) {
		t.Errorf("findings = %+v: want the newest first, its end from its candidate, would notify, judged again and without the "+
			"feedback its first judgement got; the earlier one not, with its feedback", items)
	}
	d, err := api.Finding(ctx, f.Short())
	if err != nil {
		t.Fatal(err)
	}
	got, ok := d.Candidate.(correlate.Candidate)
	if !ok || len(got.Signals) != 2 || !d.Finding.End.Equal(c.End) || len(d.Past) != 1 || d.Past[0].FeedbackNote != "the nightly batch" {
		t.Errorf("detail = %+v: want the candidate, the candidate's end and the earlier finding", d)
	}
	if len(d.Earlier) != 1 || d.Earlier[0].Verdict.Verdict != "expected" || d.Earlier[0].Feedback != finding.Noise ||
		d.Earlier[0].FeedbackNote != "latency settles after deploys" || len(d.Earlier[0].Signals) != 1 {
		t.Errorf("earlier judgements = %+v: want the first, with the feedback it got", d.Earlier)
	}
	// Each signal's links in the candidate's order: the latency query narrowed to checkout, postgres's logs; and the
	// triage's trace.
	if l := d.Links; l == nil || len(l.Signals) != 2 || len(l.Signals[0]) != 1 || l.Signals[0][0].Name != links.Query ||
		!strings.Contains(l.Signals[0][0].URL, url.QueryEscape(`traces_spanmetrics_latency_bucket{service=\"checkout\"}`)) ||
		len(l.Signals[1]) != 1 || l.Signals[1][0].Name != links.Logs || !strings.Contains(l.Trace, "tempo-uid") {
		t.Errorf("links = %+v", d.Links)
	}
	if _, err := api.Finding(ctx, "nope"); !errors.Is(err, server.ErrNotFound) {
		t.Errorf("a missing finding: %v, want server.ErrNotFound", err)
	}
	settings, ok := api.Settings(ctx).(webapi.Settings)
	if !ok || settings.Timezone != "Europe/Helsinki" || !settings.Triage || !settings.Shadow || settings.MinSeverity != "warning" || len(settings.Feedbacks) != 3 ||
		settings.Grafana == nil || settings.Grafana.URL != "https://grafana.example.com" || settings.Grafana.OrgID != 1 ||
		settings.DashboardURL != "https://grafana.example.com/d/detective/detective?orgId=1" {
		t.Errorf("settings = %+v", settings)
	}
	settings.Version = "edge (0123456789ab)" // the real one depends on the build

	golden(t, "findings.json", items)
	golden(t, "finding.json", d)
	golden(t, "settings.json", settings)

	// The overview of the last 7 days: four candidates, two of them the same problem a few days apart, both found;
	// the newer one judged twice, first quiet, then notifying; the other two without a finding.
	ov, err := api.Overview(ctx, server.OverviewQuery{Since: 7 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	o := ov.(webapi.Overview)
	if tt := o.Totals; tt.Candidates != 4 || tt.Signals != 6 || tt.Findings != 2 || tt.Judged != 2 || tt.Anomalies != 1 || tt.WouldNotify != 1 ||
		tt.Notified != 0 || tt.Reviewed != 1 || tt.ToReview != 1 || tt.WouldNotifyReviewed != 0 {
		t.Errorf("totals = %+v", tt)
	}
	// The 7 days start on the first candidate's day: there's nothing before it.
	if len(o.Daily) != 4 || o.Daily[3].Day != "2026-11-06" || o.Daily[3].Candidates != 3 || o.Daily[3].Verdicts["anomaly"] != 1 ||
		o.Daily[3].WouldNotify != 1 || o.Daily[3].Tokens != 9760 || o.Daily[0].Verdicts["expected"] != 1 ||
		!o.From.Equal(time.Date(2026, 11, 2, 22, 0, 0, 0, time.UTC)) {
		t.Errorf("from %v, days = %+v", o.From, o.Daily)
	}
	if tr := o.Triage; tr.Again != 1 || tr.ToNotify != 1 || tr.ToQuiet != 0 || tr.TimeToVerdict.Median != 180 || tr.Requests != 2 ||
		tr.TotalTokens != 9760 || tr.Verifier.CausesKept != 1 || tr.Verifier.CausesDropped != 1 {
		t.Errorf("triage = %+v", tr)
	}
	if len(o.Prompts) != 1 || o.Prompts[0] != (webapi.PromptCount{Prompt: "triage/2", Findings: 1}) || len(o.ByPrompt) != 1 ||
		o.ByPrompt[0].Prompt != "triage/2" || o.ByPrompt[0].WouldNotify != 1 || o.ByPrompt[0].CausesDropped != 1 {
		t.Errorf("prompts = %+v, by prompt = %+v", o.Prompts, o.ByPrompt)
	}
	if n := o.Noise; len(n.Signals) != 3 || n.Signals[0].Name != "container_stopped" || n.Signals[0].Findings != 0 || n.Signals[1].Name != "rate/41" ||
		len(n.Entities) != 2 || len(n.Problems) != 1 || n.Problems[0].Findings != 2 || n.Problems[0].ShortID != f.Short() ||
		n.Problems[0].Feedback.Noise != 1 || n.Problems[0].Feedback.None != 1 {
		t.Errorf("noise = %+v", n)
	}
	if fb := o.Feedback; fb.ByVerdict["expected"].Noise != 1 || fb.ByVerdict["anomaly"].None != 1 || fb.WouldNotify.None != 1 {
		t.Errorf("feedback = %+v", fb)
	}
	golden(t, "overview.json", o)

	// What the store holds, and the candidates each signal took part in over the last 7 days.
	si, err := api.StoreInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	info := si.(webapi.StoreInfo)
	if info.Rows["candidates"] != 4 || info.Rows["findings"] != 2 || info.Rows["judgements"] != 1 || info.Bytes["findings"] == 0 || info.Server == "" || info.Days != 7 ||
		len(info.Signals) != 3 || info.Signals[2].Name != "span_latency" || info.Signals[2].Candidates != 2 || info.Signals[2].Findings != 2 ||
		info.Signals[2].WouldNotify != 1 || info.Signals[2].Feedback != (webapi.FeedbackCounts{Noise: 1, None: 1}) {
		t.Errorf("store = %+v", info)
	}
	// The server's version and the sizes vary with the PostgreSQL the tests run on.
	info.Server, info.Database = "18.1", 8_000_000
	for t := range info.Bytes {
		info.Bytes[t] = 16384
	}
	golden(t, "store.json", info)

	// The rules: none configured. The checkout latency's earlier finding is marked noise; the newer one's noise label
	// was on its first judgement, and its judgement since has none, so one more noise label suggests a rule.
	rr, err := api.Rules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rules := rr.(suppress.Report)
	if len(rules.Rules) != 0 || len(rules.Suggestions) != 0 || len(rules.Almost) != 1 || rules.Almost[0].ShortID != finding.New(earlier, ecs).Short() {
		t.Errorf("rules %+v", rules)
	}
	// Narrowed to a prompt version: only the candidate it judged. From a day: midnight in the configured time zone, so
	// the candidate that started at 23:35 UTC the day before counts.
	if ov, _ := api.Overview(ctx, server.OverviewQuery{Since: 7 * 24 * time.Hour, Prompt: "triage/2"}); ov.(webapi.Overview).Totals.Candidates != 1 ||
		ov.(webapi.Overview).Totals.Findings != 1 || ov.(webapi.Overview).Totals.Signals != 2 {
		t.Errorf("with triage/2: %+v", ov.(webapi.Overview).Totals)
	}
	if ov, _ := api.Overview(ctx, server.OverviewQuery{From: "2026-11-06"}); ov.(webapi.Overview).Totals.Candidates != 3 ||
		!ov.(webapi.Overview).From.Equal(time.Date(2026, 11, 5, 22, 0, 0, 0, time.UTC)) {
		t.Errorf("from 2026-11-06: %+v", ov)
	}
	if all, _ := api.Overview(ctx, server.OverviewQuery{}); !all.(webapi.Overview).From.Equal(time.Date(2026, 11, 2, 22, 0, 0, 0, time.UTC)) {
		t.Errorf("all time starts at %v, want the first candidate's midnight", all.(webapi.Overview).From)
	}
	if _, err := api.Overview(ctx, server.OverviewQuery{From: "someday"}); !errors.Is(err, server.ErrInvalid) {
		t.Errorf("a bad date: %v, want server.ErrInvalid", err)
	}

	// Candidates, newest first: waiting for triage, the finding's, missed; the earlier one with its finding.
	cands, err := api.Candidates(ctx, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, c := range cands {
		states = append(states, c.ShortID+" "+c.Triage)
	}
	if want := []string{
		waiting.Short() + " waiting", c.Short() + " done", missed.Short() + " missed", earlier.Short() + " done",
	}; !slices.Equal(states, want) {
		t.Errorf("candidates = %q, want %q", states, want)
	}
	if got := cands[1]; got.Finding == nil || got.Finding.ShortID != f.Short() || got.Signals != 2 || !slices.Equal(got.Detectors, []string{"shift", "template"}) ||
		!maps.Equal(got.Entity, f.Entity) || !got.Finding.End.Equal(c.End) {
		t.Errorf("the finding's candidate = %+v", got)
	}
	cd, err := api.Candidate(ctx, c.Short())
	if err != nil {
		t.Fatal(err)
	}
	if cd.Triage != server.TriageDone || cd.Finding == nil || cd.Links == nil || len(cd.Links.Signals) != 2 || cd.Links.Trace == "" {
		t.Errorf("candidate detail = %+v", cd)
	}
	if _, err := api.Candidate(ctx, "nope"); !errors.Is(err, server.ErrNotFound) {
		t.Errorf("a missing candidate: %v, want server.ErrNotFound", err)
	}
	golden(t, "candidates.json", cands)
	golden(t, "candidate.json", cd)
	cfg.LLM = nil
	if cands, _ := api.Candidates(ctx, 7*24*time.Hour); cands[0].Triage != server.TriageOff || cands[1].Triage != server.TriageDone {
		t.Errorf("without an LLM: %s, %s", cands[0].Triage, cands[1].Triage)
	}
	cfg.LLM = &config.LLM{}

	// The rules again, with one configured that held the backup's stop back an hour ago, and the newer checkout
	// finding marked noise too: two noise labels on the checkout latency suggest rules, quiet for its anomaly verdict,
	// for the latency and, alongside it, for postgres's timeouts, which joined it; with them, both candidates are held
	// back, and postgres's timeouts alone aren't.
	held := waiting
	held.ID, held.Start, held.LastActive = "health/container_stopped/host=db1.example.com/container_name=backup@1793961300", t0.Add(time.Hour+55*time.Minute), t0.Add(2*time.Hour)
	held.Suppressed = &correlate.Suppression{Rule: "backup-stops", Action: config.SuppressSkipTriage, Reason: "the backup container stops when it's done"}
	if err := st.SaveCandidate(ctx, held, 0, held.Start); err != nil {
		t.Fatal(err)
	}
	cfg.Suppress = []config.Suppress{{
		Name: "backup-stops", Signal: &config.SuppressSignal{Name: []string{"container_stopped"}}, Entity: map[string]string{"container_name": "backup"},
		Action: config.SuppressSkipTriage, Until: "2026-12-01", End: time.Date(2026, 12, 2, 0, 0, 0, 0, loc), Reason: held.Suppressed.Reason,
	}}
	if err := st.SetFeedback(ctx, c.ID, finding.Noise, "settles by itself", t0.Add(9*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rr, err = api.Rules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rules = rr.(suppress.Report)
	if len(rules.Rules) != 1 || rules.Rules[0].State != suppress.StateWorking || rules.Rules[0].Candidates != 1 || !rules.Rules[0].Last.Equal(held.Start) ||
		len(rules.Suggestions) != 1 || len(rules.Almost) != 0 {
		t.Fatalf("rules %+v", rules)
	}
	s := rules.Suggestions[0]
	if s.Action != config.SuppressQuiet || len(s.Findings) != 2 || s.Findings[0].ShortID != f.Short() || len(s.Rules) != 2 ||
		s.Rules[0].Covers != "shift's span_latency on service=checkout" || s.Rules[1].Covers != "log template 41 on container_name=postgres, host=db1.example.com, only alongside another rule's signals" ||
		!strings.Contains(s.YAML, `until: "2026-12-06"`) {
		t.Errorf("the checkout latency's suggestion %+v", s)
	}
	suggested, err := config.Parse([]byte("timezone: Europe/Helsinki\nsuppress:\n"+s.YAML), ".")
	if err != nil {
		t.Fatalf("the suggestion doesn't parse: %v\n%s", err, s.YAML)
	}
	for _, held := range []correlate.Candidate{c, earlier} {
		if suppress.New(suggested.Suppress).Candidate(held, clk.Now()) == nil {
			t.Errorf("the suggestion doesn't hold back %s:\n%s", held.Short(), s.YAML)
		}
	}
	alone := c
	alone.Signals = c.Signals[1:]
	if got := suppress.New(suggested.Suppress).Candidate(alone, clk.Now()); got != nil {
		t.Errorf("the suggestion holds back postgres's timeouts alone, by %s", got.Rule)
	}
	golden(t, "rules.json", rr)
	cfg.Suppress = nil

	if err := api.Feedback(ctx, f.Short(), finding.Useful, "real regression", "web UI"); err != nil {
		t.Fatal(err)
	}
	if stored, _, _ := st.Finding(ctx, c.ID); stored.Feedback != finding.Useful || stored.FeedbackNote != "real regression" || len(given) != 1 {
		t.Errorf("after feedback: %+v, metrics saw %v", stored, given)
	}
	// The feedback is logged, without the note's text: a note can name people.
	var line map[string]any
	if err := json.Unmarshal(logged.Bytes(), &line); err != nil || line["level"] != "NOTICE" || line["msg"] != "feedback" ||
		line["finding"] != f.Short() || line["via"] != "web UI" || line["note_length"] != float64(15) || strings.Contains(logged.String(), "regression") {
		t.Errorf("feedback logged as %s (%v)", logged.String(), err)
	}
	if err := api.Feedback(ctx, "nope", finding.Noise, "", "API"); !errors.Is(err, server.ErrNotFound) {
		t.Errorf("feedback on a missing finding: %v, want server.ErrNotFound", err)
	}

	// Log levels: changed for half an hour, refused when unknown, reset.
	changed, err := api.SetLogLevels(server.LogLevels{Level: "debug", Components: map[string]string{"llm": "trace"}, For: "30m"}, "API")
	if err != nil || changed.Effective.Level != "debug" || changed.Effective.Components["llm"] != "trace" || changed.Configured.Level != "info" ||
		!changed.Until.Equal(clk.Now().Add(30*time.Minute)) || len(changed.Levels) != 7 {
		t.Errorf("after a change: %+v, %v", changed, err)
	}
	golden(t, "log.json", changed)
	for _, bad := range []server.LogLevels{{Level: "verbose"}, {Level: "debug", Components: map[string]string{"nope": "debug"}}, {Level: "debug", For: "2d"}, {Level: "debug", For: "48h"}} {
		if _, err := api.SetLogLevels(bad, "API"); !errors.Is(err, server.ErrInvalid) {
			t.Errorf("%+v: %v, want server.ErrInvalid", bad, err)
		}
	}
	if st, err := api.ResetLogLevels("API"); err != nil || st.Effective.Level != "info" || !st.Until.IsZero() {
		t.Errorf("after a reset: %+v, %v", st, err)
	}
	if _, err := (&webapi.API{}).LogLevels(); !errors.Is(err, server.ErrUnavailable) {
		t.Errorf("without levels to change: %v, want server.ErrUnavailable", err)
	}
}

// TestEnrichedFinding: a finding whose candidate an alert joined carries the enrichment sent beside the alert, and
// its verdict what's behind the alert; the web UI's finding page shows them from finding-alert.json.
func TestEnrichedFinding(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	db := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1.example.com"}}
	c := correlate.Candidate{
		ID: "saturation/node_disk_space/host=db1.example.com@1796979600", Fingerprint: "saturation/node_disk_space/host=db1.example.com",
		Start: t0, LastActive: t0.Add(40 * time.Minute), End: t0.Add(40 * time.Minute), Title: "disk space on db1.example.com (+1 related)",
		Signals: []detect.Signal{
			{
				ID: "saturation/node_disk_space/host=db1.example.com", Detector: "saturation", Name: "node_disk_space", Entity: db,
				Labels: map[string]string{"host": "db1.example.com", "mountpoint": "/var"}, Start: t0, End: t0.Add(40 * time.Minute),
				Value: 0.97, Baseline: 0.71, Score: 8.2, Source: "metrics",
				Summary: "the share of a filesystem used (host=db1.example.com) is 97%, full within 2 hours at this rate",
			},
			{
				ID: "alert/DiskAlmostFull/2b7e151628aed2a6", Detector: "alert", Name: "DiskAlmostFull", Entity: db,
				Labels: map[string]string{"alertname": "DiskAlmostFull", "host": "db1.example.com", "mountpoint": "/var", "severity": "critical"},
				Start:  t0.Add(4 * time.Minute), End: t0.Add(38 * time.Minute),
				Summary: "the alert DiskAlmostFull is firing: /var on db1.example.com is over 95% full",
			},
		},
	}
	cs := &agent.Case{Candidate: c.ID, Model: "example-model", Prompt: "triage/14", Verdict: &agent.Verdict{
		Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "/var on db1.example.com filled with database backups",
		Summary: "The nightly backup wrote to /var instead of the backup volume, so the disk filled within the hour.",
		Causes:  []agent.Cause{{Text: "The backup job's target moved to /var with yesterday's change."}},
		Alerts: []agent.AlertNote{{
			Alert: "DiskAlmostFull", Text: "The nightly backup wrote its dumps to /var, taking it past 95% within the hour; the alert ended when they were moved.",
		}},
	}}
	f := finding.New(c, cs)
	f.Judgement, f.JudgedAt, f.Signals = 1, t0.Add(8*time.Minute), finding.SignalIDs(c)
	f.Enrichments = []finding.Enrichment{{
		Alert: "DiskAlmostFull", Labels: map[string]string{"host": "db1.example.com", "mountpoint": "/var"}, Signals: []string{c.Signals[1].ID},
		Start: t0.Add(4 * time.Minute), End: t0.Add(38 * time.Minute), Judgement: 1, Status: finding.EnrichmentSent, SentAt: t0.Add(8 * time.Minute),
	}}
	if err := st.SaveCandidate(ctx, c, 0, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFinding(ctx, f, cs, f.JudgedAt); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	api := &webapi.API{Store: st, Clock: clock.NewManual(t0.Add(time.Hour)), Config: &cfg}
	d, err := api.Finding(ctx, f.Short())
	if err != nil {
		t.Fatal(err)
	}
	if e := d.Finding.Enrichments; len(e) != 1 || e[0].Status != finding.EnrichmentSent || e[0].Alert != "DiskAlmostFull" {
		t.Errorf("enrichments = %+v", d.Finding.Enrichments)
	}
	golden(t, "finding-alert.json", d)
}

// golden compares v's JSON with testdata/name, or rewrites the file with -update.
func golden(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v; run `go test ./internal/webapi -update` to write it", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s changed; if that's intended, run `go test ./internal/webapi -update` and update web/src/api/types.ts to match:\n%s", path, got)
	}
}
