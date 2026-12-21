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

// Live runs the models as Detective's loop does, on the samples pushed to it by remote_write: Take reads a request,
// Feed gives its samples to the models as they come, and StepTo steps the tiers each evaluation. It reads no metrics
// store: a start restores what an earlier run saved (Restore, Resume).
type Live struct {
	d     *Detector
	step  time.Duration
	tiers *Tiers
	// read is the newest step the tiers stepped to.
	read time.Time
	push *pusher
	now  func() time.Time
	// forgetAfter is how long a series may send nothing before it's let go, 0 for never; swept, when StepTo last
	// looked; maxSeries, the most series the models hold, as the push takes, 0 for no cap.
	forgetAfter time.Duration
	swept       time.Time
	maxSeries   int
}

// LiveOptions are how a Live takes its samples and raises signals.
type LiveOptions struct {
	// Step is the evaluation step: the tiers step by it, and pushed samples are put on it.
	Step    time.Duration
	Config  Config
	Mapping inventory.Mapping
	Types   map[string]string
	Tiers   *Tiers
	Push    PushOptions
	// Now is the clock the displays show the models at.
	Now func() time.Time
	// Backfill records the series made on their first pushed sample, for TakeNew.
	Backfill bool
	// ForgetAfter is how long a series may send nothing, while its source sends, before its models are let go
	// (Detector.Forget); 0 keeps every series.
	ForgetAfter time.Duration
	// OnSeries, when set, is told the labels of each series the models make or restore, under their lock: for the
	// redactor to learn the masked labels' values, say. It must be quick.
	OnSeries func(labels map[string]string)
}

// catchUp is the most an evaluation steps the tiers through after a pause: the newest of it.
const catchUp = 6 * time.Hour

// NewLive returns a Live.
func NewLive(o LiveOptions) (*Live, error) {
	if o.Step <= 0 || o.Tiers == nil {
		return nil, fmt.Errorf("metricml: live models need tiers and a step")
	}
	l := &Live{
		d: New(o.Config, o.Mapping, o.Types), step: o.Step, tiers: o.Tiers, push: newPusher(o.Push, o.Step, o.Types), now: o.Now,
		forgetAfter: o.ForgetAfter, maxSeries: o.Push.MaxSeries,
	}
	if l.now == nil {
		l.now = time.Now
	}
	l.d.recordNew = o.Backfill
	l.d.clusterLabel = o.Push.ClusterLabel
	l.d.onSeries = o.OnSeries
	return l, nil
}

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

// Elected returns each HA cluster's replica the pushes are taken from, by cluster, to save for the next start
// (RestoreElected). It's not safe for concurrent use with Take.
func (l *Live) Elected() map[string]string { return l.push.electedReplicas() }

// RestoreElected puts back the replicas an earlier run took pushes from, by cluster, before the first push. The
// replicas of an HA pair scrape at moments of their own, so taking the other after a restart would shift every series
// of the cluster that depends on when it's read, such as an uptime or a counter's rate, all at once. A restored
// replica keeps its cluster if it pushes within the failover of the cluster's first push; otherwise the other takes
// over, as from a replica gone silent.
func (l *Live) RestoreElected(replicas map[string]string) { l.push.restoreElected(replicas) }

// PushSeries is how many pushed series are taken now.
func (l *Live) PushSeries() int { return l.push.taken }

// Feed gives a batch from Take to the models.
func (l *Live) Feed(batch []query.Series) {
	if len(batch) > 0 {
		l.d.Ingest(batch)
	}
}

// StepTo steps the tiers to to, a step at a time since the last, on the models as they stand: the samples are fed as
// they come, and the evaluation only raises the signals. The first steps only to; after a long pause it steps at
// most catchUp, the newest. Every forgetEvery, it lets go of the series silent for ForgetAfter while their source
// sent; and each time, of the series quiet longest when the models hold more than the push's MaxSeries.
func (l *Live) StepTo(to time.Time) Result {
	var res Result
	if l.forgetAfter > 0 && to.Sub(l.swept) >= forgetEvery {
		l.swept = to
		res.Forgotten = l.d.Forget(l.forgetAfter)
	}
	res.Evicted = l.d.MakeRoom(l.maxSeries)
	end := to.Truncate(l.step)
	if !end.After(l.read) {
		return res
	}
	start := l.read.Add(l.step)
	switch {
	case l.read.IsZero():
		start = end
	case end.Sub(start) > catchUp:
		start = end.Add(-catchUp + l.step)
	}
	for t := start; !t.After(end); t = t.Add(l.step) {
		opened, closed, held := l.tiers.Step(t, l.d.Groups(t, RuleNetdata))
		res.Opened = append(res.Opened, opened...)
		res.Closed = append(res.Closed, closed...)
		res.Held = append(res.Held, held...)
	}
	l.read = end
	return res
}

// historyChunk is the most one of FeedHistory's queries reads.
const historyChunk = 6 * time.Hour

