package metricml

import (
	"context"
	"fmt"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/metricml/remotewrite"
	"github.com/Scrin/detective/internal/query"
)

// Live runs the models over a metrics store as Detective's loop does: Warm reads history at a start, so the models
// are ready in minutes, then each Evaluate reads the samples since the last and steps the tiers through them. With
// Push set, samples are pushed instead, by remote_write: Take reads a request, Feed gives its samples to the models
// as they come, and StepTo steps the tiers each evaluation; the store is read only by Warm.
type Live struct {
	d         *Detector
	src       Ranger
	selectors []string
	step      time.Duration
	chunk     time.Duration
	tiers     *Tiers
	// read is the newest step read, or the tiers stepped to.
	read time.Time
	push *pusher
	now  func() time.Time
}

// LiveOptions are what a Live reads and how it raises signals.
type LiveOptions struct {
	Selectors []string
	// Step is the scrape interval the series are read at; Chunk, how much history one query reads.
	Step, Chunk time.Duration
	Config      Config
	Mapping     inventory.Mapping
	Types       map[string]string
	Tiers       *Tiers
	// Push takes the samples by remote_write rather than reading the store each evaluation; Now is the clock, for the
	// displays, which with push show the models as they stand.
	Push *PushOptions
	Now  func() time.Time
}

// NewLive returns a Live reading src.
func NewLive(src Ranger, o LiveOptions) (*Live, error) {
	if o.Step <= 0 || o.Chunk < o.Step || len(o.Selectors) == 0 || o.Tiers == nil {
		return nil, fmt.Errorf("metricml: live models need selectors, tiers, a step, and a chunk of at least a step")
	}
	l := &Live{d: New(o.Config, o.Mapping, o.Types), src: src, selectors: o.Selectors, step: o.Step, chunk: o.Chunk, tiers: o.Tiers, now: o.Now}
	if o.Push != nil {
		l.push = newPusher(*o.Push, o.Step, o.Types)
	}
	if l.now == nil {
		l.now = time.Now
	}
	return l, nil
}

// Pushing reports whether the samples are pushed, not read.
func (l *Live) Pushing() bool { return l.push != nil }

// Take reads a remote_write request that came at now into a batch to Feed, and counts what it did with each sample.
// It doesn't touch the models, so it may run while they're read; it's not safe for concurrent use with itself or
// LetGo.
func (l *Live) Take(now time.Time, req remotewrite.Request) ([]query.Series, PushCounts) {
	return l.push.take(now, req)
}

// LetGo returns the _sum and _count halves that waited too long for their other half, as Take does with each
// request, for an evaluation to Feed when no requests come.
func (l *Live) LetGo(now time.Time) ([]query.Series, PushCounts) {
	var c PushCounts
	return merge(l.push.letGo(now, &c)), c
}

// PushSeries is how many pushed series are taken now.
func (l *Live) PushSeries() int {
	if l.push == nil {
		return 0
	}
	return len(l.push.last)
}

// Feed gives a batch from Take to the models.
func (l *Live) Feed(batch []query.Series) {
	if len(batch) > 0 {
		l.d.Ingest(batch)
	}
}

// StepTo steps the tiers to to, a step at a time since the last, on the models as they stand: with push, the
// samples are fed as they come, and the evaluation only raises the signals. After a long pause it steps at most a
// chunk, the newest.
func (l *Live) StepTo(to time.Time) Result {
	var res Result
	end := to.Truncate(l.step)
	if !end.After(l.read) {
		return res
	}
	start := l.read.Add(l.step)
	if l.read.IsZero() || end.Sub(start) > l.chunk {
		start = end.Add(-l.chunk + l.step)
	}
	for t := start; !t.After(end); t = t.Add(l.step) {
		opened, closed := l.tiers.Step(t, l.d.Groups(t, RuleNetdata))
		res.Opened = append(res.Opened, opened...)
		res.Closed = append(res.Closed, closed...)
	}
	l.read = end
	return res
}

// at is the time the displays show the models at: the newest step read, or with push, now.
func (l *Live) at() time.Time {
	if l.push != nil {
		return l.now()
	}
	return l.read
}

