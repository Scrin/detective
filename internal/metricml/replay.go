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

// Ranger reads range queries: the query layer over a metrics store, or a synthetic stack in tests.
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
	// Signals are those each rollup opened from CountFrom on, in the order of the options' Rollups; P99Signals, the
	// same rollups' over the percentile rule's states.
	Signals    [][]detect.Signal `json:"signals"`
	P99Signals [][]detect.Signal `json:"p99_signals"`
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
		Signals: make([][]detect.Signal, len(o.Rollups)), P99Signals: make([][]detect.Signal, len(o.Rollups)),
	}
	type stepper struct {
		rule    Rule
		rollups []*Rollup
		out     [][]detect.Signal
	}
	steppers := []stepper{{rule: RuleNetdata, out: rep.Signals}, {rule: RuleP99, out: rep.P99Signals}}
	for i := range steppers {
		for _, rc := range o.Rollups {
			steppers[i].rollups = append(steppers[i].rollups, NewRollup(rc))
		}
	}
	for start := o.From; !start.After(o.To); {
		end := start.Add(o.Chunk - o.Step)
		if end.After(o.To) {
			end = o.To
		}
		var all []query.Series
		for _, sel := range o.Selectors {
			ss, err := src.Range(ctx, sel, start, end, o.Step)
			if err != nil {
				return nil, fmt.Errorf("metricml: reading %s from %s: %w", sel, start.UTC().Format(time.RFC3339), err)
			}
			all = append(all, ss...)
		}
		next := make([]int, len(all))
		for t := start; !t.After(end); t = t.Add(o.Step) {
			var batch []query.Series
			for i, s := range all {
				j := next[i]
				for next[i] < len(s.Points) && !s.Points[next[i]].T.After(t) {
					next[i]++
				}
				if next[i] > j {
					batch = append(batch, query.Series{Labels: s.Labels, Points: s.Points[j:next[i]]})
				}
			}
			d.Ingest(batch)
			for _, st := range steppers {
				groups := d.Groups(t, st.rule)
				for i, r := range st.rollups {
					opened, closed := r.Step(t, groups)
					if !t.Before(countFrom) {
						st.out[i] = append(st.out[i], opened...)
					}
					for _, c := range closed {
						for k := range st.out[i] {
							if s := &st.out[i][k]; s.ID == c.ID && s.Start.Equal(c.Start) && s.End.IsZero() {
								s.End, s.Score, s.Value = c.End, c.Score, c.Value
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
			o.Progress(end, d.Totals())
		}
		start = end.Add(o.Step)
	}
	rep.Totals, rep.Series = d.Totals(), d.Series()
	return rep, nil
}

// Event is something known to have happened, such as a finding people labelled or an alert, to see whether the
// models' signals line up with it.
type Event struct {
	At time.Time `json:"at"`
	// Scope is the entity scope's value, such as the host, that it happened on.
	Scope string `json:"scope"`
	// Kind is finding or alert; Name, the finding's short ID or the alert's name; Detail, a label or title.
	Kind   string `json:"kind"`
	Name   string `json:"name"`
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
