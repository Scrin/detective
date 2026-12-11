package query

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/conn"
)

// DefaultShare is the share of a backend's time a history replay keeps for its queries unless told otherwise.
const DefaultShare = 0.5

// Backing off after a failure: a timeout, a server error or a refusal for load (429) has the slot wait backoffFirst
// before its next request, doubling with each failure in a row up to backoffMax.
const (
	backoffFirst = 5 * time.Second
	backoffMax   = 2 * time.Minute
)

// Pace keeps a history replay's share of a backend's time. A replay of days or weeks asks for one range after
// another as fast as the backend answers, and each of those fans out into many subqueries on the server, so without
// pauses it keeps the backend busy for as long as it runs. The live loop doesn't pace: its requests come at the
// evaluation interval.
type Pace struct {
	// Share is the most of its time a request slot keeps the backend busy: after a request that took d, the slot
	// waits d×(1−Share)/Share before its next, so a backend that slows down gets longer pauses. 0 or 1 doesn't wait.
	Share float64
	// Clock waits; the real clock when nil.
	Clock clock.Clock
	// Log, when set, gets each backoff at DEBUG.
	Log *slog.Logger

	mu       sync.Mutex
	failures int
	paused   time.Duration
}

// after waits, holding the caller's slot, as long as the pace asks after a request to backend that took took and
// ended with err. It returns early, with ctx's error, when ctx ends.
func (p *Pace) after(ctx context.Context, backend string, took time.Duration, err error) error {
	if p == nil {
		return nil
	}
	var wait time.Duration
	if p.Share > 0 && p.Share < 1 {
		wait = time.Duration(float64(took) * (1 - p.Share) / p.Share)
	}
	p.mu.Lock()
	failures := 0
	switch {
	case err == nil:
		p.failures = 0
	case overloaded(ctx, err):
		p.failures++
		failures = p.failures
		wait = max(wait, min(backoffFirst<<min(failures-1, 8), backoffMax))
	}
	p.paused += wait
	p.mu.Unlock()
	if failures > 0 && p.Log != nil {
		p.Log.DebugContext(ctx, "query backoff", "backend", backend, "failures", failures, "wait", wait, "err", err)
	}
	c := p.Clock
	if c == nil {
		c = clock.Real{}
	}
	return c.Sleep(ctx, wait)
}

// Paused is how long the pace has had its slots wait, summed over them.
func (p *Pace) Paused() time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

// overloaded reports whether a failed request says the backend is struggling: a timeout or a server error, which the
// query layer retries smaller, or a refusal for load.
func overloaded(ctx context.Context, err error) bool {
	if ctx.Err() == nil && conn.StatusCode(err) == http.StatusTooManyRequests {
		return true
	}
	return tooBig(ctx, err)
}
