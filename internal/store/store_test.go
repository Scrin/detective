package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/store"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "detective.db"))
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
	path := filepath.Join(t.TempDir(), "detective.db")
	s, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetCursor(ctx, "x", time.UnixMilli(5)); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = store.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopening (migrations must be idempotent): %v", err)
	}
	defer s.Close()
	if _, ok, _ := s.Cursor(ctx, "x"); !ok {
		t.Error("data lost on reopen")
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
	if st.Files["db"] == 0 || st.Files["wal"] == 0 {
		t.Errorf("files = %v, want the database and its WAL", st.Files)
	}
}

// TestStoreIsPrivate creates the database readable by its owner alone, and makes an existing one so, with its WAL.
func TestStoreIsPrivate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	check := func(paths ...string) {
		t.Helper()
		for _, p := range paths {
			fi, err := os.Stat(p)
			if err != nil {
				t.Errorf("%s: %v", filepath.Base(p), err)
				continue
			}
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v", filepath.Base(p), fi.Mode().Perm())
			}
		}
	}
	fresh := filepath.Join(dir, "fresh.db")
	st, err := store.Open(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	check(fresh, fresh+"-wal") // SQLite deletes the WAL at the last close, so it's checked while open
	st.Close()

	old := filepath.Join(dir, "old.db")
	for _, p := range []string{old, old + "-wal"} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err = store.Open(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	check(old, old+"-wal")
	st.Close()
}
