package store_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// sqliteStore writes an SQLite store at schema version, from the migrations of the last Detective that kept one,
// and runs fill on it.
func sqliteStore(t *testing.T, version int, fill func(db *sql.DB)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "detective.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, _ := filepath.Glob("testdata/sqlite/*.sql")
	sort.Strings(files)
	// As Detective kept it: with a write-ahead log, which a clean close checkpoints and removes.
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	for i, f := range files[:version] {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, i+1); err != nil {
			t.Fatal(err)
		}
	}
	if fill != nil {
		fill(db)
	}
	return path
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// TestCopyFromSQLite copies a store as the last SQLite Detective left it, odd text included, and reads all of it
// back through the store.
func TestCopyFromSQLite(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) int64 { return t0.Add(d).UnixMilli() }
	cand := `{"id":"disk@1","fingerprint":"disk","start":"2026-11-10T09:00:00Z","title":"disk filling","signals":[{"id":"x","summary":"log line a\u0000b"}]}`
	fnd := `{"id":"disk@1","fingerprint":"disk","start":"2026-11-10T09:00:00Z","verdict":{"verdict":"anomaly","severity":"warning","confidence":"high","title":"Disk filling"},"judgement":2}`
	first := `{"id":"disk@1","fingerprint":"disk","start":"2026-11-10T09:00:00Z","verdict":{"verdict":"expected","severity":"info","confidence":"low","title":"First"}}`
	path := sqliteStore(t, store.SQLiteSchema, func(db *sql.DB) {
		mustExec(t, db, `INSERT INTO candidates VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, "disk@1", "disk", ms(0), ms(time.Hour), 1, "disk \x00filling", cand, 42, ms(time.Hour))
		mustExec(t, db, `INSERT INTO candidates VALUES (?, ?, ?, NULL, 0, ?, ?, NULL, ?)`, "cpu@2", "cpu", ms(2*time.Hour), "cpu", `{"id":"cpu@2","fingerprint":"cpu","title":"cpu"}`, ms(2*time.Hour))
		mustExec(t, db, `INSERT INTO findings (id, candidate, fingerprint, start_ms, end_ms, verdict, severity, confidence, title, data, case_json, notified, feedback, feedback_note, feedback_ms, updated_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, ?)`,
			"disk@1", "disk@1", "disk", ms(0), ms(time.Hour), "anomaly", "warning", "high", "Disk filling", fnd, `{"tool_calls":3,"problems":["quoted \u0000"]}`, 1, ms(time.Hour))
		mustExec(t, db, `INSERT INTO judgements VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, "disk@1", 1, first, "", "noise", "a nightly job", ms(30*time.Minute), ms(time.Hour))
		mustExec(t, db, `INSERT INTO templates VALUES (?, ?, ?, ?)`, 1, "disk \xff full", `["#3","disk"]`, 9)
		mustExec(t, db, `INSERT INTO known_templates VALUES (?), (?), (?)`, "a/shop#1", "b/db\xff#1", "b/db\xfe#1") // the last two are one once cleaned
		mustExec(t, db, `INSERT INTO classifications VALUES (?, ?, ?, ?, ?)`, "disk \xff full", "error", "m", "classify/1", ms(0))
		mustExec(t, db, `INSERT INTO cursors VALUES ('evaluated', ?)`, ms(3*time.Hour))
		mustExec(t, db, `INSERT INTO snapshots VALUES (?, ?, ?, ?, ?)`, "baseline/node_cpu", "fp", ms(3*time.Hour), ms(3*time.Hour), []byte{0, 1, 2, 255})
	})
	s := open(t)
	rep, err := s.CopyFromSQLite(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rows["candidates"] != 2 || rep.Rows["findings"] != 1 || rep.Rows["judgements"] != 1 || rep.Rows["known_templates"] != 2 ||
		rep.Skipped["known_templates"] != 1 || rep.Rows["snapshots"] != 1 || !rep.Evaluated.Equal(t0.Add(3*time.Hour)) {
		t.Errorf("report = %+v", rep)
	}

	c, err := s.Candidate(ctx, correlate.ShortID("disk@1"))
	if err != nil || c.AnnotationID != 42 || c.Title != "disk filling" || c.Signals[0].Summary != "log line a\uFFFDb" {
		t.Errorf("candidate by its short ID = %+v, %v", c, err)
	}
	if open, _ := s.OpenCandidates(ctx); len(open) != 1 || open[0].ID != "cpu@2" {
		t.Errorf("open = %+v, want the one without an end", open)
	}
	f, cs, err := s.Finding(ctx, finding.Finding{ID: "disk@1"}.Short())
	if err != nil || f.Verdict.Title != "Disk filling" || cs.ToolCalls != 3 || cs.Problems[0] != "quoted \uFFFD" {
		t.Errorf("finding = %+v, case %+v, %v", f, cs, err)
	}
	judged, err := s.Judgements(ctx, "disk@1")
	if err != nil || len(judged) != 1 || judged[0].Feedback != "noise" || judged[0].FeedbackNote != "a nightly job" || judged[0].Case != nil {
		t.Errorf("judgements = %+v, %v: want the earlier one with its feedback and no case", judged, err)
	}
	if js, err := s.JudgedBetween(ctx, t0.Add(-time.Hour), t0.Add(time.Hour)); err != nil || len(js) != 2 || js[1].Case.ToolCalls != 3 {
		t.Errorf("judged = %+v, %v", js, err)
	}
	ts, known, err := s.Templates(ctx)
	if err != nil || len(ts) != 1 || ts[0].Template != "disk \uFFFD full" || len(ts[0].Path) != 2 || len(known) != 2 {
		t.Errorf("templates = %+v, known %q, %v", ts, known, err)
	}
	if classes, _ := s.Classes(ctx); classes["disk \uFFFD full"] != "error" {
		t.Errorf("classes = %q", classes)
	}
	if at, ok, err := s.Cursor(ctx, "evaluated"); err != nil || !ok || !at.Equal(t0.Add(3*time.Hour)) {
		t.Errorf("cursor = %s, %v, %v", at, ok, err)
	}
	if snaps, err := s.Snapshots(ctx, detect.BaselinePrefix); err != nil || len(snaps) != 1 || string(snaps[0].Data) != "\x00\x01\x02\xff" {
		t.Errorf("snapshots = %+v, %v", snaps, err)
	}

	// The store isn't empty now: another copy needs -replace, and replaces everything.
	if _, err := s.CopyFromSQLite(ctx, path, false); err == nil || !strings.Contains(err.Error(), "give -replace") {
		t.Errorf("a second copy: %v, want it refused", err)
	}
	if err := s.SaveFinding(ctx, finding.Finding{ID: "new@9", Start: t0, Verdict: agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "low", Title: "x"}}, nil, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CopyFromSQLite(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FindingOf(ctx, "new@9"); err == nil {
		t.Error("a finding from before the replacing copy survived it")
	}
}

// TestCopyFromReadOnly copies a store from a directory it can't write to, as a read-only mount is, after the
// Detective that kept it stopped cleanly.
func TestCopyFromReadOnly(t *testing.T) {
	path := sqliteStore(t, store.SQLiteSchema, func(db *sql.DB) {
		mustExec(t, db, `INSERT INTO cursors VALUES ('evaluated', 1793000000000)`)
	})
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	rep, err := open(t).CopyFromSQLite(context.Background(), path, false)
	if err != nil || rep.Rows["cursors"] != 1 {
		t.Errorf("copy from a read-only directory: %+v, %v", rep, err)
	}
	if left, _ := filepath.Glob(path + "-*"); len(left) != 0 {
		t.Errorf("files left beside the store: %v", left)
	}
}

// TestCopyRefuses copies only a store at the last SQLite schema, and not into a store a Detective runs on.
func TestCopyRefuses(t *testing.T) {
	ctx := context.Background()
	old := sqliteStore(t, 4, nil)
	if _, err := open(t).CopyFromSQLite(ctx, old, false); err == nil || !strings.Contains(err.Error(), "schema 4") {
		t.Errorf("copying an older schema: %v", err)
	}
	if _, err := open(t).CopyFromSQLite(ctx, filepath.Join(t.TempDir(), "none.db"), false); err == nil {
		t.Error("copied a store that isn't there")
	}
	sc := pgtest.Store(t)
	runner := openAt(t, sc.URL)
	if holder, err := runner.Lock(ctx); err != nil || holder != "" {
		t.Fatal(holder, err)
	}
	if _, err := openAt(t, sc.URL).CopyFromSQLite(ctx, sqliteStore(t, store.SQLiteSchema, nil), false); err == nil || !strings.Contains(err.Error(), "runs on this store") {
		t.Errorf("copying under a running Detective: %v", err)
	}
}
