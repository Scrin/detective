package metricml

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/query"
)

// store answers backfill's queries: queue_depth of h1 and h2 (world's); jobs_done of h1, a counter its exporter typed
// as a gauge, rising; and a summary's quantile of h1 that is NaN throughout. It records the queries, and fails while
// fail is set.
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
	case `{__name__="request_seconds", job="app"}`:
		s := query.Series{Labels: map[string]string{"__name__": "request_seconds", "host": "h1", "job": "app", "quantile": "0.99"}}
		for t := start; !t.After(end); t = t.Add(step) {
			s.Points = append(s.Points, query.Point{T: t, V: math.NaN()})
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

// TestBackfillLearnsAsFed: two new series of one family and job are read in one group, a query a day of history at
// most, and each takes exactly the models, last training and first sighting a detector fed that history directly has.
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
	if report.Found != 2 || report.NotFound != 0 || report.Err != nil || report.Points != 2*(54*60+1) || report.Queries != 3 || report.Waiting != 0 {
		t.Errorf("report %+v: want both found, 54 hours of points each in 3 queries, none left", report)
	}
	if len(*queries) != 3 || slices.Compact(slices.Clone(*queries))[0] != `{__name__="queue_depth", job="app"}` || len(slices.Compact(slices.Clone(*queries))) != 1 {
		t.Errorf("queries %q: want one group's, in 3 of a day at most", *queries)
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

// TestBackfillNotFound: a series its group's query doesn't find, and one whose history is NaN throughout, learn from
// their pushes alone, counted apart; both are saved at the next checkpoint, so a restart doesn't read them again.
func TestBackfillNotFound(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, _, _ := newBackfill(t, at, nil)
	other := map[string]string{"__name__": "queue_depth", "host": "h9", "job": "web"}
	nan := map[string]string{"__name__": "request_seconds", "host": "h1", "job": "app", "quantile": "0.99"}
	pushAt(l, at, other, nan)
	b.Add(l.TakeNew())
	var a Adopted
	for b.Step(t.Context(), func(ln *Learned) Adopted {
		got := l.Adopt(ln)
		a.Found, a.Empty, a.NotFound = a.Found+got.Found, a.Empty+got.Empty, a.NotFound+got.NotFound
		return got
	}) {
	}
	if a != (Adopted{Empty: 1, NotFound: 1}) {
		t.Errorf("%+v: want one empty, one not found", a)
	}
	for _, s := range []*series{l.d.series[labelKey(other, "queue_depth")], l.d.series[labelKey(nan, "request_seconds")]} {
		if len(s.models) != 0 || !s.dirty {
			t.Errorf("%s: %d models, to save %v: want none, saved", s.key, len(s.models), s.dirty)
		}
	}
	if saved, _ := l.Checkpoint(false, t0); len(saved) != 2 {
		t.Errorf("checkpoint saved %d, want both", len(saved))
	}
}

// TestCheckpointSavesAgain: a series that doesn't train, such as a quantile NaN throughout, is saved again, unchanged,
// 6 hours after its last save, as a start restores only the states saved within the ring: without, a restart two days
// into a run lost it. A series never saved, with nothing to save, isn't; a restored one counts from when the store
// saved it.
func TestCheckpointSavesAgain(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, _, _ := newBackfill(t, at, nil)
	nan := map[string]string{"__name__": "request_seconds", "host": "h1", "job": "app", "quantile": "0.99"}
	pushAt(l, at, nan)
	b.Add(l.TakeNew())
	for b.Step(t.Context(), l.Adopt) {
	}
	pushAt(l, at, map[string]string{"__name__": "queue_depth", "host": "h9", "job": "web"})
	l.TakeNew() // new, not read from history yet: nothing to save
	if saved, _ := l.Checkpoint(false, at); len(saved) != 1 || saved[0].Key != labelKey(nan, "request_seconds") {
		t.Fatalf("first checkpoint saved %d, want the quantile alone", len(saved))
	}
	for _, c := range []struct {
		after time.Duration
		want  int
	}{{5 * time.Hour, 0}, {6 * time.Hour, 1}, {6*time.Hour + 10*time.Minute, 0}, {11 * time.Hour, 0}, {12 * time.Hour, 1}} {
		if saved, _ := l.Checkpoint(false, at.Add(c.after)); len(saved) != c.want {
			t.Errorf("%s after the first: saved %d, want %d", c.after, len(saved), c.want)
		}
	}

	saved, _ := l.Checkpoint(true, at)
	if len(saved) != 2 {
		t.Fatalf("a full checkpoint saved %d, want 2", len(saved))
	}
	saved[0].At, saved[1].At = at.Add(-time.Hour), at.Add(-6*time.Hour)
	d := New(DefaultConfig(), compose(), nil)
	if n := d.Restore(saved, nil, at); n != 2 {
		t.Fatalf("restored %d, want 2", n)
	}
	if again, _ := d.Checkpoint(false, at); len(again) != 1 || again[0].Key != saved[1].Key {
		t.Errorf("after the restore: saved %d, want the one the store saved 6 hours before", len(again))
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

// TestBackfillQueryRate: at QueryRate queries a second, a group's three queries take three times as long as one.
func TestBackfillQueryRate(t *testing.T) {
	at := t0.Add(60 * time.Hour)
	l, b, _, _, c := newBackfill(t, at, nil)
	b.o.QueryRate = 2
	pushAt(l, at, gauge("h1"))
	b.Add(l.TakeNew())
	if takes := b.Takes(); takes != 1500*time.Millisecond {
		t.Errorf("the queue should take %s, want 1.5s", takes)
	}
	b.Step(t.Context(), l.Adopt)
	if took := c.Now().Sub(at); took != 1500*time.Millisecond {
		t.Errorf("took %s on the clock, want 1.5s for 3 queries at 2 a second", took)
	}
}

// TestBackfillChunk: a query reads a day at most, and fewer steps the more series it returns, a step at least.
func TestBackfillChunk(t *testing.T) {
	b := NewBackfill(nil, BackfillOptions{History: 54 * time.Hour, Step: time.Minute})
	for _, c := range []struct {
		series int
		want   time.Duration
	}{{1, 24 * time.Hour}, {347, 24 * time.Hour}, {1000, 500 * time.Minute}, {2_000_000, time.Minute}} {
		if got := b.chunk(c.series); got != c.want {
			t.Errorf("%d series: chunks of %s, want %s", c.series, got, c.want)
		}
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
