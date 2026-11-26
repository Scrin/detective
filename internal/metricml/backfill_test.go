package metricml

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/query"
)

// store answers backfill's queries: queue_depth of h1 and h2 (world's), and jobs_done of h1, a counter its exporter
// typed as a gauge, rising. It records the queries, and fails while fail is set.
type store struct {
	queries *[]string
	fail    *error
}

func (w store) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	*w.queries = append(*w.queries, q)
	if w.fail != nil && *w.fail != nil {
		return nil, *w.fail
	}
	switch q {
	case `{__name__="queue_depth", job="app"}`:
		return world{}.Range(ctx, `{job="app"}`, start, end, step)
	case `{__name__="jobs_done", job="app"}`:
		s := query.Series{Labels: map[string]string{"__name__": "jobs_done", "host": "h1", "job": "app"}}
		for t := start; !t.After(end); t = t.Add(step) {
			s.Points = append(s.Points, query.Point{T: t, V: float64(t.Sub(t0)/time.Minute)*5 + noise("jobs", t)})
		}
		return []query.Series{s}, nil
	}
	return nil, nil
}

// newBackfill returns a live Live recording new series, and a Backfill of 54 hours over history on a manual clock at
// at, without pacing.
func newBackfill(t *testing.T, at time.Time, types map[string]string) (*Live, *Backfill, *[]string, *error, *clock.Manual) {
	t.Helper()
	l, err := NewLive(LiveOptions{Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Types: types, Tiers: NewTiers(DefaultRollup(), DefaultRollup(), 10), Backfill: true})
	if err != nil {
		t.Fatal(err)
	}
	queries, fail := &[]string{}, new(error)
	c := clock.NewManual(at)
	b := NewBackfill(store{queries, fail}, BackfillOptions{
		History: 54 * time.Hour, Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Types: types, Clock: c,
	})
	return l, b, queries, fail, c
}

// push feeds l one sample of each series at at, as a push would.
func pushAt(l *Live, at time.Time, series ...map[string]string) {
	var batch []query.Series
	for _, ls := range series {
		batch = append(batch, query.Series{Labels: ls, Points: []query.Point{{T: at, V: daily(ls["host"], at)}}})
	}
	l.Feed(batch)
}

// TestBackfillLearnsAsFed: two new series of one family and job are read in one group, a query a chunk of 6 hours,
// and each takes exactly the models, last training and first sighting a detector fed that history directly has.
func TestBackfillLearnsAsFed(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	direct := New(DefaultConfig(), compose(), nil)
	hist, _ := world{}.Range(t.Context(), `{job="app"}`, at.Add(-54*time.Hour), at, time.Minute)
	direct.Ingest(hist)

	l, b, queries, _, _ := newBackfill(t, at, nil)
	pushAt(l, at.Add(time.Minute), gauge("h1"), gauge("h2"))
	b.Add(l.TakeNew())
	if n, _ := b.Waiting(); n != 2 || len(b.queue) != 1 {
		t.Fatalf("%d waiting in %d groups, want both in one", n, len(b.queue))
	}
	var report BackfillReport
	b.o.Observe = func(r BackfillReport) { report = r }
	if !b.Step(t.Context(), l.Adopt) {
		t.Fatal("nothing backfilled")
	}
	if report.Found != 2 || report.NotFound != 0 || report.Err != nil || report.Points != 2*(54*60+1) || report.Waiting != 0 {
		t.Errorf("report %+v: want both found, 54 hours of points each, none left", report)
	}
	if len(*queries) != 10 || slices.Compact(slices.Clone(*queries))[0] != `{__name__="queue_depth", job="app"}` || len(slices.Compact(slices.Clone(*queries))) != 1 {
		t.Errorf("queries %q: want one group's, in 10 chunks of 6 hours", *queries)
	}
	for _, h := range []string{"h1", "h2"} {
		k := labelKey(gauge(h), "queue_depth")
		got, want := l.d.series[k], direct.series[k]
		if len(want.models) < 16 || !reflect.DeepEqual(got.models, want.models) || got.lastTrain != want.lastTrain || got.first != want.first || !got.dirty {
			t.Errorf("%s: %d models, trained %v, first %v; want %d models as fed directly, trained %v, first %v, to save",
				h, len(got.models), got.lastTrain, got.first, len(want.models), want.lastTrain, want.first)
		}
		// Its training window: history's values before its own pushed one, a window back from it.
		if got.win.len() != 6*60+1 || !got.win.oldest().Equal(at.Add(time.Minute-6*time.Hour)) {
			t.Errorf("%s: a window of %d values from %v, want history's last 6 hours and the pushed one", h, got.win.len(), got.win.oldest())
		}
	}
	if b.Step(t.Context(), l.Adopt) {
		t.Error("backfilled again with nothing waiting")
	}
}