// FeedHistory reads the series selectors pick from src, from from to to, and feeds them to the models as if they
// had been pushed then, without signals; the tiers then step from to. It's for the scenarios and tests, which have a
// synthetic metrics store but no Prometheus to push from.
func (l *Live) FeedHistory(ctx context.Context, src Ranger, selectors []string, from, to time.Time) error {
	from, to = from.Truncate(l.step), to.Truncate(l.step)
	o := ReplayOptions{Selectors: selectors, From: from, To: to, Step: l.step, Chunk: historyChunk}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for c := range readAhead(ctx, src, o) {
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

// FeedTo reads the samples selectors pick from src after the tiers' last step up to to, and feeds them a step at a
// time, stepping the tiers after each, as pushes a step apart and an evaluation each step would. It's for the
// scenarios and tests; after a long pause it reads at most catchUp, the newest.
func (l *Live) FeedTo(ctx context.Context, src Ranger, selectors []string, to time.Time) (Result, error) {
	var res Result
	end := to.Truncate(l.step)
	if !end.After(l.read) {
		return res, nil
	}
	start := l.read.Add(l.step)
	if l.read.IsZero() || end.Sub(start) > catchUp {
		start = end.Add(-catchUp + l.step)
	}
	var batch []query.Series
	for _, sel := range selectors {
		ss, err := src.Range(ctx, sel, start, end, l.step)
		if err != nil {
			return res, fmt.Errorf("metricml: reading %s: %w", sel, err)
		}
		batch = append(batch, ss...)
	}
	feeds := l.d.prepare(batch)
	for t := start; !t.After(end); t = t.Add(l.step) {
		l.d.feedUntil(feeds, t)
		opened, closed, held := l.tiers.Step(t, l.d.Groups(t, RuleNetdata))
		res.Opened = append(res.Opened, opened...)
		res.Closed = append(res.Closed, closed...)
		res.Held = append(res.Held, held...)
	}
	l.read = end
	return res, nil
}

// Result is one evaluation's signals, and how many series it let go.
type Result struct {
	Opened, Closed []detect.Signal
	// Held are the signals that met the open tier's conditions and weren't promoted, and why.
	Held []Hold
	// Forgotten are the series let go after sending nothing for ForgetAfter; Evicted, those let go for room under
	// MaxSeries.
	Forgotten, Evicted int
}

// Wall returns display's LED wall now: its frame, and its layout when version isn't the current one. Its signals are
// those of the groups it shows, each with its group.
func (l *Live) Wall(display Display, version int) WallView {
	open := []WallSignal{}
	shows := display.shows()
	for _, s := range l.tiers.Active() {
		g := display.groupOf(func(name string) string { return s.Labels[name] })
		if shows(g) {
			open = append(open, WallSignal{Group: g, Job: s.Labels["job"], Family: s.Name, Entity: s.Entity.String(), Open: !s.JoinOnly})
		}
	}
	return l.d.Wall(l.now(), display, version, open)
}

// Overview returns the models at a glance, now: see Detector.Overview.
func (l *Live) Overview() OverviewView { return l.d.Overview(l.now()) }

// SeriesDetail returns the series with key in detail: see Detector.SeriesDetail.
func (l *Live) SeriesDetail(key string) (SeriesDetailView, bool) { return l.d.SeriesDetail(key) }

// Pixel returns the series at one of the wall's pixels: see Detector.Pixel.
func (l *Live) Pixel(display Display, version, pixel int) (PixelView, bool) {
	return l.d.Pixel(display, version, pixel)
}

// Jury returns the jury on the series pinned, or one autopilot picks: see Detector.Jury.
func (l *Live) Jury(display Display, pin Pin) (JuryView, bool) {
	return l.d.Jury(l.now(), display, pin)
}

// TierState returns where the tiers' daily cap stands, to save: see Tiers.State.
func (l *Live) TierState() TierState { return l.tiers.State() }

// RestoreTiers puts back where an earlier run's cap stood, before the first step: see Tiers.Restore.
func (l *Live) RestoreTiers(s TierState, now time.Time) { l.tiers.Restore(s, now) }

// Active returns the signals open now.
func (l *Live) Active() []detect.Signal { return l.tiers.Active() }

// Checkpoint returns what changed since the last checkpoint, or everything when all is set, and what's been saved
// unchanged for long, to save at now: see Detector.Checkpoint.
func (l *Live) Checkpoint(all bool, now time.Time) ([]Saved, []Ended) {
	return l.d.Checkpoint(all, now)
}

// Restore puts back saved states before anything is fed: see Detector.Restore.
func (l *Live) Restore(saved []Saved, ended []Ended, through time.Time) int {
	return l.d.Restore(saved, ended, through)
}

// Forgotten returns the keys of the series let go since the last call, to delete: see Detector.Forgotten.
func (l *Live) Forgotten() []string { return l.d.Forgotten() }

// Positions returns where every series stands, to save at a stop: see Detector.Positions.
func (l *Live) Positions() []Position { return l.d.Positions() }

// Resume puts back where the series stood at the stop that saved ps, after Restore: see Detector.Resume.
func (l *Live) Resume(ps []Position) int { return l.d.Resume(ps) }

// Through is how far the tiers have stepped: what a checkpoint taken now covers.
func (l *Live) Through() time.Time { return l.read }

// Totals counts the series and models, and what they've done.
func (l *Live) Totals() Totals { return l.d.Totals() }

// TierStats counts the signals.
func (l *Live) TierStats() TierStats { return l.tiers.Stats() }
