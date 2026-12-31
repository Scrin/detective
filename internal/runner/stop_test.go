package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/store"
)

// stoppingSource serves a series that appeared, with something wrong, at since; stop, when set, is called with the
// answer to the second read: the values the evaluation looks at, which it reads after the history.
type stoppingSource struct {
	since time.Time
	stop  context.CancelFunc
	reads int
}

func (s *stoppingSource) Range(ctx context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := query.Series{Labels: map[string]string{"host": "db1"}}
	for t := start; !t.After(end); t = t.Add(step) {
		if !t.Before(s.since) {
			out.Points = append(out.Points, query.Point{T: t, V: 5})
		}
	}
	if s.reads++; s.reads == 2 && s.stop != nil {
		s.stop()
	}
	return []query.Series{out}, nil
}

// TestStopKeepsWhatWasFound: asked to stop in the middle of an evaluation, Detective still saves the candidate it had
// just found, sends and saves the verdict that was waiting, and records how far it evaluated, as it does when it runs
// on; nothing about it is a failure of the store. The next start goes on with the candidate and has it judged.
func TestStopKeepsWhatWasFound(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%v", stopped), func(t *testing.T) { stopKeeps(t, stopped) })
	}
}

func stopKeeps(t *testing.T, stopped bool) {
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	src := &stoppingSource{since: t0.Add(-20 * time.Minute)}
	if stopped {
		src.stop = stop
	}
	set := detect.NewSettings(r.cfg.Detect, time.UTC, time.Minute)
	engine := func() *detect.Engine {
		return detect.New(set, detect.Sources{Metrics: src}, inventory.NewMapping(config.Entities{Preset: "compose"}), []config.Signal{{
			Name: "discards", PromQL: "discards", Detectors: []string{config.DetectorHealth}, Direction: config.DirectionBoth, Limit: 1,
		}}, nil)
	}
	r.set, r.load, r.engine = set, query.NewLoad(time.Hour), engine()

	// A verdict the LLM reached just before.
	judged := correlate.Candidate{ID: "c@1", Start: t0.Add(-10 * time.Minute), LastActive: t0, Title: "web is slow", Signals: []detect.Signal{{
		ID: "s", Detector: "shift", Name: "latency", Start: t0.Add(-10 * time.Minute), Summary: "p95 rose",
		Entity: inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}},
	}}}
	if err := r.st.SaveCandidate(ctx, judged, 0, t0); err != nil {
		t.Fatal(err)
	}
	r.pending[judged.ID] = &pendingTriage{first: judged.Start, wanted: judged.Start, inflight: true, attempts: 1}
	r.work.triaged <- triaged{candidate: judged, judgement: 1, cs: &agent.Case{Candidate: judged.ID, Verdict: &agent.Verdict{
		Verdict: "anomaly", Severity: "critical", Confidence: "high", Title: "web is slow", Summary: "Slow.",
	}}}

	r.tick(ctx, t0.Add(-30*time.Minute), t0)
	if (ctx.Err() != nil) != stopped {
		t.Fatalf("asked to stop: %v, want %v", ctx.Err(), stopped)
	}

	after := t.Context()
	found := func(c store.Candidate) bool { return strings.Contains(c.ID, "discards") && c.Active() }
	if open, err := r.st.OpenCandidates(after); err != nil || !slices.ContainsFunc(open, found) {
		t.Errorf("the candidate just found isn't in the store: %+v, %v", open, err)
	}
	if len(sink.received()) == 0 {
		t.Error("the waiting verdict wasn't sent")
	}
	if f, err := r.st.FindingOf(after, judged.ID); err != nil || !f.Notified {
		t.Errorf("the waiting verdict's finding: notified %v, %v; want it saved as notified", f.Notified, err)
	}
	if at, ok, err := r.st.Cursor(after, "evaluated"); err != nil || !ok || !at.Equal(t0) {
		t.Errorf("evaluated up to %v (%v, %v), want %v", at, ok, err, t0)
	}
	if got := series(r.m.storeErrors); len(got) != 0 {
		t.Errorf("store errors counted: %v", got)
	}

	// The stop saves the engine's state, and the next start takes up both.
	r.saveBaselines(after)
	now := t0.Add(time.Minute)
	next := notifyRunner(t, &alertSink{}, now)
	next.st, next.set, next.load, next.engine = r.st, set, r.load, engine()
	if err := next.restoreBaselines(after, now); err != nil {
		t.Fatal(err)
	}
	if err := next.resumeLeftOpen(after); err != nil {
		t.Fatal(err)
	}
	if got := next.engine.Active(); len(got) != 1 || got[0].Name != "discards" {
		t.Errorf("signals going on after the restart: %+v, want the one just found", got)
	}
	if waiting, err := next.st.UntriagedCandidates(after, t0.Add(-time.Hour)); err != nil || !slices.ContainsFunc(waiting, found) {
		t.Errorf("waiting for triage after the restart: %+v, %v; want the candidate just found", waiting, err)
	}
}

