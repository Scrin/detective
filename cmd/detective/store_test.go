package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// TestStoreCopy copies an earlier Detective's SQLite store into the configured one and says what it copied.
func TestStoreCopy(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "detective.db")
	db, err := sql.Open("sqlite", "file:"+from)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("../../internal/store/testdata/sqlite/*.sql")
	sort.Strings(files)
	stmts := []string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY)`}
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		stmts = append(stmts, string(b), fmt.Sprintf(`INSERT INTO schema_migrations VALUES (%d)`, i+1))
	}
	stmts = append(stmts, `INSERT INTO candidates VALUES ('c@1', 'fp', 1793000000000, NULL, 0, 'x', '{"id":"c@1"}', NULL, 1793000000000)`,
		`INSERT INTO cursors VALUES ('evaluated', 1793000060000)`)
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	_ = db.Close()
	cfgPath := filepath.Join(dir, "detective.yaml")
	writeFile(t, cfgPath, fmt.Sprintf("store: { url: %q }\n", pgtest.Store(t).URL))

	var out bytes.Buffer
	if err := runStore(t.Context(), []string{"copy", "-config", cfgPath, "-from", from}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "candidates       1") || !strings.Contains(got, "evaluated up to 2026-10-26T07:34:20Z") {
		t.Errorf("output:\n%s", got)
	}
	if err := runStore(t.Context(), []string{"copy", "-config", cfgPath, "-from", from}, &out); err == nil || !strings.Contains(err.Error(), "-replace") {
		t.Errorf("a second copy: %v, want it refused without -replace", err)
	}
	if err := runStore(t.Context(), []string{"copy", "-config", cfgPath}, &out); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("without -from: %v", err)
	}
}
