package query

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/conn"
)

// TestPace: a slot waits as long as keeps its share of the backend's time, longer when requests slow down; it backs
// off on timeouts, server errors and refusals for load, doubling to a ceiling, and not on a refused query; a success
// ends the backoff.
func TestPace(t *testing.T) {
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0)
	waited := func(p *Pace, took time.Duration, err error) time.Duration {
		t.Helper()
		c := p.Clock.(*clock.Manual)
		before := c.Now()
		if err := p.after(ctx, BackendLoki, took, err); err != nil {
			t.Fatal(err)
		}
		return c.Now().Sub(before)
	}
	p := &Pace{Share: 0.5, Clock: clock.NewManual(start)}
	if w := waited(p, 2*time.Second, nil); w != 2*time.Second {
		t.Errorf("at half the time, a 2s request waits %s, want 2s", w)
	}
	if w := waited(p, 20*time.Second, nil); w != 20*time.Second {
		t.Errorf("a slower request waits %s, want 20s", w)
	}
	quarter := &Pace{Share: 0.25, Clock: clock.NewManual(start)}
	if w := waited(quarter, time.Second, nil); w != 3*time.Second {
		t.Errorf("at a quarter, a 1s request waits %s, want 3s", w)
	}
	full := &Pace{Share: 1, Clock: clock.NewManual(start)}
	if w := waited(full, time.Minute, nil); w != 0 {
		t.Errorf("at the whole time, a request waits %s", w)
	}

	unavailable := &conn.HTTPError{StatusCode: http.StatusServiceUnavailable}
	tooMany := &conn.HTTPError{StatusCode: http.StatusTooManyRequests}
	refused := &conn.HTTPError{StatusCode: http.StatusBadRequest}
	b := &Pace{Share: 1, Clock: clock.NewManual(start)}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}
	for i, err := range []error{unavailable, context.DeadlineExceeded, tooMany} {
		if w := waited(b, time.Second, err); w != want[i] {
			t.Errorf("failure %d in a row (%v) waits %s, want %s", i+1, err, w, want[i])
		}
	}
	for range 10 {
		waited(b, time.Second, unavailable)
	}
	if w := waited(b, time.Second, unavailable); w != backoffMax {
		t.Errorf("a long run of failures waits %s, want the ceiling %s", w, backoffMax)
	}
	if w := waited(b, time.Second, refused); w != 0 {
		t.Errorf("a refused query waits %s; it says nothing of the backend's load", w)
	}
	waited(b, time.Second, nil)
	if w := waited(b, time.Second, unavailable); w != backoffFirst {
		t.Errorf("after a success, a failure waits %s, want %s again", w, backoffFirst)
	}
	if p.Paused() != 22*time.Second {
		t.Errorf("paused %s in all, want 22s", p.Paused())
	}

	// A context that ends cuts the wait short.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := (&Pace{Share: 0.1}).after(cancelled, BackendLoki, time.Hour, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
	var none *Pace
	if err := none.after(ctx, BackendLoki, time.Hour, nil); err != nil || none.Paused() != 0 {
		t.Error("no pace waits")
	}
}

// TestPaced: the paced copy rests after each request, and both take turns, so Loki still gets one query at a time.
func TestPaced(t *testing.T) {
	l := NewLogs(nil)
	p := l.Paced(&Pace{Share: 0.5})
	if l.Pace != nil || p.Pace == nil {
		t.Errorf("the original's pace: %+v, the copy's: %+v", l.Pace, p.Pace)
	}
	if err := p.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	busy, cancel := context.WithCancel(t.Context())
	cancel()
	if err := l.acquire(busy); err == nil {
		t.Error("the original got a turn during the copy's")
	}
	p.release()
	if err := l.acquire(t.Context()); err != nil {
		t.Error(err)
	}
}
