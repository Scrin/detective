package metricml

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/inventory"
)

// Backfill: a series new to the models, made on its first pushed sample with nothing restored for it, has its history
// read from the metrics store once, so it needn't learn for days before its models are sure. Queued series are read
// in groups, those one query reads together (the same metric family, job and instance), one query at a time, at most
// Rate points and QueryRate queries a second, so a million new series are a steady trickle to the store rather than a
// burst. A group's history is fed to a scratch detector aside, never to the live models, as the live series take their
// pushes meanwhile; each queued series then takes what its history taught (Live.Adopt), and is saved, so a restart
// restores it rather than reading it again.

// NewSeries is a series the models made on its first pushed sample, with nothing restored for it: one to backfill.
// Query reads its history, and every series' of its group.
type NewSeries struct {
	Key   string
	Query string
}

// BackfillOptions are how history is read and learned from: History of it, at Step, at most Rate points and QueryRate
// queries a second (0 is no limit); the models' Config, Mapping and Types, as the live models have them; Clock paces
// the reads; Observe is told of each group read.
type BackfillOptions struct {
	History   time.Duration
	Rate      float64
	QueryRate float64
	Step      time.Duration
	Config    Config
	Mapping   inventory.Mapping
	Types     map[string]string
	Clock     clock.Clock
	Observe   func(BackfillReport)
	// Trace, when set, starts a span for a group's read, and ends it with the read's error.
	Trace func(ctx context.Context, query string) (context.Context, func(error))
}

// BackfillReport is one group's read: its query and series, what they took (Adopted), the queries made and points
// read, how long it took, and the error that stopped it, if one did; then its series wait to be read again. Waiting,
// OldestWaitingFor and Remaining are the queue after it, Remaining as Takes says.
type BackfillReport struct {
	Query                  string
	Series                 int
	Found, Empty, NotFound int
	Queries, Points        int
	Took                   time.Duration
	Err                    error
	Retry                  time.Time
	Waiting                int
	OldestWaitingFor       time.Duration
	Remaining              time.Duration
}

// Backfill reads the history of series new to the models.
type Backfill struct {
	src Ranger
	o   BackfillOptions
	// mu guards the queue: the groups waiting, oldest first, and each by its query.
	mu      sync.Mutex
	queue   []*backfillGroup
	byQuery map[string]*backfillGroup
	waiting int
	added   chan struct{}
}

type backfillGroup struct {
	query  string
	keys   map[string]bool
	queued time.Time
	// tries counts the reads that failed; due is when the next may start.
	tries int
	due   time.Time
}

// backfillSpan is the most history one query reads, a day, as the query layer reads at most that in one request; and
// backfillPoints the most points, so a large group's history comes in slices that keep the response, and memory, small.
const (
	backfillSpan   = 24 * time.Hour
	backfillPoints = 500_000
)

// chunk is how much history one query reads when it returns series series: as much as backfillPoints allows, at
// least a step and at most backfillSpan.
func (b *Backfill) chunk(series int) time.Duration {
	steps := backfillPoints / max(series, 1)
	return min(time.Duration(max(steps, 1))*b.o.Step, backfillSpan)
}

// takes is how long reading a group of series series should take at the pace set.
func (b *Backfill) takes(series int) time.Duration {
	steps := int(b.o.History/b.o.Step) + 1
	per := max(int(b.chunk(series)/b.o.Step), 1)
	var secs float64
	if b.o.Rate > 0 {
		secs = float64(series*steps) / b.o.Rate
	}
	if b.o.QueryRate > 0 {
		secs = max(secs, float64((steps+per-1)/per)/b.o.QueryRate)
	}
	return time.Duration(secs * float64(time.Second))
}

// Takes is how long reading the series waiting should take at the pace set, for a group of each at least.
func (b *Backfill) Takes() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	var d time.Duration
	for _, g := range b.queue {
		d += b.takes(len(g.keys))
	}
	return d
}

// NewBackfill returns a Backfill reading src.
func NewBackfill(src Ranger, o BackfillOptions) *Backfill {
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	return &Backfill{src: src, o: o, byQuery: map[string]*backfillGroup{}, added: make(chan struct{}, 1)}
}

// Add queues series to backfill; a series' group already waiting takes it in.
func (b *Backfill) Add(ns []NewSeries) {
	if len(ns) == 0 {
		return
	}
	now := b.o.Clock.Now()
	b.mu.Lock()
	for _, n := range ns {
		g := b.byQuery[n.Query]
		if g == nil {
			g = &backfillGroup{query: n.Query, keys: map[string]bool{}, queued: now, due: now}
			b.byQuery[n.Query] = g
			b.queue = append(b.queue, g)
		}
		if !g.keys[n.Key] {
			g.keys[n.Key] = true
			b.waiting++
		}
	}
	b.mu.Unlock()
	select {
	case b.added <- struct{}{}:
	default:
	}
}

