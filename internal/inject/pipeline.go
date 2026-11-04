package inject

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
)

// Outcome is what the pipeline found: closed and still-open candidates, every signal and change.
type Outcome struct {
	Candidates []correlate.Candidate
	Signals    []detect.Signal
	Changes    []detect.Change
}

// Pipeline runs the detectors, the log intake and the correlator over w from `from` to `to`, a day at a time, as a
// backtest does over real history. Log templates are learned from seed before `from`.
func Pipeline(ctx context.Context, w *World, set detect.Settings, mapping inventory.Mapping, signals []config.Signal, scopes []config.Scope, from, to time.Time, seed time.Duration) (Outcome, error) {
	signals = append(signals, detect.ScopeSignals(scopes)...)
	engine := detect.New(set, detect.Sources{Metrics: w, Logs: w}, mapping, signals, nil)
	var intake *detect.Intake
	if len(scopes) > 0 {
		intake = detect.NewIntake(set, w, scopes, mapping)
		if err := intake.Seed(ctx, from.Add(-seed), from); err != nil {
			return Outcome{}, err
		}
	}
	corr := correlate.New(set.Location)
	var out Outcome
	open := map[string]detect.Signal{}
	for cur := from; cur.Before(to); {
		next := cur.Add(6 * time.Hour)
		if next.After(to) {
			next = to
		}
		res := engine.Evaluate(ctx, cur, next)
		if intake != nil {
			lr := intake.Evaluate(ctx, cur, next)
			res.Opened = append(res.Opened, lr.Opened...)
			res.Closed = append(res.Closed, lr.Closed...)
			res.Errors = append(res.Errors, lr.Errors...)
		}
		if len(res.Errors) > 0 {
			return out, errors.Join(res.Errors...)
		}
		for _, s := range res.Opened {
			open[s.ID+s.Start.String()] = s
		}
		for _, s := range res.Closed {
			delete(open, s.ID+s.Start.String())
			out.Signals = append(out.Signals, s)
		}
		out.Changes = append(out.Changes, res.Changes...)
		_, closed, _ := corr.Update(res, next)
		active := engine.Active()
		if intake != nil {
			active = append(active, intake.Active()...)
		}
		corr.Refresh(active)
		out.Candidates = append(out.Candidates, closed...)
		cur = next
	}
	for _, s := range open {
		out.Signals = append(out.Signals, s)
	}
	out.Candidates = append(out.Candidates, corr.Open()...)
	sort.Slice(out.Candidates, func(i, j int) bool { return out.Candidates[i].Start.Before(out.Candidates[j].Start) })
	sort.Slice(out.Signals, func(i, j int) bool { return out.Signals[i].Start.Before(out.Signals[j].Start) })
	return out, nil
}
