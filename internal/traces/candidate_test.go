package traces_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/traces"
)

var start = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

// routes are one service's failing routes, each with the minutes after start it has an error span in.
type routes map[string][]int

func (r routes) Metrics(_ context.Context, _ string, from, to time.Time, step time.Duration) (out []query.TraceSeries, _ error) {
	for name, minutes := range r {
		s := query.TraceSeries{Labels: map[string]string{"resource.service.name": "shop", "name": name}}
		for _, m := range minutes {
			// A point covers the step that ends at its time.
			if at := start.Add(time.Duration(m) * time.Minute).Add(step); at.After(from) && !at.After(to) {
				s.Points = append(s.Points, query.Point{T: at, V: 1})
			}
		}
		if len(s.Points) > 0 {
			out = append(out, s)
		}
	}
	return out, nil
}

func (routes) Search(context.Context, string, time.Time, time.Time, int) ([]query.TraceHit, error) {
	return nil, nil
}

func every(from, to, step int) (minutes []int) {
	for m := from; m < to; m += step {
		minutes = append(minutes, m)
	}
	return minutes
}

// TestOneOutageOneCandidate: two routes of a service fail from one cause; the one that opened the candidate recovers,
// and the other fails on, every few minutes. It's one problem, so it stays one candidate, open until the second route
// recovers too. Evaluated each minute, as detective run does. A route failing so seldom that its error lasts, by
// min_minutes, only after the first one's candidate has ended opens its own then: it still fails.
func TestOneOutageOneCandidate(t *testing.T) {
	for step, want := range map[int]int{1: 1, 3: 1, 6: 1, 11: 1, 14: 2} {
		open := config.DefaultDetect().Traces.Open
		open.Enabled = true
		src := routes{"GET /cart": every(5, 25, 1), "GET /stock": every(7, 180, step)}
		d, err := traces.New(traces.Options{
			Source: src, Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}), Step: time.Minute, KnownDays: 7, Open: open,
		})
		if err != nil {
			t.Fatal(err)
		}
		d.Warm(start)
		c := correlate.New(time.UTC)
		var opened, closed []correlate.Candidate
		for at := start.Add(time.Minute); at.Before(start.Add(5 * time.Hour)); at = at.Add(time.Minute) {
			res := d.Evaluate(t.Context(), at.Add(-time.Minute), at)
			o, cl, _ := c.Update(detect.Result{Opened: res.Opened, Closed: res.Closed}, at)
			c.Refresh(d.Active())
			opened, closed = append(opened, o...), append(closed, cl...)
		}
		if len(opened) != want || len(closed) != want {
			t.Errorf("the second route failing every %d minutes: %d candidates opened and %d closed, want %d", step, len(opened), len(closed), want)
			continue
		}
		last := start.Add(time.Duration(slices.Max(src["GET /stock"])+1) * time.Minute)
		if !closed[want-1].LastActive.Equal(last) {
			t.Errorf("the second route failing every %d minutes: the candidate ended %s, want %s, when it last failed", step, closed[want-1].LastActive.Format("15:04"), last.Format("15:04"))
		}
	}
}