// TestBackfillMerges: a series that trained models from its pushes before its backfill keeps the newest of its own
// and its history's together, a ring's worth, oldest first, its own newest among them.
func TestBackfillMerges(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, _, _ := newBackfill(t, at, nil)
	for m := at.Add(-10 * time.Hour); !m.After(at); m = m.Add(time.Minute) {
		pushAt(l, m, gauge("h1"))
	}
	k := labelKey(gauge("h1"), "queue_depth")
	own := slices.Clone(l.d.series[k].models)
	if len(own) == 0 {
		t.Fatal("no models of its own from 10 hours of pushes")
	}
	b.Add(l.TakeNew())
	b.Step(t.Context(), l.Adopt)
	got := l.d.series[k].models
	newest := own[len(own)-1].to
	if len(got) != DefaultConfig().Models || !slices.IsSortedFunc(got, func(a, b Model) int { return int(a.to - b.to) }) ||
		!slices.ContainsFunc(got, func(m Model) bool { return m.to == newest }) {
		t.Errorf("%d models: want a full ring, oldest first, with its own newest (trained to %v)", len(got), newest)
	}
}

// TestBackfillRetypes: a series history shows to be a counter its exporter typed as a gauge is modelled by its rate,
// as history learned it, from its next sample on.
func TestBackfillRetypes(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	types := map[string]string{"jobs_done": "gauge"}
	l, b, _, _, _ := newBackfill(t, at, types)
	jobs := map[string]string{"__name__": "jobs_done", "host": "h1", "job": "app"}
	l.Feed([]query.Series{{Labels: jobs, Points: []query.Point{{T: at, V: 1}, {T: at.Add(time.Minute), V: 2}}}})
	k := labelKey(jobs, "jobs_done")
	if s := l.d.series[k]; s.kind != KindGauge {
		t.Fatalf("pushed: %v, want a gauge, as typed", s.kind)
	}
	b.Add(l.TakeNew())
	b.Step(t.Context(), l.Adopt)
	if s := l.d.series[k]; s.kind != KindRate || !s.retyped || len(s.models) == 0 || len(s.recent) != 0 || s.havePrev {
		t.Errorf("after the backfill: %v, retyped %v, %d models, run of %d: want its rate modelled, from its next sample", s.kind, s.retyped, len(s.models), len(s.recent))
	}
}

// TestBackfillNotFound: a series its group's query doesn't find learns from its pushes alone, counted.
func TestBackfillNotFound(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, _, _ := newBackfill(t, at, nil)
	other := map[string]string{"__name__": "queue_depth", "host": "h9", "job": "web"}
	pushAt(l, at, other)
	b.Add(l.TakeNew())
	found, notFound := 0, 0
	b.Step(t.Context(), func(ln *Learned) (int, int) {
		found, notFound = l.Adopt(ln)
		return found, notFound
	})
	if found != 0 || notFound != 1 || len(l.d.series[labelKey(other, "queue_depth")].models) != 0 {
		t.Errorf("found %d, not found %d: want it not found, without models", found, notFound)
	}
}

// TestBackfillPace: at Rate points a second, the reads take as long on the clock as their points at that rate.
func TestBackfillPace(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, _, c := newBackfill(t, at, nil)
	b.o.Rate = 1000
	pushAt(l, at, gauge("h1"), gauge("h2"))
	b.Add(l.TakeNew())
	b.Step(t.Context(), l.Adopt)
	points := 2 * (54*60 + 1)
	if took, want := c.Now().Sub(at), time.Duration(float64(points)/1000*float64(time.Second)); took < want-time.Millisecond || took > want+time.Millisecond {
		t.Errorf("took %s on the clock, want %s for %d points at 1000 a second", took, want, points)
	}
}

// TestBackfillRetries: a group whose read fails waits a minute, then two, and is read again, with the series that
// joined it meanwhile.
func TestBackfillRetries(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, fail, c := newBackfill(t, at, nil)
	*fail = errors.New("the metrics store answered 503")
	var reports []BackfillReport
	b.o.Observe = func(r BackfillReport) { reports = append(reports, r) }
	pushAt(l, at, gauge("h1"))
	b.Add(l.TakeNew())
	b.Step(t.Context(), l.Adopt)
	if len(reports) != 1 || reports[0].Err == nil || !reports[0].Retry.Equal(at.Add(time.Minute)) || reports[0].Waiting != 1 {
		t.Fatalf("reports %+v: want the failure, retried in a minute, the series still waiting", reports)
	}
	pushAt(l, at.Add(time.Minute), gauge("h2"))
	b.Add(l.TakeNew())
	if b.Step(t.Context(), l.Adopt) {
		t.Fatal("read again before its retry")
	}
	c.Advance(time.Minute)
	b.Step(t.Context(), l.Adopt)
	if r := reports[len(reports)-1]; !r.Retry.Equal(c.Now().Add(2 * time.Minute)) {
		t.Errorf("the second failure retries at %v, want in two minutes", r.Retry)
	}
	*fail = nil
	c.Advance(2 * time.Minute)
	b.Step(t.Context(), l.Adopt)
	if r := reports[len(reports)-1]; r.Err != nil || r.Found != 2 || r.Waiting != 0 {
		t.Errorf("after the store came back: %+v, want both series found, none waiting", r)
	}
}
