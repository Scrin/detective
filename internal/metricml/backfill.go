package metricml

import (
	"cmp"
	"context"
	"fmt"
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
// in groups, those one query reads together (the same metric family, job and instance), one query at a time and at
// most Rate points a second, so a million new series are a steady trickle to the store rather than a burst. A group's
// history is fed to a scratch detector aside, never to the live models, as the live series take their pushes
// meanwhile; each queued series then takes what its history taught (Live.Adopt).

// NewSeries is a series the models made on its first pushed sample, with nothing restored for it: one to backfill.
// Query reads its history, and every series' of its group.
type NewSeries struct {
	Key   string
	Query string
}

// BackfillOptions are how history is read and learned from: History of it, at Step, at most Rate points a second; the
// models' Config, Mapping and Types, as the live models have them; Clock paces the reads; Observe is told of each
// group read.
type BackfillOptions struct {
	History time.Duration
	Rate    float64
	Step    time.Duration
	Config  Config
	Mapping inventory.Mapping
	Types   map[string]string
	Clock   clock.Clock
	Observe func(BackfillReport)
	// Trace, when set, starts a span for a group's read, and ends it with the read's error.
	Trace func(ctx context.Context, query string) (context.Context, func(error))
}

// BackfillReport is one group's read: its query and series, how many were found in the store and how many weren't,
// the points read, how long it took, and the error that stopped it, if one did; then its series wait to be read again.
type BackfillReport struct {
	Query            string
	Series           int
	Found, NotFound  int
	Points           int
	Took             time.Duration
	Err              error
	Retry            time.Time
	Waiting          int
	OldestWaitingFor time.Duration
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

// backfillChunk is the most history one query reads.
const backfillChunk = 6 * time.Hour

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
// history taught, under their lock, and says how many were found and how many weren't.
func (b *Backfill) Run(ctx context.Context, adopt func(*Learned) (found, notFound int)) {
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
func (b *Backfill) Step(ctx context.Context, adopt func(*Learned) (found, notFound int)) bool {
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
		r.Points = ln.Points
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
		r.Found, r.NotFound = adopt(ln)
		b.mu.Lock()
		b.waiting -= len(keys)
		b.mu.Unlock()
	}
	r.Took = b.o.Clock.Now().Sub(started)
	r.Waiting, r.OldestWaitingFor = b.waitingNow()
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
// and the points read.
type Learned struct {
	keys   []string
	d      *Detector
	Points int
}

// learn reads query's history, History up to now, a chunk at a time at the pace set, into a scratch detector.
func (b *Backfill) learn(ctx context.Context, query string, keys []string) (*Learned, error) {
	d := New(b.o.Config, b.o.Mapping, b.o.Types)
	ln := &Learned{keys: keys, d: d}
	end := b.o.Clock.Now().Truncate(b.o.Step)
	for from := end.Add(-b.o.History); !from.After(end); from = from.Add(backfillChunk) {
		to := from.Add(backfillChunk - b.o.Step)
		if to.After(end) {
			to = end
		}
		started := b.o.Clock.Now()
		ss, err := b.src.Range(ctx, query, from, to, b.o.Step)
		if err != nil {
			return ln, fmt.Errorf("metricml: backfilling %s: %w", query, err)
		}
		n := 0
		for _, s := range ss {
			n += len(s.Points)
		}
		ln.Points += n
		d.feedUntil(d.prepare(ss), forever)
		if b.o.Rate > 0 {
			pace := time.Duration(float64(n) / b.o.Rate * float64(time.Second))
			if err := b.o.Clock.Sleep(ctx, pace-b.o.Clock.Now().Sub(started)); err != nil {
				return ln, err
			}
		}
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

// Adopt has each of ln's series take what its history taught it; it returns how many were found in the history, and
// how many weren't, which learn from their pushes alone.
func (l *Live) Adopt(ln *Learned) (found, notFound int) {
	for _, k := range ln.keys {
		s, h := l.d.series[k], ln.d.series[k]
		if s == nil || h == nil || (len(h.models) == 0 && h.win.len() == 0) {
			notFound++
			continue
		}
		s.adopt(h, &l.d.cfg)
		found++
	}
	return found, notFound
}

// historyQuery is the selector reading the series' history from the metrics store, and its group's: its family (a
// mean's _sum and _count), and its job and instance where it has them.
func (s *series) historyQuery() string {
	ms := []string{`__name__=` + strconv.Quote(s.family)}
	if s.kind == KindMean {
		ms[0] = `__name__=~` + strconv.Quote(s.family+"_sum|"+s.family+"_count")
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