// Waiting returns how many series wait, and since when the one that has waited longest has.
func (b *Backfill) Waiting() (int, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var oldest time.Time
	for _, g := range b.queue {
		if oldest.IsZero() || g.queued.Before(oldest) {
			oldest = g.queued
		}
	}
	return b.waiting, oldest
}

// Run backfills until ctx is done, each group in turn as it's due; adopt has the live models take what a group's
// history taught, under their lock, and says what they took.
func (b *Backfill) Run(ctx context.Context, adopt func(*Learned) Adopted) {
	for ctx.Err() == nil {
		if b.Step(ctx, adopt) {
			continue
		}
		wait := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-b.added:
		case <-wait.C:
		}
		wait.Stop()
	}
}

// Step reads the oldest group that's due, learns from its history and has adopt take it, at the pace set; it reports
// whether there was one.
func (b *Backfill) Step(ctx context.Context, adopt func(*Learned) Adopted) bool {
	now := b.o.Clock.Now()
	b.mu.Lock()
	i := slices.IndexFunc(b.queue, func(g *backfillGroup) bool { return !g.due.After(now) })
	if i < 0 {
		b.mu.Unlock()
		return false
	}
	g := b.queue[i]
	b.queue = slices.Delete(b.queue, i, i+1)
	delete(b.byQuery, g.query)
	keys := make([]string, 0, len(g.keys))
	for k := range g.keys {
		keys = append(keys, k)
	}
	b.mu.Unlock()
	slices.Sort(keys)

	started := b.o.Clock.Now()
	lctx, end := ctx, func(error) {}
	if b.o.Trace != nil {
		lctx, end = b.o.Trace(ctx, g.query)
	}
	ln, err := b.learn(lctx, g.query, keys)
	end(err)
	r := BackfillReport{Query: g.query, Series: len(keys), Err: err}
	if ln != nil {
		r.Queries, r.Points = ln.Queries, ln.Points
	}
	switch {
	case err != nil && ctx.Err() != nil:
		b.requeue(g, time.Time{})
		return false
	case err != nil:
		// Waits to be read again, longer after each failure: a minute, two, four, up to half an hour.
		g.tries++
		r.Retry = b.o.Clock.Now().Add(min(time.Minute<<min(g.tries-1, 5), 30*time.Minute))
		b.requeue(g, r.Retry)
	default:
		a := adopt(ln)
		r.Found, r.Empty, r.NotFound = a.Found, a.Empty, a.NotFound
		b.mu.Lock()
		b.waiting -= len(keys)
		b.mu.Unlock()
	}
	r.Took = b.o.Clock.Now().Sub(started)
	r.Waiting, r.OldestWaitingFor = b.waitingNow()
	r.Remaining = b.Takes()
	if b.o.Observe != nil {
		b.o.Observe(r)
	}
	return true
}

// waitingNow is Waiting as a count and an age.
func (b *Backfill) waitingNow() (int, time.Duration) {
	n, oldest := b.Waiting()
	if oldest.IsZero() {
		return n, 0
	}
	return n, b.o.Clock.Now().Sub(oldest)
}

// requeue puts a group back at the front, due at due, with whatever joined it meanwhile.
func (b *Backfill) requeue(g *backfillGroup, due time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g.due = due
	if joined := b.byQuery[g.query]; joined != nil {
		for k := range joined.keys {
			if g.keys[k] {
				b.waiting--
			}
			g.keys[k] = true
		}
		b.queue = slices.DeleteFunc(b.queue, func(x *backfillGroup) bool { return x == joined })
	}
	b.byQuery[g.query] = g
	b.queue = append([]*backfillGroup{g}, b.queue...)
}

// Learned is what a group's history taught a scratch detector, for the queued series to take: the series by key,
// and the queries made and points read.
type Learned struct {
	keys            []string
	d               *Detector
	Queries, Points int
}

// learn reads query's history, History up to now, oldest first, a chunk a query, into a scratch detector, each query
// taking at least as long as its points at Rate and one query at QueryRate. A chunk is sized by the series the last
// query returned, at first by the series queued (a mean's two halves each).
func (b *Backfill) learn(ctx context.Context, query string, keys []string) (*Learned, error) {
	d := New(b.o.Config, b.o.Mapping, b.o.Types)
	ln := &Learned{keys: keys, d: d}
	series := len(keys)
	if strings.Contains(query, "=~") {
		series *= 2
	}
	end := b.o.Clock.Now().Truncate(b.o.Step)
	for from := end.Add(-b.o.History); !from.After(end); {
		to := from.Add(b.chunk(series) - b.o.Step)
		if to.After(end) {
			to = end
		}
		started := b.o.Clock.Now()
		ss, err := b.src.Range(ctx, query, from, to, b.o.Step)
		ln.Queries++
		if err != nil {
			return ln, fmt.Errorf("metricml: backfilling %s: %w", query, err)
		}
		n := 0
		for _, s := range ss {
			n += len(s.Points)
		}
		ln.Points += n
		series = max(series, len(ss))
		d.feedUntil(d.prepare(ss), forever)
		var pace time.Duration
		if b.o.Rate > 0 {
			pace = time.Duration(float64(n) / b.o.Rate * float64(time.Second))
		}
		if b.o.QueryRate > 0 {
			pace = max(pace, time.Duration(float64(time.Second)/b.o.QueryRate))
		}
		if err := b.o.Clock.Sleep(ctx, pace-b.o.Clock.Now().Sub(started)); err != nil {
			return ln, err
		}
		from = to.Add(b.o.Step)
	}
	return ln, nil
}

