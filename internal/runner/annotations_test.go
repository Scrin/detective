package runner

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// fakeAnnotations is Grafana's annotations API. It answers status while that's set, and records every request.
type fakeAnnotations struct {
	mu       sync.Mutex
	status   int
	requests []string
	bodies   map[string]map[string]any
	nextID   int64
}

func (f *fakeAnnotations) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	f.requests = append(f.requests, key)
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"message":"no"}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.bodies[key] = body
	if r.Method == http.MethodPost {
		f.nextID++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": f.nextID})
		return
	}
	_, _ = w.Write([]byte(`{}`))
}

func (f *fakeAnnotations) set(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.requests = status, nil
}

func (f *fakeAnnotations) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// annotationRunner is a runner that writes annotations to a fake Grafana, with a store of its own.
func annotationRunner(t *testing.T, now time.Time) (*Runner, *fakeAnnotations, *clock.Manual, *store.Store) {
	t.Helper()
	ctx := t.Context()
	fake := &fakeAnnotations{bodies: map[string]map[string]any{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	ep, err := conn.New("grafana annotations", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Default()
	cfg.Location = time.UTC
	set := detect.NewSettings(cfg.Detect, time.UTC, time.Minute)
	clk := clock.NewManual(now)
	r := &Runner{
		cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clk, st: st, set: set,
		m: newMetrics(prometheus.NewRegistry()), ann: finding.NewAnnotator(ep, []string{"detective"}, ""),
		corr: correlate.New(time.UTC), engine: detect.New(set, detect.Sources{}, inventory.Mapping{}, nil, nil), load: query.NewLoad(time.Hour),
		annotated: map[string]annotated{}, annIDs: map[string]int64{}, findings: map[string]*finding.Finding{}, pending: map[string]*pendingTriage{},
		lastSeen: map[string]correlate.Candidate{},
	}
	return r, fake, clk, st
}

// TestAnnotationRetryOnEnd: a candidate that ends while Grafana fails would keep an open-ended annotation. The update
// is written again at the next evaluation, with the end, and the candidate is no longer waiting.
func TestAnnotationRetryOnEnd(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	evaluated := t0.Add(time.Hour)
	r, fake, clk, st := annotationRunner(t, evaluated.Add(2*time.Minute))
	web := inventory.Entity{Scope: inventory.Ref{Label: "service", Value: "web"}}
	quiet := correlate.Candidate{
		ID: "quiet", Start: t0, LastActive: t0.Add(45 * time.Minute), Title: "web log burst",
		Signals: []detect.Signal{{ID: "b", Detector: "deviation", Entity: web, Start: t0, End: t0.Add(45 * time.Minute), Summary: "more lines"}},
	}
	if err := st.SaveCandidate(ctx, quiet, 6, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCursor(ctx, "evaluated", evaluated); err != nil {
		t.Fatal(err)
	}
	if err := r.resumeLeftOpen(ctx); err != nil {
		t.Fatal(err)
	}

	fake.set(http.StatusBadGateway)
	clk.Set(evaluated.Add(correlate.Linger + time.Minute))
	r.tick(ctx, evaluated.Add(time.Minute), evaluated.Add(correlate.Linger))
	if got := fake.sent(); !slices.Equal(got, []string{"PATCH /api/annotations/6"}) {
		t.Fatalf("the ending's write only, with no retry in the evaluation that failed: %v", got)
	}
	w := r.unwritten["quiet"]
	if w == nil || w.c.Open() || w.id != 6 {
		t.Fatalf("the failed update waits for a retry, as the candidate ended: %+v", w)
	}
	if n := series(r.m.unwritten)[""]; n != 1 {
		t.Errorf("detective_annotations_unwritten = %v, want 1", n)
	}

	fake.set(0)
	clk.Set(clk.Now().Add(time.Minute))
	r.tick(ctx, evaluated.Add(correlate.Linger), evaluated.Add(correlate.Linger+time.Minute))
	body := fake.bodies["PATCH /api/annotations/6"]
	if body["timeEnd"] != float64(quiet.LastActive.UnixMilli()) {
		t.Errorf("the retry ends the annotation at %v, want where the candidate went quiet", body["timeEnd"])
	}
	if len(r.unwritten) != 0 || series(r.m.unwritten)[""] != 0 {
		t.Errorf("still waiting after the retry went through: %v", r.unwritten)
	}
}

// TestAnnotationRetryCreate: creating two candidates' annotations fails. The next evaluation tries the oldest only,
// as Grafana is still failing; once it answers, both are created, and the store has their IDs.
func TestAnnotationRetryCreate(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	r, fake, clk, st := annotationRunner(t, t0)
	web := inventory.Entity{Scope: inventory.Ref{Label: "service", Value: "web"}}
	a := correlate.Candidate{
		ID: "a", Start: t0, LastActive: t0, Title: "first",
		Signals: []detect.Signal{{ID: "s1", Detector: "shift", Entity: web, Start: t0}},
	}
	b := correlate.Candidate{
		ID: "b", Start: t0, LastActive: t0, Title: "second",
		Signals: []detect.Signal{{ID: "s2", Detector: "shift", Entity: web, Start: t0}},
	}

	fake.set(http.StatusServiceUnavailable)
	r.annotate(ctx, a, 0)
	clk.Set(t0.Add(time.Minute))
	r.annotate(ctx, b, 0)
	if r.unwritten["a"] == nil || r.unwritten["a"].id != 0 || r.unwritten["b"] == nil {
		t.Fatalf("both creates wait for a retry: %v", r.unwritten)
	}
	if n := counter(t, r.m.annotationErrors); n != 2 {
		t.Errorf("detective_annotation_errors_total = %v, want 2", n)
	}

	fake.set(http.StatusServiceUnavailable)
	r.retryAnnotations(ctx)
	if got := fake.sent(); len(got) != 0 {
		t.Errorf("tried again in the evaluation that failed: %v", got)
	}

	r.evaluations++
	fake.set(http.StatusServiceUnavailable)
	r.retryAnnotations(ctx)
	if got := fake.sent(); len(got) != 1 {
		t.Errorf("a retry pass while Grafana fails sent %v, want one request", got)
	}
	if r.unwritten["a"].since != t0 {
		t.Errorf("a failing retry moved the first failure's time to %v", r.unwritten["a"].since)
	}

	r.evaluations++
	fake.set(0)
	r.retryAnnotations(ctx)
	if got := fake.sent(); !slices.Equal(got, []string{"POST /api/annotations", "POST /api/annotations"}) {
		t.Errorf("once Grafana answers: %v, want both created", got)
	}
	if r.annIDs["a"] != 1 || r.annIDs["b"] != 2 || len(r.unwritten) != 0 {
		t.Errorf("annotation IDs %v, still waiting %v", r.annIDs, r.unwritten)
	}
	open, err := st.OpenCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, c := range open {
		ids[c.ID] = c.AnnotationID
	}
	if ids["a"] != 1 || ids["b"] != 2 {
		t.Errorf("the store's annotation IDs: %v", ids)
	}
}

// TestAnnotationRetryLimits: a write is given up an hour after its first failure; a refused credential turns
// annotations off and forgets what was waiting; a delete Grafana answers 404 to counts as done.
func TestAnnotationRetryLimits(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

	web := inventory.Entity{Scope: inventory.Ref{Label: "service", Value: "web"}}
	one := correlate.Candidate{
		ID: "a", Start: t0, LastActive: t0, Title: "one",
		Signals: []detect.Signal{{ID: "s1", Detector: "shift", Entity: web, Start: t0}},
	}

	t.Run("given up after an hour", func(t *testing.T) {
		r, fake, clk, _ := annotationRunner(t, t0)
		fake.set(http.StatusBadGateway)
		r.annotate(ctx, one, 5)
		clk.Set(t0.Add(annotationRetryFor + time.Minute))
		fake.set(http.StatusBadGateway)
		r.retryAnnotations(ctx)
		if got := fake.sent(); len(got) != 0 || len(r.unwritten) != 0 {
			t.Errorf("after an hour: sent %v, still waiting %v", got, r.unwritten)
		}
		if n := counter(t, r.m.annotationsLost); n != 1 {
			t.Errorf("detective_annotations_given_up_total = %v, want 1", n)
		}
	})

	t.Run("a refused credential", func(t *testing.T) {
		r, fake, _, _ := annotationRunner(t, t0)
		fake.set(http.StatusBadGateway)
		r.annotate(ctx, one, 5)
		r.evaluations++
		fake.set(http.StatusForbidden)
		r.retryAnnotations(ctx)
		if r.ann != nil || len(r.unwritten) != 0 || r.annotationsOff.IsZero() {
			t.Errorf("after a 403: annotator %v, still waiting %v", r.ann, r.unwritten)
		}
	})

	t.Run("a delete already done", func(t *testing.T) {
		r, fake, _, _ := annotationRunner(t, t0)
		fake.set(http.StatusBadGateway)
		r.unannotate(ctx, "folded", 9)
		if w := r.unwritten["folded"]; w == nil || !w.del || w.id != 9 {
			t.Fatalf("the failed delete waits for a retry: %+v", w)
		}
		r.evaluations++
		fake.set(http.StatusNotFound)
		r.retryAnnotations(ctx)
		if got := fake.sent(); !slices.Equal(got, []string{"DELETE /api/annotations/9"}) || len(r.unwritten) != 0 {
			t.Errorf("a 404 on the retry: sent %v, still waiting %v", got, r.unwritten)
		}
	})
}