// Warm reads from from to to and feeds it to the models, without signals: each series' samples in one go, since
// nothing is grouped until the end. It's meant for a start, before the first Evaluate.
func (l *Live) Warm(ctx context.Context, from, to time.Time) error {
	from, to = from.Truncate(l.step), to.Truncate(l.step)
	o := ReplayOptions{Selectors: l.selectors, From: from, To: to, Step: l.step, Chunk: l.chunk}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for c := range readAhead(ctx, l.src, o) {
		if c.err != nil {
			return c.err
		}
		l.d.feedUntil(l.d.prepare(c.series), forever)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.read = to
	return nil
}

// Result is one evaluation's signals.
type Result struct {
	Opened, Closed []detect.Signal
}

// Evaluate reads the samples after the last read up to to, a step at a time as the replay does, and returns the
// signals that opened and closed. After a long pause it reads at most a chunk, the newest.
func (l *Live) Evaluate(ctx context.Context, to time.Time) (Result, error) {
	b, err := l.Read(ctx, to)
	if err != nil {
		return Result{}, err
	}
	return l.Apply(b), nil
}

// Batch is the samples one evaluation read, to apply.
type Batch struct {
	start, end time.Time
	series     []query.Series
}

// Read reads the samples after the last read up to to. It changes nothing, so it may run while the views are read;
// Apply then takes them in.
func (l *Live) Read(ctx context.Context, to time.Time) (Batch, error) {
	end := to.Truncate(l.step)
	if !end.After(l.read) {
		return Batch{}, nil
	}
	start := l.read.Add(l.step)
	if l.read.IsZero() || end.Sub(start) > l.chunk {
		start = end.Add(-l.chunk + l.step)
	}
	b := Batch{start: start, end: end}
	for _, sel := range l.selectors {
		ss, err := l.src.Range(ctx, sel, start, end, l.step)
		if err != nil {
			return Batch{}, fmt.Errorf("metricml: reading %s: %w", sel, err)
		}
		b.series = append(b.series, ss...)
	}
	return b, nil
}

// Apply feeds a batch to the models a step at a time, and returns the signals that opened and closed.
func (l *Live) Apply(b Batch) Result {
	var res Result
	if b.end.IsZero() {
		return res
	}
	feeds := l.d.prepare(b.series)
	for t := b.start; !t.After(b.end); t = t.Add(l.step) {
		l.d.feedUntil(feeds, t)
		opened, closed := l.tiers.Step(t, l.d.Groups(t, RuleNetdata))
		res.Opened = append(res.Opened, opened...)
		res.Closed = append(res.Closed, closed...)
	}
	l.read = b.end
	return res
}

// Wall returns the LED wall as of the newest step read: its frame, and its layout when version isn't the current
// one.
func (l *Live) Wall(version int) WallView {
	open := []WallSignal{}
	for _, s := range l.tiers.Active() {
		open = append(open, WallSignal{Job: s.Labels["job"], Family: s.Name, Entity: s.Entity.String(), Open: !s.JoinOnly})
	}
	return l.d.Wall(l.at(), version, open)
}

// Overview returns the models at a glance, as of the newest step read: see Detector.Overview.
func (l *Live) Overview() OverviewView { return l.d.Overview(l.at()) }

// SeriesDetail returns the series with key in detail: see Detector.SeriesDetail.
func (l *Live) SeriesDetail(key string) (SeriesDetailView, bool) { return l.d.SeriesDetail(key) }

// Jury returns the jury on the series at pixel in the layout version, or one autopilot picks: see Detector.Jury.
func (l *Live) Jury(version, pixel int) (JuryView, bool) { return l.d.Jury(l.at(), version, pixel) }

// Active returns the signals open now.
func (l *Live) Active() []detect.Signal { return l.tiers.Active() }

// Checkpoint returns what changed since the last checkpoint, or everything when all is set: see
// Detector.Checkpoint.
func (l *Live) Checkpoint(all bool) ([]Saved, []Ended) { return l.d.Checkpoint(all) }

// Restore puts back saved states before the warm start: see Detector.Restore.
func (l *Live) Restore(saved []Saved, ended []Ended, through time.Time) int {
	return l.d.Restore(saved, ended, through)
}

// Through is how far the models have read: what a checkpoint taken now covers.
func (l *Live) Through() time.Time { return l.read }

// Totals counts the series and models, and what they've done.
func (l *Live) Totals() Totals { return l.d.Totals() }

// TierStats counts the signals.
func (l *Live) TierStats() TierStats { return l.tiers.Stats() }
