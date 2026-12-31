package agent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/promql"
)

// maxCounted is the longest time a share's counts are taken over: a signal open for days gets its last hours'.
const maxCounted = 6 * time.Hour

// shareCount is the counts behind a count's share of another, for one series: part of whole.
type shareCount struct {
	labels      map[string]string
	part, whole float64
	// hasWhole is false when the query gave no whole, as when it leaves out what's too little for a share.
	hasWhole bool
}

func (n shareCount) String() string {
	part := "about " + number(math.Round(n.part))
	switch {
	case !n.hasWhole:
		return part
	case n.part == 0:
		part = "none"
	}
	return part + " of " + number(math.Round(n.whole))
}

// countedSpan is the time to count a share over, for a signal that shows from from to to: its first value counts a
// window's length back.
func countedSpan(sh promql.Share, from, to time.Time) span {
	from = from.Add(-sh.Window)
	if earliest := to.Add(-maxCounted); from.Before(earliest) {
		from = earliest
	}
	return span{from, to}
}

// shareCounts are the counts behind q, a query promql.CountShare reads, over a time: one for each of its series. It
// returns nil when they can't be read, as the share itself says most.
func (b *Builder) shareCounts(ctx context.Context, s detect.Signal, q string, over span) []shareCount {
	sh, ok := promql.CountShare(q)
	if !ok {
		return nil
	}
	part, whole, times := sh.Counts(over.to.Sub(over.from))
	var out []shareCount
	at := map[string]int{}
	for i, side := range []string{part, whole} {
		ss, err := b.Sources.Metrics.Range(ctx, side, over.to, over.to, time.Minute)
		if err != nil {
			b.missed("counts")
			logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "counts", "err", err)
			return nil
		}
		for _, one := range ss {
			if len(one.Points) == 0 || math.IsNaN(one.Points[0].V) {
				continue
			}
			k, v := seriesOf(one.Labels), one.Points[0].V*times
			j, known := at[k]
			if !known {
				j = len(out)
				at[k] = j
				out = append(out, shareCount{labels: one.Labels})
			}
			if i == 0 {
				out[j].part = v
			} else {
				out[j].whole, out[j].hasWhole = v, true
			}
		}
	}
	return out
}

// countsText says how many events are behind s, when its value is a count's share of another: a share of a few and one
// of thousands look the same without. It's "" otherwise.
func (b *Builder) countsText(ctx context.Context, s detect.Signal, now time.Time) string {
	q, ok := promql.Narrow(s.Query, s.Labels)
	if !ok {
		return ""
	}
	sh, ok := promql.CountShare(q)
	if !ok {
		return ""
	}
	to := now
	if !s.End.IsZero() && s.End.Before(now) {
		to = s.End
	}
	during := countedSpan(sh, s.Start, to)
	before := span{s.Start.Add(-sh.Window - seriesBefore), s.Start.Add(-sh.Window)}
	clock := clockOver(before.from, to, b.Location)
	var says []string
	for _, over := range []struct {
		span
		when string
	}{{during, "during the signal"}, {before, "before it"}} {
		if n := b.shareCounts(ctx, s, q, over.span); len(n) == 1 && n[0].hasWhole {
			says = append(says, fmt.Sprintf("%s from %s to %s, %s", n[0], clock(over.from), clock(over.to), over.when))
		}
	}
	if len(says) == 0 {
		return ""
	}
	return "in counts, the share is " + strings.Join(says, "; ") + "\n"
}

// seriesOf tells a series from the others by its labels, which fmt writes in order.
func seriesOf(labels map[string]string) string { return fmt.Sprint(labels) }
