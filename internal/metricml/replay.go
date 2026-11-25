package metricml

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// Ranger reads range queries: the query layer over a metrics store, or a synthetic stack in tests. Its series must
// carry their metric names as __name__ (the query layer's KeepName): a series without one isn't modelled.
type Ranger interface {
	Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error)
}

// ReplayOptions is a replay of history through the models.
type ReplayOptions struct {
	// Selectors pick the series, such as {job="docker-stats"}; read from From to To at Step, Chunk at a time.
	Selectors []string
	From, To  time.Time
	Step      time.Duration
	Chunk     time.Duration
	// Warmup is left out of the stats and signals: the models need about two days to fill their rings.
	Warmup  time.Duration
	Config  Config
	Rollups []RollupConfig
	Mapping inventory.Mapping
	Types   map[string]string
	// Progress, when set, is told each time a chunk is done.
	Progress func(done time.Time, totals Totals)
}

// ReplayReport is what a replay found.
type ReplayReport struct {
	From      time.Time      `json:"from"`
	To        time.Time      `json:"to"`
	CountFrom time.Time      `json:"count_from"`
	Step      time.Duration  `json:"step"`
	Selectors []string       `json:"selectors"`
	Totals    Totals         `json:"totals"`
	Series    []SeriesReport `json:"series"`
	// Signals are those each rollup opened from CountFrom on, in the order of the options' Rollups; TrimmedSignals, the
	// same rollups' over the trimmed rule's states.
	Signals        [][]detect.Signal `json:"signals"`
	TrimmedSignals [][]detect.Signal `json:"trimmed_signals"`
}

