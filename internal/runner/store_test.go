package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// storeRunner is a runner with only what opening the store needs, logging into buf.
func storeRunner(t *testing.T, sc config.Store, buf *bytes.Buffer) *Runner {
	t.Helper()
	st, err := store.New(sc, "run")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &Runner{st: st, clk: clock.NewManual(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)), logs: newLoggers(log)}
}

// phaseBecomes waits for r's phase to be want.
func phaseBecomes(t *testing.T, r *Runner, want string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		r.mu.Lock()
		got := r.status.Phase
		r.mu.Unlock()
		if got == want {
			return
		}
	}
	t.Fatalf("phase never became %q", want)
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after 10 s")
		return nil
	}
}

// TestOpenStoreWaitsForTheLock starts while another Detective holds the store's lock: it waits, saying whose the
// lock is, and starts once that one stops.
func TestOpenStoreWaitsForTheLock(t *testing.T) {
	ctx := t.Context()
	sc := pgtest.Store(t)
	other, err := store.Open(ctx, sc, "run")
	if err != nil {
		t.Fatal(err)
	}
	if holder, err := other.Lock(ctx); err != nil || holder != "" {
		t.Fatalf("other: holder %q, %v", holder, err)
	}
	var buf bytes.Buffer
	r := storeRunner(t, sc, &buf)
	done := make(chan error, 1)
	go func() { done <- r.openStore(ctx) }()
	phaseBecomes(t, r, "starting: waiting for another Detective on the store to stop")
	_ = other.Close()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	logged := buf.String()
	if !strings.Contains(logged, `"msg":"waiting for the store"`) || !strings.Contains(logged, `"holder":"detective/`) ||
		!strings.Contains(logged, `"msg":"store opened"`) {
		t.Errorf("log = %s, want the wait with the holder's name, then the store opened", logged)
	}
	third, err := store.New(sc, "run")
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	if holder, err := third.Lock(ctx); err != nil || holder == "" {
		t.Errorf("another runner: holder %q, %v: want the lock held by the one that started", holder, err)
	}
}

// TestOpenStoreRetries keeps trying a database it can't reach until it's stopped, saying why.
func TestOpenStoreRetries(t *testing.T) {
	var buf bytes.Buffer
	r := storeRunner(t, config.Store{URL: "host=" + t.TempDir() + " user=detective dbname=detective", MaxConnections: 1}, &buf)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.openStore(ctx) }()
	phaseBecomes(t, r, "starting: waiting for the store")
	cancel()
	if err := waitDone(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the stop", err)
	}
	if !strings.Contains(buf.String(), `"msg":"store unreachable"`) {
		t.Errorf("log = %s, want why it waits", buf.String())
	}
}

// TestKeepLock notices that another Detective took the lock while this one's connection to it was gone, waits for
// that one to stop, and carries on with the lock.
func TestKeepLock(t *testing.T) {
	ctx := t.Context()
	sc := pgtest.Store(t)
	var buf bytes.Buffer
	r := storeRunner(t, sc, &buf)
	if err := r.openStore(ctx); err != nil {
		t.Fatal(err)
	}
	// Cut the lock's connection, as a network failure would, and let another Detective take the lock.
	conn, err := pgx.Connect(ctx, sc.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var cut bool
	if err := conn.QueryRow(ctx, `SELECT pg_terminate_backend(l.pid) FROM pg_locks l
		WHERE l.locktype = 'advisory' AND l.granted AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())`).
		Scan(&cut); err != nil || !cut {
		t.Fatalf("cutting the lock's connection: %v, %v", cut, err)
	}
	other, err := store.New(sc, "run")
	if err != nil {
		t.Fatal(err)
	}
	if holder, err := other.Lock(ctx); err != nil || holder != "" {
		t.Fatalf("other: holder %q, %v: want the lock, free once the connection went", holder, err)
	}
	done := make(chan error, 1)
	go func() { done <- r.keepLock(ctx) }()
	phaseBecomes(t, r, "starting: waiting for another Detective on the store to stop")
	_ = other.Close()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	phaseBecomes(t, r, "running")
	if !strings.Contains(buf.String(), `"msg":"store taken"`) {
		t.Errorf("log = %s, want the lost lock noted", buf.String())
	}
	if holder, err := r.st.Lock(ctx); err != nil || holder != "" {
		t.Errorf("after: holder %q, %v: want the lock held again", holder, err)
	}
}
