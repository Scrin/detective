package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/traces"
)

// Timing of the trace detector's start.
const (
	// tracesProbe is how long the check that Tempo answers the detector's query may take.
	tracesProbe = 30 * time.Second
	// tracesLearn is how long reading the days Tempo holds may take at a first start; past it, the detector learns
	// from what comes for tracesWarmUp before it raises anything.
	tracesLearn  = 3 * time.Minute
	tracesWarmUp = 24 * time.Hour
)

// tracesFormat is the format of the saved patterns, part of their snapshot's fingerprint.
// Format 2 keeps the paths in span names, which 1 masked whole; 3 masks a path's variable segments alike, and ULIDs.
const tracesFormat = "3"

// traceState is the trace detector, its counters, and from when it's been off, if it is.
type traceState struct {
	d    *traces.Detector
	m    *traceMetrics
	last traces.Stats
	// fingerprint is the saved patterns': the format, the query and the masks, which make the patterns.
	fingerprint string
}

// startTraces sets the trace detector up, when sources.tempo is set and detect.traces isn't turned off: what an earlier
// run knew is restored, or the days Tempo holds are read, before it raises anything. When Tempo answers no TraceQL
// metrics, or not the query's structural operator, it stays off, and the Status page says why.
func (r *Runner) startTraces(ctx context.Context, eps *conn.Endpoints, observe query.Observer, mapping inventory.Mapping, now time.Time) error {
	tc := r.cfg.Detect.Traces
	if !tc.On(r.cfg.Sources.Tempo != nil) || eps.Tempo == nil {
		return nil
	}
	tq := query.NewTraces(tempo.New(eps.Tempo))
	tq.Observe, tq.Log = observe, r.logs.query
	masks := redact.Patterns(r.cfg)
	d, err := traces.New(traces.Options{
		Source: tq, Mapping: mapping, Step: r.set.Interval, KnownDays: tc.KnownDays, CloseAfter: time.Duration(tc.CloseAfter),
		Ignore: tc.IgnoreServices, Masks: masks, Open: tc.Open, Log: r.logs.detect,
	})
	if err != nil {
		return fmt.Errorf("traces: %w", err)
	}
	lag := time.Duration(r.cfg.Detect.Lag)
	q := traces.Query(mapping)
	pctx, cancel := context.WithTimeout(ctx, tracesProbe)
	_, err = tq.Metrics(pctx, q, now.Add(-lag-5*time.Minute), now.Add(-lag-time.Minute), time.Minute)
	cancel()
	if code := conn.StatusCode(err); code == http.StatusNotFound || code == http.StatusBadRequest {
		r.tracesOff = now
		r.logs.detect.WarnContext(ctx, "trace detector off", "reason", "Tempo answers no TraceQL metrics for its query", "err", err)
		return nil
	}
	ts := &traceState{d: d, m: newTraceMetrics(r.reg), fingerprint: tracesFingerprint(q, masks)}
	r.traces = ts
	if n, ok := r.restoreTraces(ctx, ts, now); ok {
		r.logs.detect.InfoContext(ctx, "trace patterns restored", "patterns", n)
		return nil
	}
	started := time.Now()
	lctx, cancel := context.WithTimeout(ctx, tracesLearn)
	defer cancel()
	if err := d.Learn(lctx, now.Add(-time.Duration(tc.KnownDays)*24*time.Hour), now.Add(-lag)); err != nil {
		d.Warm(now.Add(tracesWarmUp))
		r.logs.detect.WarnContext(ctx, "trace history not read: patterns are learned for a day before any is new", "err", err)
		return nil
	}
	_, known := d.Stats()
	r.logs.detect.InfoContext(ctx, "trace history read", "patterns", known, "duration", time.Since(started).Round(time.Second))
	return nil
}

// tracesFingerprint is the saved patterns' fingerprint: a pattern is what the query groups by, reduced by the masks.
func tracesFingerprint(q string, masks map[string]string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(q))
	names := make([]string, 0, len(masks))
	for n := range masks {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		_, _ = fmt.Fprintf(h, "\x00%s=%s", n, masks[n])
	}
	return fmt.Sprintf("%s:%016x", tracesFormat, h.Sum64())
}

