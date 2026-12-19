package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// open opens a store on a new database of its own, closed when t ends.
func open(t *testing.T) *store.Store {
	t.Helper()
	return openAt(t, pgtest.URL(t))
}

func openAt(t *testing.T, url string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), config.Store{URL: url, MaxConnections: config.DefaultMaxConnections}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestCandidates(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	c := correlate.Candidate{ID: "fp@1", Fingerprint: "fp", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "x", Summary: "disk filling"}}}
	if err := s.SaveCandidate(ctx, c, 42, t0); err != nil {
		t.Fatal(err)
	}
	open, err := s.OpenCandidates(ctx)
	if err != nil || len(open) != 1 || open[0].AnnotationID != 42 || open[0].Signals[0].ID != "x" {
		t.Fatalf("open = %+v, %v", open, err)
	}
	c.End = t0.Add(time.Hour)
	if err := s.SaveCandidate(ctx, c, 0, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if open, _ := s.OpenCandidates(ctx); len(open) != 0 {
		t.Errorf("still open: %+v", open)
	}
	got, err := s.Candidates(ctx, t0.Add(-time.Hour), t0.Add(time.Hour), 10)
	if err != nil || len(got) != 1 || got[0].AnnotationID != 42 || !got[0].End.Equal(c.End) {
		t.Fatalf("candidates = %+v, %v (the annotation ID must survive an update without one)", got, err)
	}
	starts, err := s.Starts(ctx, t0.Add(-24*time.Hour))
	if err != nil || len(starts["fp"]) != 1 || !starts["fp"][0].Equal(t0) {
		t.Errorf("starts = %v, %v", starts, err)
	}
	if err := s.DeleteCandidate(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Candidates(ctx, t0.Add(-time.Hour), t0.Add(time.Hour), 10); len(got) != 0 {
		t.Errorf("deleted candidate still stored: %+v", got)
	}
}

func TestTemplatesAndCursors(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	ts := []detect.TemplateState{{ID: 1, Template: "user <*> logged in", Path: []string{"#4", "user", "<*>"}, Count: 9}}
	if err := s.SaveTemplates(ctx, ts, []string{"a/shop#1"}); err != nil {
		t.Fatal(err)
	}
	ts[0].Count = 12
	if err := s.SaveTemplates(ctx, ts, []string{"a/shop#1", "b/db#1"}); err != nil {
		t.Fatal(err)
	}
	got, known, err := s.Templates(ctx)
	if err != nil || len(got) != 1 || got[0].Count != 12 || len(got[0].Path) != 3 || len(known) != 2 {
		t.Fatalf("templates = %+v, known = %v, %v", got, known, err)
	}

	if _, ok, err := s.Cursor(ctx, "evaluated"); ok || err != nil {
		t.Errorf("unset cursor: ok %v, err %v", ok, err)
	}
	at := time.UnixMilli(1_793_000_000_000)
	if err := s.SetCursor(ctx, "evaluated", at); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.Cursor(ctx, "evaluated"); !ok || err != nil || !got.Equal(at) {
		t.Errorf("cursor = %s, %v, %v", got, ok, err)
	}
}

func TestReopenKeepsData(t *testing.T) {
	ctx := context.Background()
	url := pgtest.URL(t)
	s := openAt(t, url)
	version, applied := s.Schema()
	if version < 1 || len(applied) != version {
		t.Errorf("schema %d, applied %v: want every migration applied to a new database", version, applied)
	}
	if err := s.SetCursor(ctx, "x", time.UnixMilli(5)); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = openAt(t, url)
	if v, applied := s.Schema(); v != version || len(applied) != 0 {
		t.Errorf("reopened: schema %d, applied %v: want %d, nothing applied again", v, applied, version)
	}
	if _, ok, _ := s.Cursor(ctx, "x"); !ok {
		t.Error("data lost on reopen")
	}
}

// TestMigrationsTogether opens one database from several stores at once, as a run and a serve starting together
// would: the migrations run once, under their lock, and every store opens.
func TestMigrationsTogether(t *testing.T) {
	url := pgtest.URL(t)
	errs := make(chan error, 4)
	for range 4 {
		go func() {
			s, err := store.Open(context.Background(), config.Store{URL: url, MaxConnections: 2}, "test")
			if err == nil {
				_ = s.Close()
			}
			errs <- err
		}()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestClassifications(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	at := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	if err := s.SaveClassifications(ctx, []store.Classification{
		{Template: "dial tcp <IP>: connection refused", Class: "error", Model: "m", Prompt: "classify/1", At: at},
		{Template: "request served in <NUM>", Class: "info", Model: "m", Prompt: "classify/1", At: at},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveClassifications(ctx, []store.Classification{{Template: "request served in <NUM>", Class: "debug", Model: "m", Prompt: "classify/2", At: at}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Classes(ctx)
	if err != nil || len(got) != 2 || got["dial tcp <IP>: connection refused"] != "error" || got["request served in <NUM>"] != "debug" {
		t.Fatalf("classes = %v, %v", got, err)
	}
}

func TestFindings(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	c := correlate.Candidate{ID: "c@1", Fingerprint: "fp", Start: t0, Title: "disk", Signals: []detect.Signal{{ID: "x"}}}
	if err := s.SaveCandidate(ctx, c, 77, t0); err != nil {
		t.Fatal(err)
	}
	f := finding.Finding{ID: "c@1", Fingerprint: "fp", Start: t0, Verdict: agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "Disk filling"}}
	cs := &agent.Case{Candidate: "c@1", Model: "m", ToolCalls: 2}
	if err := s.SaveFinding(ctx, f, cs, t0); err != nil {
		t.Fatal(err)
	}
	f.End = t0.Add(time.Hour)
	if err := s.SaveFinding(ctx, f, nil, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, gotCase, err := s.Finding(ctx, f.Short())
	if err != nil || got.ID != "c@1" || !got.End.Equal(f.End) || gotCase.ToolCalls != 2 {
		t.Fatalf("finding %+v, case %+v, %v: want it by its short ID, with the case kept through the update", got, gotCase, err)
	}
	if c, err := s.Candidate(ctx, correlate.ShortID("c@1")); err != nil || c.ID != "c@1" {
		t.Errorf("by short ID: %+v, %v", c, err)
	}
	if c, err := s.Candidate(ctx, "c@1"); err != nil || c.ID != "c@1" || c.AnnotationID != 77 {
		t.Errorf("candidate = %+v, %v", c, err)
	}
	if f, err := s.FindingOf(ctx, "c@1"); err != nil || f.ID != "c@1" {
		t.Errorf("finding of c@1: %+v, %v", f, err)
	}
	if _, err := s.FindingOf(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("finding of a missing candidate: %v", err)
	}
	if _, err := s.Candidate(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a missing candidate: %v, want ErrNotFound", err)
	}
	if err := s.SetFeedback(ctx, "c@1", "noise", "a nightly job", t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	past, err := s.PastFindings(ctx, []string{"other", "fp"}, t0.Add(24*time.Hour), 5)
	if err != nil || len(past) != 1 || past[0].Feedback != "noise" || past[0].FeedbackNote != "a nightly job" {
		t.Errorf("past = %+v, %v", past, err)
	}
	waiting := correlate.Candidate{ID: "w@2", Fingerprint: "fp2", Start: t0.Add(time.Hour), Title: "cpu", Signals: []detect.Signal{{ID: "y"}}}
	old := correlate.Candidate{ID: "o@3", Fingerprint: "fp3", Start: t0.Add(-10 * time.Hour), Title: "old", Signals: []detect.Signal{{ID: "z"}}}
	for _, c := range []correlate.Candidate{waiting, old} {
		if err := s.SaveCandidate(ctx, c, 0, t0); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.UntriagedCandidates(ctx, t0.Add(-6*time.Hour)); err != nil || len(got) != 1 || got[0].ID != "w@2" {
		t.Errorf("untriaged = %+v, %v: want the recent one without a finding", got, err)
	}
	if err := s.SetFeedback(ctx, "nope", "noise", "", t0); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("feedback on a missing finding: %v", err)
	}
}

// TestOpenFeedback: the live loop reads the feedback on open findings, and only theirs.
func TestOpenFeedback(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	for _, f := range []finding.Finding{
		{ID: "open@1", Fingerprint: "a", Start: t0},
		{ID: "quiet@2", Fingerprint: "b", Start: t0},
		{ID: "ended@3", Fingerprint: "c", Start: t0, End: t0.Add(time.Hour)},
	} {
		if err := s.SaveFinding(ctx, f, nil, t0); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"open@1", "ended@3"} {
		if err := s.SetFeedback(ctx, id, finding.Noise, "", t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.OpenFeedback(ctx); err != nil || len(got) != 1 || got["open@1"] != finding.Noise {
		t.Errorf("open feedback = %v, %v: want the open finding's noise alone", got, err)
	}
}

// TestSnapshots replaces a prefix's snapshots at once, dropping those of signals that went away, and leaves other
// prefixes alone.
func TestSnapshots(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	snap := func(name string, data string) detect.Snapshot {
		return detect.Snapshot{Name: name, Fingerprint: "fp-" + name, Until: t0, Data: []byte(data)}
	}
	if err := s.SaveSnapshots(ctx, detect.IntakeSnapshot, []detect.Snapshot{snap("intake", "rates")}, t0); err != nil {
		t.Fatal(err)
	}
	for _, snaps := range [][]detect.Snapshot{
		{snap("baseline/a", "1"), snap("baseline/b", "2")},
		{snap("baseline/a", "3")},
	} {
		if err := s.SaveSnapshots(ctx, detect.BaselinePrefix, snaps, t0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Snapshots(ctx, detect.BaselinePrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "baseline/a" || string(got[0].Data) != "3" || got[0].Fingerprint != "fp-baseline/a" || !got[0].Until.Equal(t0) {
		t.Errorf("baselines = %+v", got)
	}
	if got, _ := s.Snapshots(ctx, detect.IntakeSnapshot); len(got) != 1 || string(got[0].Data) != "rates" {
		t.Errorf("intake = %+v", got)
	}
	if err := s.SaveSnapshots(ctx, detect.BaselinePrefix, []detect.Snapshot{snap("intake", "x")}, t0); err == nil {
		t.Error("saved a snapshot outside its prefix")
	}
	// What the store holds, for metrics.
	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rows["snapshots"] != 2 || st.Rows["findings"] != 0 || st.Snapshots["baselines"] != 1 || st.Snapshots["log_rates"] != 5 {
		t.Errorf("stats = %+v", st)
	}
	if _, ok := st.Rows["schema_migrations"]; ok {
		t.Error("the migrations' own table counted")
	}
	if len(st.Bytes) != len(st.Rows) || st.Bytes["snapshots"] == 0 || st.Database == 0 || st.Server == "" {
		t.Errorf("sizes = %v, database %d, server %q: want every table's size, the database's and the server's version", st.Bytes, st.Database, st.Server)
	}
}

// TestCleansText stores what logs can hold and PostgreSQL's text can't, NUL bytes and invalid UTF-8, in titles,
// templates, classes and cases, and finds it again by the same text.
func TestCleansText(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	odd := "disk \x00full on \xffweb1"
	c := correlate.Candidate{ID: "odd@1", Fingerprint: "fp\x00", Start: t0, Title: odd, Signals: []detect.Signal{{ID: "x", Summary: odd}}}
	if err := s.SaveCandidate(ctx, c, 0, t0); err != nil {
		t.Fatal(err)
	}
	got, err := s.Candidate(ctx, "odd@1")
	cleaned := "disk \uFFFDfull on \uFFFDweb1"
	if err != nil || got.Title != cleaned || got.Signals[0].Summary != cleaned {
		t.Errorf("candidate = %+v, %v: want NUL and the invalid byte as U+FFFD", got, err)
	}
	if starts, _ := s.Starts(ctx, t0.Add(-time.Hour)); len(starts["fp\uFFFD"]) != 1 {
		t.Errorf("starts = %v, want the fingerprint cleaned", starts)
	}
	if err := s.SaveTemplates(ctx, []detect.TemplateState{{ID: 1, Template: odd, Path: []string{"#3", "\x00"}, Count: 1}}, []string{"a/\xff#1"}); err != nil {
		t.Fatal(err)
	}
	if ts, known, err := s.Templates(ctx); err != nil || len(ts) != 1 || ts[0].Template != cleaned || known[0] != "a/\uFFFD#1" {
		t.Errorf("templates = %+v, known %q, %v", ts, known, err)
	}
	if err := s.SaveClassifications(ctx, []store.Classification{{Template: odd, Class: "error", Model: "m", Prompt: "p", At: t0}}); err != nil {
		t.Fatal(err)
	}
	if classes, _ := s.Classes(ctx); classes[cleaned] != "error" {
		t.Errorf("classes = %q", classes)
	}
	f := finding.Finding{ID: "odd@1", Fingerprint: "fp", Start: t0, Verdict: agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: odd}}
	cs := &agent.Case{Candidate: "odd@1", Problems: []string{"quoted \x00 from a log line", `a literal \u0000 stays`}, ToolCalls: 1}
	if err := s.SaveFinding(ctx, f, cs, t0); err != nil {
		t.Fatal(err)
	}
	_, gotCase, err := s.Finding(ctx, "odd@1")
	if err != nil || gotCase.Problems[0] != "quoted \uFFFD from a log line" || gotCase.Problems[1] != `a literal \u0000 stays` {
		t.Errorf("case problems = %q, %v: want the NUL replaced and the escaped text kept", gotCase.Problems, err)
	}
	if js, err := s.JudgedBetween(ctx, t0.Add(-time.Hour), t0.Add(time.Hour)); err != nil || len(js) != 1 || len(js[0].Case.Problems) != 2 {
		t.Errorf("judged = %+v, %v: the database must still read the case", js, err)
	}
	if err := s.SetFeedback(ctx, "odd@1", "noise", "note \x00", t0); err != nil {
		t.Fatal(err)
	}
}

// TestJudgedBetween summarises each judgement's case in the database: the LLM's usage, the tool calls, the
// verifier's notes and the causes it kept, with earlier judgements before the current one.
func TestJudgedBetween(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	f := finding.Finding{ID: "c@1", Fingerprint: "fp", Start: t0, Verdict: agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "first"}}
	first := &agent.Case{
		Usage: agent.Usage{Requests: 3, PromptTokens: 900}, ToolCalls: 2, Problems: []string{"dropped a cause"},
		Verdict: &agent.Verdict{Causes: []agent.Cause{{Text: "a"}, {Text: "b"}}},
	}
	if err := s.SaveFinding(ctx, f, first, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFeedback(ctx, "c@1", "useful", "", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.Judgement, f.Verdict.Title = 2, "second"
	if err := s.Rejudged(ctx, f, &agent.Case{Usage: agent.Usage{Requests: 1}}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	js, err := s.JudgedBetween(ctx, t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil || len(js) != 2 {
		t.Fatalf("judged = %+v, %v", js, err)
	}
	if js[0].Seq != 1 || js[0].Verdict.Title != "first" || js[0].Feedback != "useful" || js[0].Case.Usage.PromptTokens != 900 ||
		js[0].Case.ToolCalls != 2 || len(js[0].Case.Problems) != 1 || js[0].Case.Kept != 2 {
		t.Errorf("earlier judgement = %+v", js[0])
	}
	if js[1].Seq != 0 || js[1].Verdict.Title != "second" || js[1].Feedback != "" || js[1].Case.Usage.Requests != 1 || js[1].Case.Kept != 0 {
		t.Errorf("current = %+v: want the new judgement, without feedback, and no causes without a verdict", js[1])
	}
	earlier, err := s.Judgements(ctx, "c@1")
	if err != nil || len(earlier) != 1 || earlier[0].Case == nil || earlier[0].Case.ToolCalls != 2 {
		t.Errorf("judgements = %+v, %v", earlier, err)
	}
	if err := s.Rejudged(ctx, finding.Finding{ID: "nope"}, nil, t0); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("rejudging a missing finding: %v", err)
	}
	if got, ok, err := s.Earliest(ctx); err != nil || ok {
		t.Errorf("earliest with no candidates = %s, %v, %v", got, ok, err)
	}
}

// TestVersion changes with each candidate, finding and feedback, and only then.
func TestVersion(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	v0, err := s.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCandidate(ctx, correlate.Candidate{ID: "c@1", Fingerprint: "fp", Start: t0, Title: "x"}, 0, t0); err != nil {
		t.Fatal(err)
	}
	v1, _ := s.Version(ctx)
	f := finding.Finding{ID: "c@1", Fingerprint: "fp", Start: t0, Verdict: agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "low", Title: "x"}}
	if err := s.SaveFinding(ctx, f, nil, t0); err != nil {
		t.Fatal(err)
	}
	v2, _ := s.Version(ctx)
	if err := s.SetFeedback(ctx, "c@1", "noise", "", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	v3, _ := s.Version(ctx)
	v4, _ := s.Version(ctx)
	if v0 == v1 || v1 == v2 || v2 == v3 || v3 != v4 {
		t.Errorf("versions %s, %s, %s, %s, %s: want a change at each write and none without", v0, v1, v2, v3, v4)
	}
	if got, ok, err := s.Earliest(ctx); err != nil || !ok || !got.Equal(t0) {
		t.Errorf("earliest = %s, %v, %v", got, ok, err)
	}
}

// TestLock lets one store at a time hold the runner's lock: another sees the holder's name until the first lets go.
func TestLock(t *testing.T) {
	ctx := context.Background()
	url := pgtest.URL(t)
	first, second := openAt(t, url), openAt(t, url)
	if holder, err := first.Lock(ctx); err != nil || holder != "" {
		t.Fatalf("first: holder %q, %v: want the lock", holder, err)
	}
	if holder, err := first.Lock(ctx); err != nil || holder != "" {
		t.Fatalf("first again: holder %q, %v: want it still held", holder, err)
	}
	holder, err := second.Lock(ctx)
	if err != nil || !strings.HasPrefix(holder, "detective/") || !strings.HasSuffix(holder, " test") {
		t.Fatalf("second: holder %q, %v: want the first's application name", holder, err)
	}
	_ = first.Close()
	if holder, err := second.Lock(ctx); err != nil || holder != "" {
		t.Errorf("second after the first closed: holder %q, %v: want the lock", holder, err)
	}
}

// TestNeedsURL refuses a store without a URL, with the setting to change.
func TestNeedsURL(t *testing.T) {
	if _, err := store.New(config.Store{}, "test"); err == nil || !strings.Contains(err.Error(), "store.url") {
		t.Errorf("err = %v, want one about store.url", err)
	}
}

// TestObservedCalls makes each store call a span named after what it's about, with the database's attributes, and
// tells the observer how it went: a record that isn't there is no failure.
func TestObservedCalls(t *testing.T) {
	ctx := context.Background()
	rec := tracingtest.Record(t)
	s := open(t)
	type call struct {
		op  string
		err error
	}
	var mu sync.Mutex
	var calls []call
	s.Observe(func(_ context.Context, op string, _ time.Duration, err error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call{op, err})
	})
	t0 := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if err := s.SaveCandidate(ctx, correlate.Candidate{ID: "c@1", Fingerprint: "fp", Start: t0, Title: "x"}, 0, t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Finding(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing finding: %v", err)
	}
	if err := s.SaveSnapshots(ctx, detect.BaselinePrefix, nil, t0); err != nil {
		t.Fatal(err)
	}
	want := []call{{store.OpCandidate, nil}, {store.OpRead, nil}, {store.OpBaselines, nil}}
	if len(calls) != len(want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d = %v, want %v", i, calls[i], want[i])
		}
	}
	spans := tracingtest.Named(rec, "store candidate")
	if len(spans) != 1 || tracingtest.Attr(spans[0], "db.system.name") != "postgresql" ||
		tracingtest.Attr(spans[0], "db.collection.name") != "candidates" || tracingtest.Attr(spans[0], "db.namespace") == "" {
		t.Errorf("spans = %v", spans)
	}
	if read := tracingtest.Named(rec, "store read"); len(read) != 1 || read[0].Status().Code == codes.Error {
		t.Errorf("the missing finding's span = %v, want one without an error", read)
	}
}

// TestTimesInMilliseconds stores and compares times in whole milliseconds, as the store always has: a finding isn't
// earlier than itself because its start in memory is finer than the stored one.
func TestTimesInMilliseconds(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	start := time.Date(2026, 11, 16, 19, 50, 37, 588_850_123, time.UTC)
	for i, at := range []time.Time{start.Add(-time.Hour), start} {
		f := finding.Finding{ID: fmt.Sprintf("c@%d", i), Fingerprint: "fp", Start: at, Verdict: agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "low", Title: "x"}}
		if err := s.SaveFinding(ctx, f, nil, at); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveCandidate(ctx, correlate.Candidate{ID: f.ID, Fingerprint: "fp", Start: at, Title: "x"}, 0, at); err != nil {
			t.Fatal(err)
		}
	}
	if past, err := s.PastFindings(ctx, []string{"fp"}, start, 10); err != nil || len(past) != 1 || past[0].ID != "c@0" {
		t.Errorf("past = %+v, %v: want only the earlier one, not the finding itself", past, err)
	}
	if got, _ := s.Candidates(ctx, start, start.Add(time.Minute), 10); len(got) != 1 || got[0].ID != "c@1" {
		t.Errorf("candidates from its start = %+v, want it", got)
	}
	if got, _ := s.Findings(ctx, start.Add(-time.Hour), start, 10); len(got) != 1 || got[0].ID != "c@0" {
		t.Errorf("findings up to its start = %+v, want only the earlier one", got)
	}
}

// TestFindingsAfter pages through findings newest first, one at a time, from where each page ended: two that started
// in the same millisecond are told apart by their IDs, so none is skipped or listed twice. CandidatesByID finds the
// candidates of a page's findings.
func TestFindingsAfter(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for id, at := range map[string]time.Time{"a": t0, "b": t0.Add(time.Minute), "c": t0.Add(time.Minute), "d": t0.Add(2 * time.Minute)} {
		f := finding.Finding{ID: id, Start: at, Verdict: agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "low", Title: id}}
		if err := s.SaveFinding(ctx, f, nil, at); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveCandidate(ctx, correlate.Candidate{ID: id, Start: at, Title: id}, 0, at); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	var after store.Position
	for range 5 {
		page, err := s.FindingsAfter(ctx, t0, t0.Add(time.Hour), after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		got = append(got, page[0].ID)
		after = store.Position{Start: page[0].Start, ID: page[0].ID}
	}
	if !slices.Equal(got, []string{"d", "c", "b", "a"}) {
		t.Errorf("paged %v, want newest first, the same start by ID: d c b a", got)
	}
	cs, err := s.CandidatesByID(ctx, []string{"b", "d", "nope"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	if slices.Sort(ids); !slices.Equal(ids, []string{"b", "d"}) {
		t.Errorf("candidates by ID: %v, want b and d", ids)
	}
}

// TestMetricML: series' states are upserted and returned; states saved before the cut-off are deleted when read;
// intervals are kept, an interval saved again takes its new end, and only those that ended since come back; the
// cursor holds how far the last save's models had read; intervals that ended before a time are deleted; the states
// of series let go are deleted, unless saved again in the same save.
func TestMetricML(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	old := []store.MetricMLSeries{{Key: "a", Data: []byte{1}}, {Key: "b", Data: []byte{2}}}
	ivs := []store.MetricMLInterval{{Key: "a", From: t0.Add(-5 * time.Hour), To: t0.Add(-4 * time.Hour)}, {Key: "a", From: t0.Add(-time.Hour), To: t0.Add(-50 * time.Minute)}}
	if err := s.SaveMetricML(ctx, old, ivs, nil, t0.Add(-60*time.Hour), t0.Add(-62*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ivs[1].To = t0.Add(-30 * time.Minute)
	if err := s.SaveMetricML(ctx, []store.MetricMLSeries{{Key: "a", Data: []byte{3}}}, ivs[1:], nil, t0, t0.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if through, ok, err := s.Cursor(ctx, store.CursorMetricML); err != nil || !ok || !through.Equal(t0.Add(-2*time.Minute)) {
		t.Errorf("checkpoint read through %v (%v, %v), want the last save's", through, ok, err)
	}
	series, intervals, err := s.MetricML(ctx, t0.Add(-54*time.Hour), t0.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 1 || series[0].Key != "a" || string(series[0].Data) != "\x03" || !series[0].SavedAt.Equal(t0) {
		t.Errorf("series %+v: want a's newer state, and b's too old to keep", series)
	}
	if len(intervals) != 1 || !intervals[0].To.Equal(t0.Add(-30*time.Minute)) {
		t.Errorf("intervals %+v: want the newer one, with its new end", intervals)
	}
	if all, _, _ := s.MetricML(ctx, t0.Add(-100*time.Hour), t0.Add(-100*time.Hour)); len(all) != 1 {
		t.Errorf("b came back after it was deleted: %+v", all)
	}
	if n, err := s.DeleteMetricMLIntervals(ctx, t0.Add(-time.Hour)); err != nil || n != 1 {
		t.Errorf("deleted %d intervals (%v), want the one that ended 4 hours ago", n, err)
	}
	if _, left, _ := s.MetricML(ctx, t0.Add(-100*time.Hour), t0.Add(-100*time.Hour)); len(left) != 1 || !left[0].To.Equal(t0.Add(-30*time.Minute)) {
		t.Errorf("intervals left %+v: want the newer one", left)
	}
	// c is let go, and a let go and back with a new state in the same save; their intervals stay till they're old.
	both := []store.MetricMLSeries{{Key: "a", Data: []byte{4}}, {Key: "c", Data: []byte{5}}}
	if err := s.SaveMetricML(ctx, both, nil, nil, t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveMetricML(ctx, both[:1], nil, []string{"a", "c"}, t0.Add(time.Minute), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if kept, left, _ := s.MetricML(ctx, t0.Add(-100*time.Hour), t0.Add(-100*time.Hour)); len(kept) != 1 || kept[0].Key != "a" || len(left) != 1 {
		t.Errorf("after letting go of a and c: states %+v, intervals %+v; want a's new state alone, and the interval kept", kept, left)
	}
}

// TestMetricMLPositions: the positions saved at a stop replace those of an earlier one, and a start takes them once,
// with when they were taken; after that there are none, as after a crash.
func TestMetricMLPositions(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	if ps, _, ok, err := s.TakeMetricMLPositions(ctx); err != nil || ok || len(ps) != 0 {
		t.Fatalf("before any stop: %+v %v %v, want none", ps, ok, err)
	}
	if err := s.SaveMetricMLPositions(ctx, []store.MetricMLPosition{{Key: "a", Data: []byte{1}}, {Key: "b", Data: []byte{2}}}, t0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveMetricMLPositions(ctx, []store.MetricMLPosition{{Key: "a", Data: []byte{3}}}, t0); err != nil {
		t.Fatal(err)
	}
	ps, at, ok, err := s.TakeMetricMLPositions(ctx)
	if err != nil || !ok || !at.Equal(t0) || len(ps) != 1 || ps[0].Key != "a" || string(ps[0].Data) != "\x03" {
		t.Fatalf("taken %+v at %s (%v, %v): want the last stop's alone", ps, at, ok, err)
	}
	if ps, _, ok, err := s.TakeMetricMLPositions(ctx); err != nil || ok || len(ps) != 0 {
		t.Errorf("taken again: %+v %v %v, want none", ps, ok, err)
	}
}

// TestAlerts: an alert is written by its fingerprint and start, a later write keeping when it was received and whether
// it only joins; Alerts lists those firing and those received since; ended ones go after DeleteEndedAlerts.
func TestAlerts(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	firing := alerts.Alert{
		Fingerprint: "f1", Labels: map[string]string{"alertname": "DiskFull", "host": "db\x001"},
		Annotations: map[string]string{"summary": "full"}, StartsAt: t0, Received: t0, LastSeen: t0, GroupKey: "g", Receiver: "detective",
	}
	ended := alerts.Alert{
		Fingerprint: "f2", Labels: map[string]string{"alertname": "Old"}, Annotations: map[string]string{},
		StartsAt: t0.Add(-72 * time.Hour), EndsAt: t0.Add(-71 * time.Hour), Received: t0.Add(-72 * time.Hour), LastSeen: t0.Add(-72 * time.Hour), JoinOnly: true,
	}
	if err := s.SaveAlerts(ctx, []alerts.Alert{firing, ended}); err != nil {
		t.Fatal(err)
	}
	again := firing
	again.Received, again.LastSeen, again.JoinOnly = t0.Add(time.Hour), t0.Add(time.Hour), true
	again.Annotations = map[string]string{"summary": "still full"}
	if err := s.SaveAlerts(ctx, []alerts.Alert{again}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Alerts(ctx, t0.Add(-24*time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("alerts = %+v, %v", got, err)
	}
	a := got[0]
	if a.Fingerprint != "f1" || !a.StartsAt.Equal(t0) || !a.EndsAt.IsZero() || !a.Received.Equal(t0) || !a.LastSeen.Equal(t0.Add(time.Hour)) ||
		a.JoinOnly || a.Annotations["summary"] != "still full" || a.Labels["host"] != "db\uFFFD1" || a.Receiver != "detective" {
		t.Errorf("alert = %+v", a)
	}
	if got, _ := s.Alerts(ctx, t0.Add(-100*time.Hour)); len(got) != 2 || !got[0].JoinOnly || got[0].EndsAt.IsZero() {
		t.Errorf("with the ended one: %+v", got)
	}
	if n, err := s.DeleteEndedAlerts(ctx, t0.Add(-70*time.Hour)); err != nil || n != 1 {
		t.Errorf("deleted %d, %v", n, err)
	}
	if got, _ := s.Alerts(ctx, t0.Add(-100*time.Hour)); len(got) != 1 {
		t.Errorf("after deleting: %+v", got)
	}
}
