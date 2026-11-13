package query

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/prometheus/common/model"
)

// Ranger runs PromQL range queries; Metrics is one.
type Ranger interface {
	Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]Series, error)
}

// The PromQL that rebuilds a LoadView from the metrics Detective exports about itself. A process counts only when it
// also exports detective_build_info, so other programs' process_start_time_seconds don't. %s is the rate window.
const (
	selfStartedQuery  = `max(process_start_time_seconds and on (job, instance) detective_build_info)`
	selfReadyQuery    = `max(detective_last_evaluation_timestamp_seconds)`
	selfRequestsQuery = `sum by (backend) (rate(detective_queries_total[%s]) * 60)`
	selfErrorsQuery   = `sum by (backend) (rate(detective_queries_total{result="error"}[%s]) * 60)`
	selfBusyQuery     = `sum by (backend) (rate(detective_query_duration_seconds_sum[%s]) * 60)`
	selfLinesQuery    = `sum(rate(detective_log_lines_read_total[%s]) * 60)`
)

// selfReadySlack tells the evaluation gauge's first value, which a start sets to about the start's own time, from the
// end of the first evaluation.
const selfReadySlack = 3 * time.Second

// LoadFromMetrics rebuilds what a Load would have known at `at`, from `from` on, out of the metrics Detective exports
// about itself, for replays of the past, where no Load ran. A minute's counts are rates over window, so a start's
// burst is spread over it; Ready is the end of the first evaluation after the start, to the scrape. It reports false
// when the metrics store has no Detective of its own by `at`.
func LoadFromMetrics(ctx context.Context, src Ranger, from, at time.Time, window time.Duration) (LoadView, bool, error) {
	from, at = from.Truncate(time.Minute), at.Truncate(time.Minute)
	run := func(q string) ([]Series, error) {
		return src.Range(ctx, q, from, at, time.Minute)
	}
	started, err := run(selfStartedQuery)
	if err != nil {
		return LoadView{}, false, err
	}
	last, ok := lastPoint(started)
	if !ok {
		return LoadView{}, false, nil
	}
	v := LoadView{Started: unixTime(last.V)}

	ready, err := run(selfReadyQuery)
	if err != nil {
		return LoadView{}, false, err
	}
	for _, s := range ready {
		for _, p := range s.Points {
			t := unixTime(p.V)
			if p.T.Before(v.Started) || !t.After(v.Started.Add(selfReadySlack)) || t.After(at) {
				continue
			}
			if v.Ready.IsZero() || t.Before(v.Ready) {
				v.Ready = t
			}
		}
	}

	w := model.Duration(window).String()
	minutes := map[int64]*Minute{}
	add := func(q string, set func(t *Tally, x float64), backend string) error {
		ss, err := run(fmt.Sprintf(q, w))
		if err != nil {
			return err
		}
		for _, s := range ss {
			b := backend
			if b == "" {
				b = s.Labels["backend"]
			}
			for _, p := range s.Points {
				// The rate at p.T covers the minute before it.
				minute := p.T.Add(-time.Minute).Truncate(time.Minute)
				if minute.Before(from) || math.IsNaN(p.V) || p.V <= 0 {
					continue
				}
				m := minutes[minute.Unix()/60]
				if m == nil {
					m = &Minute{At: minute, Backends: map[string]Tally{}}
					minutes[minute.Unix()/60] = m
				}
				t := m.Backends[b]
				set(&t, p.V)
				m.Backends[b] = t
			}
		}
		return nil
	}
	steps := []struct {
		q       string
		backend string
		set     func(t *Tally, x float64)
	}{
		{selfRequestsQuery, "", func(t *Tally, x float64) { t.Requests = int(math.Round(x)) }},
		{selfErrorsQuery, "", func(t *Tally, x float64) { t.Errors = int(math.Round(x)) }},
		{selfBusyQuery, "", func(t *Tally, x float64) { t.Busy = time.Duration(x * float64(time.Second)) }},
		{selfLinesQuery, BackendLoki, func(t *Tally, x float64) { t.Lines = int(math.Round(x)) }},
	}
	for _, s := range steps {
		if err := add(s.q, s.set, s.backend); err != nil {
			return LoadView{}, false, err
		}
	}
	for _, m := range minutes {
		if v.Since.IsZero() || m.At.Before(v.Since) {
			v.Since = m.At
		}
	}
	v.Minutes = sortedMinutes(minutes)
	return v, true, nil
}

// View narrows v to the minutes from `from` up to and including `to`, as Load.View does, so a LoadView rebuilt from
// metrics serves where a Load does.
func (v LoadView) View(from, to time.Time) LoadView {
	out := LoadView{Started: v.Started, Ready: v.Ready, Since: v.Since}
	for _, m := range v.Minutes {
		if k := m.At.Unix() / 60; k >= from.Unix()/60 && k <= to.Unix()/60 {
			out.Minutes = append(out.Minutes, m)
		}
	}
	return out
}

// sortedMinutes returns the minutes oldest first.
func sortedMinutes(ms map[int64]*Minute) []Minute {
	out := make([]Minute, 0, len(ms))
	for _, m := range ms {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// lastPoint is the latest point of any series in ss.
func lastPoint(ss []Series) (Point, bool) {
	var last Point
	found := false
	for _, s := range ss {
		for _, p := range s.Points {
			if !found || p.T.After(last.T) {
				last, found = p, true
			}
		}
	}
	return last, found
}

// unixTime turns seconds since the epoch, as Prometheus exports times, into a time.
func unixTime(seconds float64) time.Time {
	whole, frac := math.Modf(seconds)
	return time.Unix(int64(whole), int64(frac*1e9))
}