// restoreTraces puts back the patterns an earlier run knew, when its query and masks were the same, and returns how
// many.
func (r *Runner) restoreTraces(ctx context.Context, ts *traceState, now time.Time) (int, bool) {
	snaps, err := r.st.Snapshots(ctx, store.TracesSnapshot)
	if err != nil {
		r.storeFailed(ctx, store.OpTraces, err)
		return 0, false
	}
	for _, sn := range snaps {
		if sn.Name != store.TracesSnapshot {
			continue
		}
		if sn.Fingerprint != ts.fingerprint {
			r.logs.detect.InfoContext(ctx, "trace patterns not restored", "reason", "the query or the masks changed")
			return 0, false
		}
		var st traces.State
		if err := json.Unmarshal(sn.Data, &st); err != nil {
			r.logs.detect.WarnContext(ctx, "the saved trace patterns can't be read: the history is read again", "err", err)
			return 0, false
		}
		ts.d.Restore(st, now)
		_, n := ts.d.Stats()
		return n, true
	}
	return 0, false
}

// saveTraces keeps the patterns the trace detector knows, with the rest of the state.
func (r *Runner) saveTraces(ctx context.Context) {
	if r.traces == nil {
		return
	}
	data, err := json.Marshal(r.traces.d.State())
	if err != nil {
		return
	}
	now := r.clk.Now()
	snap := detect.Snapshot{Name: store.TracesSnapshot, Fingerprint: r.traces.fingerprint, Until: now, Data: data}
	if err := r.st.SaveSnapshots(ctx, store.TracesSnapshot, []detect.Snapshot{snap}, now); err != nil {
		r.storeFailed(ctx, store.OpTraces, err)
	}
}

// evaluateTraces adds the trace detector's signals from from to to.
func (r *Runner) evaluateTraces(ctx context.Context, from, to time.Time, res *detect.Result) {
	if r.traces == nil {
		return
	}
	tr := r.traces.d.Evaluate(ctx, from, to)
	res.Opened = append(res.Opened, tr.Opened...)
	res.Closed = append(res.Closed, tr.Closed...)
	res.Errors = append(res.Errors, tr.Errors...)
	st, known := r.traces.d.Stats()
	r.traces.m.observe(r.traces.last, st, known)
	r.traces.last = st
}

// keepTraces marks the trace signals restored whose candidates were resumed, which go on in them.
func (r *Runner) keepTraces(keep func(detect.Signal) bool) []detect.Signal {
	if r.traces == nil {
		return nil
	}
	return r.traces.d.KeepActive(keep)
}

func (r *Runner) traceSignals() []detect.Signal {
	if r.traces == nil {
		return nil
	}
	return r.traces.d.Active()
}

// traceMetrics count what the trace detector does.
type traceMetrics struct {
	patterns prometheus.Gauge
	outcomes *prometheus.CounterVec
	lasting  *prometheus.CounterVec
}

func newTraceMetrics(reg *prometheus.Registry) *traceMetrics {
	m := &traceMetrics{
		patterns: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "detective_trace_patterns", Help: "Error patterns in traces the trace detector knows: seen on their service in the last detect.traces.known_days.",
		}),
		outcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_trace_patterns_new_total",
			Help: "Error patterns in traces first seen on their service, by outcome: signal (it raised a signal) or learned (while warming up, or of an ignored service).",
		}, []string{"outcome"}),
		lasting: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_trace_errors_lasting_total",
			Help: "New error patterns in traces that lasted, as detect.traces.open has it, by what became of its signal: open (it may open a candidate), same_service (it may too, but joins its service's), capped or off (it only joins).",
		}, []string{"outcome"}),
	}
	if reg != nil {
		reg.MustRegister(m.patterns, m.outcomes, m.lasting)
	}
	zeroCounters(m.outcomes, []string{"signal", "learned"})
	zeroCounters(m.lasting, []string{traces.LastingOpen, traces.LastingSameService, traces.LastingCapped, traces.LastingOff})
	return m
}

func (m *traceMetrics) observe(was, now traces.Stats, known int) {
	m.patterns.Set(float64(known))
	if d := now.New - was.New; d > 0 {
		m.outcomes.WithLabelValues("signal").Add(float64(d))
	}
	if d := now.Learned - was.Learned; d > 0 {
		m.outcomes.WithLabelValues("learned").Add(float64(d))
	}
	for outcome, d := range map[string]int{
		traces.LastingOpen: now.Open - was.Open, traces.LastingSameService: now.SameService - was.SameService,
		traces.LastingCapped: now.Capped - was.Capped, traces.LastingOff: now.Off - was.Off,
	} {
		if d > 0 {
			m.lasting.WithLabelValues(outcome).Add(float64(d))
		}
	}
}