// TakeNew returns the series made on their first pushed sample since the last call, with nothing restored for them,
// for Backfill.Add. Only a Live with Backfill set records them.
func (l *Live) TakeNew() []NewSeries {
	if len(l.d.made) == 0 {
		return nil
	}
	out := make([]NewSeries, len(l.d.made))
	for i, s := range l.d.made {
		out[i] = NewSeries{Key: s.key, Query: s.historyQuery()}
	}
	l.d.made = nil
	return out
}

// Adopted counts what a group's series took from its history: Found learned from it; Empty were in it with nothing the
// models can use, such as a summary's quantile that is NaN or a mean whose count didn't rise; NotFound weren't in it,
// or have gone. Those that weren't found or were empty learn from their pushes alone.
type Adopted struct {
	Found, Empty, NotFound int
}

// Adopt has each of ln's series take what its history taught it. Each is saved at the next checkpoint, whatever it
// took, so a restart restores it rather than reading its history again.
func (l *Live) Adopt(ln *Learned) Adopted {
	var a Adopted
	for _, k := range ln.keys {
		s, h := l.d.series[k], ln.d.series[k]
		switch {
		case s == nil:
			a.NotFound++
		case h == nil:
			s.dirty = true
			a.NotFound++
		case len(h.models) == 0 && h.win.len() == 0:
			s.dirty = true
			a.Empty++
		default:
			s.adopt(h, &l.d.cfg)
			a.Found++
		}
	}
	return a
}

// historyQuery is the selector reading the series' history from the metrics store, and its group's: its family (a
// mean's _sum and _count), and its job and instance where it has them.
func (s *series) historyQuery() string {
	ms := []string{`__name__=` + strconv.Quote(s.family)}
	if s.kind == KindMean {
		ms[0] = `__name__=~` + strconv.Quote(regexp.QuoteMeta(s.family)+"_sum|"+regexp.QuoteMeta(s.family)+"_count")
	}
	for _, name := range []string{"job", "instance"} {
		if v := s.labels.get(name); v != "" {
			ms = append(ms, name+"="+strconv.Quote(v))
		}
	}
	return "{" + strings.Join(ms, ", ") + "}"
}

// adopt has s take what its history, h, taught: h's type, when history typed it otherwise (s then starts its run and
// window again, as its values change); h's models, merged with any s trained from its pushes, the newest cfg.Models
// kept; the spans h was anomalous in before s's first pushed sample, left out of training and saved; h's window values
// from before s's own; and when h was first seen, so s counts as established as long as its history shows.
func (s *series) adopt(h *series, cfg *Config) {
	pushedFrom := s.first
	if h.kind != s.kind {
		s.kind, s.retyped, s.reverted, s.negative = h.kind, h.retyped, h.reverted, h.negative
		s.recent, s.havePrev, s.models = s.recent[:0], false, nil
		s.win.reset()
	}
	merged := append(slices.Clone(h.models), s.models...)
	slices.SortStableFunc(merged, func(a, b Model) int { return cmp.Compare(a.to, b.to) })
	s.models = s.models[:0]
	for _, m := range merged[max(0, len(merged)-cfg.Models):] {
		s.keep(m, cfg.Models)
	}
	s.lastTrain = max(s.lastTrain, h.lastTrain)
	s.nextTry = 0
	var older []interval
	for _, iv := range h.ended {
		if pushedFrom == 0 || iv.to < pushedFrom {
			older = append(older, iv)
		}
	}
	s.intervals = slices.Concat(older, s.intervals)
	s.ended = slices.Concat(older, s.ended)
	s.win.prepend(&h.win, cfg.TrainWindow)
	if h.first != 0 && (s.first == 0 || h.first < s.first) {
		s.first = h.first
	}
	if s.step == 0 {
		s.step = h.step
	}
	s.dirty = true
}

// prepend puts older's values from before w's oldest in front of w's own, keeping a training window, span, back from
// the newest.
func (w *window) prepend(older *window, span time.Duration) {
	type value struct {
		t time.Time
		x float64
	}
	var vs []value
	cut := w.oldest()
	for t, x := range older.all() {
		if w.used == 0 || t.Before(cut) {
			vs = append(vs, value{t, x})
		}
	}
	for t, x := range w.all() {
		vs = append(vs, value{t, x})
	}
	w.reset()
	for _, v := range vs {
		w.push(v.t, v.x, v.t.Add(-span))
	}
}