// Replay feeds history through a detector, a step at a time, as the live loop would, and steps each rollup on the
// same models under each rule, so their thresholds and the rules can be compared on one run.
func Replay(ctx context.Context, src Ranger, o ReplayOptions) (*ReplayReport, error) {
	if o.Step <= 0 || o.Chunk < o.Step || !o.From.Before(o.To) || len(o.Selectors) == 0 || len(o.Rollups) == 0 {
		return nil, fmt.Errorf("metricml: a replay needs selectors, rollups, a step, a chunk of at least a step, and from before to")
	}
	d := New(o.Config, o.Mapping, o.Types)
	countFrom := o.From.Add(o.Warmup)
	d.CountFrom(countFrom)
	rep := &ReplayReport{
		From: o.From, To: o.To, CountFrom: countFrom, Step: o.Step, Selectors: o.Selectors,
		Signals: make([][]detect.Signal, len(o.Rollups)), TrimmedSignals: make([][]detect.Signal, len(o.Rollups)),
	}
	type stepper struct {
		rule    Rule
		rollups []*Rollup
		out     [][]detect.Signal
	}
	steppers := []stepper{{rule: RuleNetdata, out: rep.Signals}}
	if o.Config.Trimmed {
		steppers = append(steppers, stepper{rule: RuleTrimmed, out: rep.TrimmedSignals})
	}
	rules := make([]Rule, len(steppers))
	for i := range steppers {
		rules[i] = steppers[i].rule
		for _, rc := range o.Rollups {
			steppers[i].rollups = append(steppers[i].rollups, NewRollup(rc))
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for c := range readAhead(ctx, src, o) {
		if c.err != nil {
			return nil, c.err
		}
		feeds := d.prepare(c.series)
		for t := c.start; !t.After(c.end); t = t.Add(o.Step) {
			d.feedUntil(feeds, t)
			byRule := d.groupsUnder(t, rules...)
			for k, st := range steppers {
				for i, r := range st.rollups {
					opened, closed := r.Step(t, byRule[k])
					if !t.Before(countFrom) {
						st.out[i] = append(st.out[i], opened...)
					}
					for _, cl := range closed {
						for j := range st.out[i] {
							if s := &st.out[i][j]; s.ID == cl.ID && s.Start.Equal(cl.Start) && s.End.IsZero() {
								s.End, s.Score, s.Value = cl.End, cl.Score, cl.Value
							}
						}
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if o.Progress != nil {
			o.Progress(c.end, d.Totals())
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rep.Totals, rep.Series = d.Totals(), d.Series()
	return rep, nil
}

// chunk is one chunk of history: every selector's series from start to end, or why they couldn't be read.
type chunk struct {
	start, end time.Time
	series     []query.Series
	err        error
}

// sliceBudget is how many points one slice of history may hold, all its series together. The warm start and a replay
// read history a slice at a time, every series' stretch of it, and read the next while they feed one, so they hold
// two at most: about 64 MB of points each, whatever the number of series. With few series a slice is the chunk; with
// many, fewer hours. The first slice is an hour at most, to count the series.
const sliceBudget = 2_000_000

// firstSlice is the longest the first slice may be, before the series are counted.
const firstSlice = time.Hour

// readAhead reads the slices in order, one ahead of the one being fed, so reading overlaps the models' work, sizing
// each after its predecessor's points (nextSlice). It stops after an error, or when ctx is done.
func readAhead(ctx context.Context, src Ranger, o ReplayOptions) <-chan chunk {
	out := make(chan chunk) // unbuffered: the slice read waits for the one before it to be fed, no further ahead
	go func() {
		defer close(out)
		maxSteps := max(int(o.Chunk/o.Step), 1)
		steps := min(max(int(firstSlice/o.Step), 1), maxSteps)
		for start := o.From; !start.After(o.To); {
			c := chunk{start: start, end: start.Add(time.Duration(steps-1) * o.Step)}
			if c.end.After(o.To) {
				c.end = o.To
			}
			for _, sel := range o.Selectors {
				ss, err := src.Range(ctx, sel, c.start, c.end, o.Step)
				if err != nil {
					c.err = fmt.Errorf("metricml: reading %s from %s: %w", sel, start.UTC().Format(time.RFC3339), err)
					break
				}
				c.series = append(c.series, ss...)
			}
			select {
			case out <- c:
			case <-ctx.Done():
				return
			}
			if c.err != nil {
				return
			}
			start = c.end.Add(o.Step)
			steps = nextSlice(c, o.Step, maxSteps)
		}
	}()
	return out
}

// nextSlice is how many steps the slice after c may take: sliceBudget points at the rate c had them, at most
// maxSteps, at least one.
func nextSlice(c chunk, step time.Duration, maxSteps int) int {
	points := 0
	for _, s := range c.series {
		points += len(s.Points)
	}
	if points == 0 {
		return maxSteps
	}
	perStep := max(points/(int(c.end.Sub(c.start)/step)+1), 1)
	return min(max(sliceBudget/perStep, 1), maxSteps)
}

// Event is something known to have happened, such as a finding people labelled or an alert, to see whether the
// models' signals line up with it.
type Event struct {
	At time.Time `json:"at"`
	// Scope is the entity scope's value, such as the host, that it happened on.
	Scope string `json:"scope"`
	// Kind is finding or alert; Name, the finding's short ID or the alert's name; Label, the feedback a finding got;
	// Detail, its title.
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Label  string `json:"label,omitempty"`
	Detail string `json:"detail"`
}

// Match is an event and the signals on its scope around it.
type Match struct {
	Event   Event           `json:"event"`
	Signals []detect.Signal `json:"signals"`
}

// MatchEvents finds, for each event, the signals on its scope that were open within window of it.
func MatchEvents(events []Event, signals []detect.Signal, window time.Duration) []Match {
	out := make([]Match, 0, len(events))
	for _, e := range events {
		m := Match{Event: e}
		for _, s := range signals {
			if s.Entity.Scope.Value != e.Scope || s.Start.After(e.At.Add(window)) {
				continue
			}
			if s.End.IsZero() || !s.End.Before(e.At.Add(-window)) {
				m.Signals = append(m.Signals, s)
			}
		}
		out = append(out, m)
	}
	slices.SortStableFunc(out, func(a, b Match) int { return a.Event.At.Compare(b.Event.At) })
	return out
}
