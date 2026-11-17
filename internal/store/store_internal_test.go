package store

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestNoNUL(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"x"}`:                 `{"a":"x"}`,
		`{"a":"x\u0000y"}`:          `{"a":"x\ufffdy"}`,
		`{"a":"\\u0000"}`:           `{"a":"\\u0000"}`,
		`{"a":"\\\u0000"}`:          `{"a":"\\\ufffd"}`,
		`{"a":"\"\u0000","b":"\\"}`: `{"a":"\"\ufffd","b":"\\"}`,
	} {
		if got := string(noNUL([]byte(in))); got != want {
			t.Errorf("noNUL(%s) = %s, want %s", in, got, want)
		}
	}
}

// counter counts the statements a store sends.
type counter struct{ n atomic.Int64 }

func (c *counter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*counter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestSavesInFewStatements sends each save as a handful of statements however much it holds, so a database across
// a network costs a few round trips, not one per row: n's catalogue was 3,001 templates and 5,025 known keys.
func TestSavesInFewStatements(t *testing.T) {
	ctx := context.Background()
	c := &counter{}
	s, err := newStore(config.Store{URL: pgtest.URL(t), MaxConnections: 2}, "test", c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	templates := make([]detect.TemplateState, 3001)
	known := make([]string, 5025)
	for i := range templates {
		templates[i] = detect.TemplateState{ID: i, Template: fmt.Sprintf("line %d <NUM>", i), Path: []string{"#3", "line"}, Count: i}
	}
	for i := range known {
		known[i] = fmt.Sprintf("scope/x#%d", i)
	}
	t0 := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	snaps := make([]detect.Snapshot, 33)
	for i := range snaps {
		snaps[i] = detect.Snapshot{Name: fmt.Sprintf("baseline/%d", i), Fingerprint: "fp", Until: t0, Data: make([]byte, 100_000)}
	}
	for name, save := range map[string]func() error{
		"templates": func() error { return s.SaveTemplates(ctx, templates, known) },
		"snapshots": func() error { return s.SaveSnapshots(ctx, detect.BaselinePrefix, snaps, t0) },
	} {
		before := c.n.Load()
		if err := save(); err != nil {
			t.Fatal(err)
		}
		// begin, two statements, commit
		if n := c.n.Load() - before; n > 4 {
			t.Errorf("saving %s sent %d statements, want at most 4", name, n)
		}
	}
	got, gotKnown, err := s.Templates(ctx)
	if err != nil || len(got) != 3001 || len(gotKnown) != 5025 || got[3000].Count != 3000 {
		t.Errorf("templates: %d, known %d, %v", len(got), len(gotKnown), err)
	}
}

// TestConnections sets every connection's limits and name, keeping limits the URL sets.
func TestConnections(t *testing.T) {
	ctx := context.Background()
	url := pgtest.URL(t)
	sep := " "
	if strings.Contains(url, "://") {
		sep = "&"
		if !strings.Contains(url, "?") {
			sep = "?"
		}
	}
	s, err := Open(ctx, config.Store{URL: url + sep + "lock_timeout=3s", MaxConnections: 2}, "serve")
	if err != nil {
		// A key=value string takes runtime parameters through options instead.
		s, err = Open(ctx, config.Store{URL: url + " options='-c lock_timeout=3s'", MaxConnections: 2}, "serve")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var statement, lock, app string
	if err := s.pool.QueryRow(ctx, `SELECT current_setting('statement_timeout'), current_setting('lock_timeout'), current_setting('application_name')`).
		Scan(&statement, &lock, &app); err != nil {
		t.Fatal(err)
	}
	if statement != "30s" || lock != "3s" || !strings.HasPrefix(app, "detective/") || !strings.HasSuffix(app, " serve") {
		t.Errorf("statement_timeout %s, lock_timeout %s, application_name %q", statement, lock, app)
	}
}

// TestTLS reads how connections use TLS from sslmode, and flags a password that goes to a host beyond a private
// network without a verified server.
func TestTLS(t *testing.T) {
	for _, tc := range []struct{ url, tls, plain string }{
		{"postgres://u:pw@db.example.com/d?sslmode=disable", TLSNone, "db.example.com"},
		{"postgres://u:pw@db.example.com/d?sslmode=allow", TLSOptional, "db.example.com"},
		{"postgres://u:pw@db.example.com/d?sslmode=prefer", TLSOptional, "db.example.com"},
		{"postgres://u:pw@db.example.com/d?sslmode=require", TLSUnverified, "db.example.com"},
		{"postgres://u:pw@db.example.com/d?sslmode=verify-full", TLSVerified, ""},
		{"postgres://u:pw@10.0.0.5/d?sslmode=disable", TLSNone, ""},
		{"postgres://u:pw@postgres/d?sslmode=disable", TLSNone, ""},
		{"postgres://u@db.example.com/d?sslmode=disable", TLSNone, ""}, // no password: nothing to read on the way
		{"host=/run/postgresql user=u password=pw dbname=d sslmode=disable", TLSNone, ""},
	} {
		s, err := New(config.Store{URL: tc.url, MaxConnections: 1}, "test")
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		if got := s.TLS(); got != tc.tls {
			t.Errorf("%s: TLS %s, want %s", tc.url, got, tc.tls)
		}
		if got := s.PlainCredential(); got != tc.plain {
			t.Errorf("%s: plain credential to %q, want %q", tc.url, got, tc.plain)
		}
		_ = s.Close()
	}
}
