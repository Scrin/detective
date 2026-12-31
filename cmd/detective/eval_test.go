package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// judgeLLM answers chat requests as an OpenAI-compatible endpoint would. Model a calls a disk filling an anomaly and
// anything else expected; model b calls everything an anomaly. It records the evidence each request sent.
type judgeLLM struct {
	mu       sync.Mutex
	evidence []string
	// delay holds each answer back, so requests made at once overlap; inflight counts those being answered, and peak
	// the most at once.
	delay          time.Duration
	inflight, peak int
}

func (j *judgeLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	user := req.Messages[1].Content
	j.mu.Lock()
	j.evidence = append(j.evidence, user)
	j.inflight++
	j.peak = max(j.peak, j.inflight)
	j.mu.Unlock()
	time.Sleep(j.delay)
	defer func() {
		j.mu.Lock()
		j.inflight--
		j.mu.Unlock()
	}()
	verdict, severity := "expected", "info"
	if req.Model == "b" || strings.Contains(user, "disk") {
		verdict, severity = "anomaly", "warning"
	}
	content, _ := json.Marshal(map[string]any{
		"verdict": verdict, "severity": severity, "confidence": "high", "title": "judged", "summary": "Judged.",
		"causes": []map[string]any{{"text": "As the signal says.", "evidence": []string{"E1"}, "quotes": []string{"above its usual"}}}, "next_checks": []string{},
	})
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": string(content)}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 1000, "completion_tokens": 100},
	})
}