// TestFinishing: what an evaluation does with what it found goes on through a stop for finishWithin, counted from the
// stop, or from when the evaluation turned to it if that's later; cut short then, it says so.
func TestFinishing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stopAfter is when Detective is asked to stop, 0 for before and -1 for never; takes, how long the work takes.
		stopAfter, takes time.Duration
		cut              bool
	}{
		{"no stop", -1, time.Hour, false},
		{"done in time", time.Second, 3900 * time.Millisecond, false},
		{"too slow", time.Second, 4100 * time.Millisecond, true},
		{"asked before, done in time", 0, 2900 * time.Millisecond, false},
		{"asked before, too slow", 0, 3100 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var buf bytes.Buffer
				log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}})
				if err != nil {
					t.Fatal(err)
				}
				r := &Runner{log: log}
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				switch {
				case tc.stopAfter == 0:
					stop()
				case tc.stopAfter > 0:
					time.AfterFunc(tc.stopAfter, stop)
				}
				fctx, finished := r.finishing(ctx)
				time.Sleep(tc.takes)
				synctest.Wait()
				if cut := fctx.Err() != nil; cut != tc.cut {
					t.Errorf("cut short %v, want %v", cut, tc.cut)
				}
				finished()
				synctest.Wait()
				if warned := strings.Contains(buf.String(), "evaluation cut short by the stop"); warned != tc.cut {
					t.Errorf("logged %q, want a warning: %v", buf.String(), tc.cut)
				}
			})
		})
	}
}

// brokenLLM fails every request, once stop, when set, has asked Detective to stop.
type brokenLLM struct{ stop context.CancelFunc }

func (b brokenLLM) Chat(ctx context.Context, _ llm.Request) (*llm.Response, error) {
	if b.stop != nil {
		b.stop()
		return nil, ctx.Err()
	}
	return nil, errors.New("connection refused")
}

// TestStoppedTriage: a triage the stop cut short isn't handed back as one that failed, which would be saved as a
// finding when it was the last try; a failure of the LLM is.
func TestStoppedTriage(t *testing.T) {
	cfg := &config.LLM{Model: "m"}
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handedBack := func(stopped bool) int {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		chat := brokenLLM{}
		if stopped {
			chat.stop = stop
		}
		w := newWorker()
		w.triager = agent.NewTriager(chat, cfg, nil, red, "")
		w.builder = &agent.Builder{Redact: red, Location: time.UTC}
		w.doTriage(ctx, triageJob{candidate: correlate.Candidate{
			ID: "c@1", Title: "web is slow", Signals: []detect.Signal{{ID: "s", Detector: "shift", Name: "latency", Summary: "p95 rose"}},
		}})
		return len(w.triaged)
	}
	if got := handedBack(false); got != 1 {
		t.Errorf("%d triages the LLM failed handed back, want 1", got)
	}
	// Handed back or not could be chance, as the worker may do either once it's asked to stop.
	for range 30 {
		if got := handedBack(true); got != 0 {
			t.Fatal("a triage the stop cut short was handed back")
		}
	}
}
