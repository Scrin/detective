package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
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