func TestEval(t *testing.T) {
	dir := t.TempDir()
	llm := &judgeLLM{}
	srv := httptest.NewServer(llm)
	defer srv.Close()
	ctx := t.Context()
	sc := pgtest.Store(t)
	st, err := store.Open(ctx, sc, "test")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Minute)
	for i, c := range []struct{ name, summary, feedback, note string }{
		{"disk", "disk use on web1 far above its usual level", finding.Useful, ""},
		{"logs", "log lines from web1 far above its usual rate", finding.Noise, ""},
		{"cpu", "CPU of web1 far above its usual level", "", ""},
		{"mem", "memory of web1 far above its usual level", finding.WrongCause, "a backup ran"},
	} {
		start := t0.Add(time.Duration(i) * time.Hour)
		cand := correlate.Candidate{
			ID: c.name + "@1", Fingerprint: c.name, Start: start, End: start.Add(10 * time.Minute), Title: c.summary,
			Signals: []detect.Signal{{ID: c.name, Start: start, Summary: c.summary}},
		}
		cs := &agent.Case{Candidate: cand.ID, Model: "first", Prompt: "triage/1", Pack: &agent.Pack{Candidate: cand.ID, Items: []agent.Evidence{
			{ID: "E1", Kind: "signal", Title: c.summary, Text: c.summary},
		}}, Verdict: &agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: c.name + " anomaly", Summary: "S."}}
		if err := st.SaveCandidate(ctx, cand, 0, start); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveFinding(ctx, finding.New(cand, cs), cs, start); err != nil {
			t.Fatal(err)
		}
		if c.feedback != "" {
			if err := st.SetFeedback(ctx, cand.ID, c.feedback, c.note, start.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
	}
	st.Close()
	cfgPath := filepath.Join(dir, "detective.yaml")
	writeFile(t, cfgPath, fmt.Sprintf("store: { url: %q }\nllm: { base_url: %s/v1, model: a, requests_per_minute: 0, features: { tools: native, response_format: json_schema }, currency: EUR, prices: { a: { input: 1, output: 2 } } }\n", sc.URL, srv.URL))
	variants := filepath.Join(dir, "variants.yaml")
	writeFile(t, variants, "variants:\n  - name: careful\n  - model: b\n")

	var out bytes.Buffer
	if err := runEval(ctx, []string{"-config", cfgPath, "-variants", variants, "-runs", "2"}, &out); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(strings.Fields(out.String()), " ")
	// The labelled cases only: careful notifies the useful one and neither the noise nor the wrong cause; b notifies all
	// three, and its answers on the wrong-cause case are listed with the explanation labelled wrong and the note.
	for _, want := range []string{
		"Judged 3 cases (1 useful, 1 noise, 1 wrong cause, 0 without feedback) from the stored evidence, judged again, 2 runs each.",
		// careful's model a has a price: 1,000 prompt and 100 completion tokens at 1 and 2 a million, six times; b's none.
		"careful 2 of 2 0 of 2 0 of 2 100% 0 of 3 0 6600 0.0072 EUR (0.0012 a triage)",
		"b 2 of 2 2 of 2 2 of 2 33% 0 of 3 0 6600 -",
		"noise anomaly/warning! expected/info expected/info anomaly/warning! anomaly/warning! logs anomaly",
		"labelled wrong: mem anomaly the note: a backup ran b, run 1: judged — As the signal says. b, run 2: judged",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "cpu anomaly") {
		t.Errorf("an unlabelled finding was judged:\n%s", got)
	}

	if strings.Contains(got, "careful, run") {
		t.Errorf("an answer that doesn't notify is listed under wrong cause:\n%s", got)
	}

	if len(llm.evidence) != 12 || !strings.Contains(llm.evidence[0], "E1 [signal] disk use on web1") {
		t.Errorf("%d requests; first evidence %q", len(llm.evidence), llm.evidence[0])
	}

	// With -parallel 5, five judgements are made at once, more than there are variants, and the report is the same.
	llm.mu.Lock()
	llm.delay, llm.peak = 20*time.Millisecond, 0
	llm.mu.Unlock()
	var par bytes.Buffer
	if err := runEval(ctx, []string{"-config", cfgPath, "-variants", variants, "-runs", "2", "-parallel", "5"}, &par); err != nil {
		t.Fatal(err)
	}
	if gotPar := strings.Join(strings.Fields(par.String()), " "); gotPar != got {
		t.Errorf("-parallel 5 reported\n%s\nwant the sequential report\n%s", gotPar, got)
	}
	if llm.peak != 5 {
		t.Errorf("%d requests at once at most, want 5", llm.peak)
	}
	if err := runEval(ctx, []string{"-config", cfgPath, "-parallel", "0"}, io.Discard); err == nil || !strings.Contains(err.Error(), "-parallel must be 1 or more") {
		t.Errorf("-parallel 0: %v", err)
	}

	// Naming a finding judges it, labelled or not.
	out.Reset()
	if err := runEval(ctx, []string{"-config", cfgPath, "-cases", finding.Finding{ID: "cpu@1"}.Short()}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1 without feedback") || !strings.Contains(out.String(), "cpu anomaly") {
		t.Errorf("named case:\n%s", out.String())
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestEvalCasesJudgedAgain checks that an earlier judgement with feedback is a case of its own, named #n, with the
// candidate as it saw it, and that the current judgement without feedback isn't.
func TestEvalCasesJudgedAgain(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Minute)
	cand := correlate.Candidate{ID: "mem@1", Fingerprint: "mem", Start: t0, Title: "memory high", Signals: []detect.Signal{
		{ID: "mem", Start: t0, Summary: "memory high"}, {ID: "oom", Start: t0.Add(time.Hour), Summary: "OOM kills"},
	}}
	if err := st.SaveCandidate(ctx, cand, 0, t0); err != nil {
		t.Fatal(err)
	}
	pack := &agent.Pack{Candidate: cand.ID, Items: []agent.Evidence{{ID: "E1", Kind: "signal", Text: "memory high"}}}
	first := &agent.Case{Candidate: cand.ID, Pack: pack, Verdict: &agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "high", Title: "usual"}}
	f := finding.New(cand, first)
	f.Judgement, f.Signals, f.JudgedAt = 1, []string{"mem"}, t0.Add(3*time.Minute)
	if err := st.SaveFinding(ctx, f, first, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFeedback(ctx, cand.ID, finding.WrongCause, "", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	again := &agent.Case{Candidate: cand.ID, Pack: pack, Verdict: &agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "OOM"}}
	f2 := finding.New(cand, again)
	f2.Judgement, f2.Signals, f2.Added, f2.JudgedAt = 2, []string{"mem", "oom"}, []string{"oom"}, t0.Add(65*time.Minute)
	if err := st.Rejudged(ctx, f2, again, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	cases, _, err := evalCases(ctx, st, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 || cases[0].name != f.Short()+"#1" || cases[0].finding.Feedback != finding.WrongCause || len(cases[0].cand.Signals) != 1 ||
		cases[0].stored.Verdict.Title != "usual" || !cases[0].at.IsZero() || cases[0].again != nil {
		t.Fatalf("cases = %+v", cases)
	}
	// The judgement made again replays at its own time, with what the live loop's evidence said of the first: when it
	// was made, the signal that joined since, and the feedback given on it before.
	named, _, err := evalCases(ctx, st, 0, f.Short())
	if err != nil || len(named) != 1 || named[0].name != f.Short() || len(named[0].cand.Signals) != 2 {
		t.Fatalf("named = %+v, %v", named, err)
	}
	a := named[0].again
	if !named[0].at.Equal(f2.JudgedAt) || a == nil || !a.Since.Equal(f.JudgedAt) || !slices.Equal(a.Added, []string{"oom"}) || a.Feedback != finding.WrongCause {
		t.Errorf("judged again at %v with %+v: want its own time, the first's time, oom added and the wrong-cause feedback", named[0].at, a)
	}
}

// TestAgainAfter leaves out feedback given after the judgement being replayed, which the live loop couldn't have seen,
// and works out the signals that joined when the judgement didn't record them.
func TestAgainAfter(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	prev := finding.Finding{Start: t0, JudgedAt: t0.Add(3 * time.Minute), Signals: []string{"mem"}, Feedback: finding.Noise, FeedbackAt: t0.Add(2 * time.Hour)}
	f := finding.Finding{JudgedAt: t0.Add(time.Hour)}
	cand := correlate.Candidate{Signals: []detect.Signal{{ID: "mem"}, {ID: "oom"}}}
	a := againAfter(prev, f, cand)
	if a.Feedback != "" || !slices.Equal(a.Added, []string{"oom"}) || !a.Since.Equal(prev.JudgedAt) {
		t.Errorf("again = %+v: want no feedback (given later), oom added, since the first judgement", a)
	}
}
