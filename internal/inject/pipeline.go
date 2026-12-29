package inject

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/traces"
)

// Outcome is what the pipeline found: closed and still-open candidates, every signal and change.
type Outcome struct {
	Candidates []correlate.Candidate
	Signals    []detect.Signal
	Changes    []detect.Change
}

// MetricML runs the learned models beside the detectors, as `detective run` does with metricml.enabled: on the
// world's metrics named, with their signals in two tiers, Join's that only join candidates and Open's that open
// their own, at most Cap a day, none of a family habitual on its entity on Habitual of the 7 days before (0: off),
// of a family JoinOnly matches (metricml.join_only), or begun just after a change on its entity.
type MetricML struct {
	Metrics    []string
	Join, Open metricml.RollupConfig
	Cap        int
	Habitual   int
	JoinOnly   []string
}

// mlHistory is the history the learned models are fed before `from`: what they remember, as a full ring's worth.
const mlHistory = 54 * time.Hour

// Pipeline runs the detectors, the log intake and the correlator over w from `from` to `to`, a day at a time, as a
// backtest does over real history. Log templates are learned from seed before `from`. With ml, the learned models
// run too, fed the world's samples a step at a time as pushes would, after the history before `from`. The world's
// alerts come in as the webhook would have taken them, as `detective backtest -alerts` replays them.
func Pipeline(ctx context.Context, w *World, set detect.Settings, mapping inventory.Mapping, signals []config.Signal, scopes []config.Scope, from, to time.Time, seed time.Duration, ml *MetricML) (Outcome, error) {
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
	// fresh are the changes of the evaluation the models step in, not yet correlated: with those the correlator kept,
	// where the tiers find the change a signal followed, as `detective run` does.
	var fresh []detect.Change
	var live *metricml.Live
	if ml != nil {
		corr.KeepChanges(ml.Open.ChangeReach())
		joinOnly, err := metricml.FamilyMatcher(ml.JoinOnly)
		if err != nil {
			return Outcome{}, err
		}
		tiers := metricml.NewTiers(ml.Join, ml.Open, ml.Cap).Habitual(ml.Habitual).JoinOnly(joinOnly).
			AfterChange(func(e inventory.Entity, from, to time.Time) (detect.Change, bool) {
				if ch, ok := correlate.ChangeOn(fresh, e, from, to); ok {
					return ch, true
				}
				return correlate.ChangeOn(corr.Changes(), e, from, to)
			})
		live, err = metricml.NewLive(metricml.LiveOptions{Step: time.Minute, Config: metricml.DefaultConfig(), Mapping: mapping, Tiers: tiers})
		if err != nil {
			return Outcome{}, err
		}
		if err := live.FeedHistory(ctx, named{w}, ml.Metrics, from.Add(-mlHistory), from); err != nil {
			return Outcome{}, err
		}
	}
	// With trace errors in the world, the trace detector runs too, after learning the week before from. Its signals
	// open candidates only as the world's TracesOpen lets them.
	var tr *traces.Detector
	if len(w.TraceErrors) > 0 {
		var err error
		tr, err = traces.New(traces.Options{Source: traceSource{w}, Mapping: mapping, Step: set.Interval, Open: w.TracesOpen})
		if err != nil {
			return Outcome{}, err
		}
		if err := tr.Learn(ctx, from.Add(-7*24*time.Hour), from); err != nil {
			return Outcome{}, err
		}
	}
	var replay *alerts.Replay
	if len(w.Alerts) > 0 {
		cfg := config.DefaultAlerts()
		if w.AlertsMaxPerDay > 0 {
			cfg.MaxPerDay = w.AlertsMaxPerDay
		}
		replay = alerts.NewReplay(cfg, mapping, w.Alerts)
	}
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
		if live != nil {
			fresh = res.Changes
			mr, err := live.FeedTo(ctx, named{w}, ml.Metrics, next)
			if err != nil {
				return out, err
			}
			res.Opened = append(res.Opened, mr.Opened...)
			res.Closed = append(res.Closed, mr.Closed...)
		}
		if replay != nil {
			opened, closed := replay.Evaluate(cur, next)
			res.Opened = append(res.Opened, opened...)
			res.Closed = append(res.Closed, closed...)
		}
		if tr != nil {
			r := tr.Evaluate(ctx, cur, next)
			res.Opened = append(res.Opened, r.Opened...)
			res.Closed = append(res.Closed, r.Closed...)
			res.Errors = append(res.Errors, r.Errors...)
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
		if live != nil {
			active = append(active, live.Active()...)
		}
		if replay != nil {
			active = append(active, replay.Active(next)...)
		}
		if tr != nil {
			active = append(active, tr.Active()...)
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

// named reads w as the metrics store would answer the learned models: each series with its metric's name.
type named struct{ w *World }

func (n named) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	ss, err := n.w.Range(ctx, q, start, end, step)
	for i := range ss {
		labels := make(map[string]string, len(ss[i].Labels)+1)
		for k, v := range ss[i].Labels {
			labels[k] = v
		}
		labels["__name__"] = q
		ss[i].Labels = labels
	}
	return ss, err
}
