package agent

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/promql"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/stats"
)

// A metric signal is often one total over many series: a percentile over every request a proxy serves, or errors
// counted across all of a service's endpoints. The breakdown splits the total by a label its query adds up over,
// such as the host each request was for, and shows how each part moved. It tells a part that changed from a mix
// that did: an average or percentile can move with no part moving, when the parts' shares change.
//
// A count's share of another, such as failed requests of all, comes with the counts behind it: a part whose share went
// to 1 says that all of it failed, and reads as one failure without them.

// Limits of the breakdown.
const (
	// breakdownLookBack is how far before the signal its reference hour may be, and breakdownGap the time just before
	// the signal that the reference hour must end by, as a shift's change may already have begun there.
	breakdownLookBack = 6 * time.Hour
	breakdownHour     = time.Hour
	breakdownGap      = 30 * time.Minute
	// nearUsual is how close, relatively, the total must be to the signal's usual value for an hour to be its reference.
	nearUsual = 0.5
	// breakdownLabels caps the labels split by, which must have between 2 and breakdownMaxValues values.
	breakdownLabels    = 2
	breakdownMaxValues = 50
	// breakdownParts caps the parts shown for each label, the ones that changed most.
	breakdownParts = 8
	// maxBreakdowns caps the signals of one candidate that get a breakdown.
	maxBreakdowns = 2
	// mixRatio is how many times more the total must change than any part, relatively, for the mix to be what changed.
	mixRatio = 3
)

// span is a time a median is taken over, [from, to).
type span struct{ from, to time.Time }

// addBreakdown adds what a metric signal's total is made of, when its query adds up over labels with a few values.
func (b *Builder) addBreakdown(ctx context.Context, p *Pack, s detect.Signal, now time.Time, done *int) {
	if *done >= maxBreakdowns || b.Split == nil || s.Source != inventory.SourceMetrics || s.Query == "" {
		return
	}
	if len(s.Series) > 0 {
		return // a learned model's signal: its query is one series, which has no parts
	}
	cat, ok := b.Sources.Metrics.(MetricCatalogue)
	if !ok {
		return
	}
	sels, ok := promql.Selectors(s.Query, s.Labels)
	if !ok {
		return
	}
	to := now
	if !s.End.IsZero() && s.End.Before(now) {
		to = s.End
	}
	during := span{s.Start, to.Add(time.Nanosecond)}
	if s.Detector == config.DetectorShift {
		// A shift is found once it has lasted: it began about a gap's length before the signal.
		during.from = s.Start.Add(-breakdownGap)
	}
	series, _, err := cat.SeriesLabels(ctx, sels, s.Start.Add(-breakdownGap-breakdownHour), to)
	if err != nil {
		b.missed("breakdown")
		logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "breakdown", "err", err)
		return
	}
	share, isShare := promql.CountShare(s.Query)
	labels := splitLabels(series, s.Labels, share.Filtered)
	if len(labels) == 0 {
		return
	}
	// The total over the look-back picks the reference hour; the parts are read from its start.
	totalPoints, totalOK := b.totalPoints(ctx, s, s.Start.Add(-breakdownLookBack), to)
	before := referenceHour(s, totalPoints)
	parts := partsOf{before: before, during: during, share: isShare}
	if totalOK {
		parts.total, parts.hasTotal = medians(totalPoints, before, during), true
	}
	if isShare {
		parts.counted = countedSpan(share, during.from, to)
		if q, ok := promql.Narrow(s.Query, s.Labels); ok {
			if n := b.shareCounts(ctx, s, q, parts.counted); len(n) == 1 {
				parts.totalCount = &n[0]
			}
		}
	}
	var texts []string
	for _, l := range labels {
		q, ok := b.Split(s.Name, l)
		if !ok {
			continue
		}
		q, _ = promql.Narrow(q, s.Labels)
		ss, err := b.Sources.Metrics.Range(ctx, q, before.from, to, time.Minute)
		if err != nil {
			b.missed("breakdown")
			logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "breakdown", "label", l, "err", err)
			continue
		}
		var counts []shareCount
		if isShare {
			counts = b.shareCounts(ctx, s, q, parts.counted)
		}
		if text := b.partsText(l, ss, counts, parts); text != "" {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		return
	}
	*done++
	text := strings.Join(texts, "\n\n")
	p.Add(b.Redact, "breakdown", "the parts behind: "+s.Summary, text, untrustedRE.MatchString(text))
}

// splitLabels are the labels of a signal's series worth splitting by: not the signal's own, the metric name, a
// histogram's buckets or those of filtered, with 2 to breakdownMaxValues values; those with the most values first.
func splitLabels(series []map[string]string, own map[string]string, filtered []string) []string {
	values := map[string]map[string]bool{}
	for _, s := range series {
		for k, v := range s {
			if k == "__name__" || k == "le" || slices.Contains(filtered, k) {
				continue
			}
			if _, ok := own[k]; ok {
				continue
			}
			if values[k] == nil {
				values[k] = map[string]bool{}
			}
			values[k][v] = true
		}
	}
	var out []string
	for k, vs := range values {
		if n := len(vs); n >= 2 && n <= breakdownMaxValues {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(values[out[i]]) != len(values[out[j]]) {
			return len(values[out[i]]) > len(values[out[j]])
		}
		return out[i] < out[j]
	})
	return out[:min(len(out), breakdownLabels)]
}

// referenceHour is the hour the parts are compared against: for a deviation or a shift, the latest hour in the
// look-back when the total was near the signal's usual value, as a shift can be found well after it began; otherwise
// the hour that ends the gap before the signal. It ends by the time the gap before the signal starts.
func referenceHour(s detect.Signal, total []query.Point) span {
	latest := span{s.Start.Add(-breakdownGap - breakdownHour), s.Start.Add(-breakdownGap)}
	if s.Baseline <= 0 || (s.Detector != config.DetectorDeviation && s.Detector != config.DetectorShift) {
		return latest
	}
	best, bestDiff := latest, math.Inf(1)
	for h := latest; !h.from.Before(s.Start.Add(-breakdownLookBack)); h = (span{h.from.Add(-breakdownGap), h.to.Add(-breakdownGap)}) {
		var vals []float64
		for _, pt := range total {
			if !pt.T.Before(h.from) && pt.T.Before(h.to) {
				vals = append(vals, pt.V)
			}
		}
		if len(vals) < 3 {
			continue
		}
		slices.Sort(vals)
		diff := math.Abs(stats.Median(vals)-s.Baseline) / s.Baseline
		if diff <= nearUsual {
			return h
		}
		if diff < bestDiff {
			best, bestDiff = h, diff
		}
	}
	return best
}

// window is a series' median over the reference hour and during the signal; has says which there are.
type window struct {
	before, during       float64
	hasBefore, hasDuring bool
}

// medians are a series' medians over before and during.
func medians(points []query.Point, before, during span) window {
	var b, d []float64
	for _, pt := range points {
		switch {
		case !pt.T.Before(before.from) && pt.T.Before(before.to):
			b = append(b, pt.V)
		case !pt.T.Before(during.from) && pt.T.Before(during.to):
			d = append(d, pt.V)
		}
	}
	var w window
	if len(b) > 0 {
		slices.Sort(b)
		w.before, w.hasBefore = stats.Median(b), true
	}
	if len(d) > 0 {
		slices.Sort(d)
		w.during, w.hasDuring = stats.Median(d), true
	}
	return w
}

// totalPoints are the signal's own series, narrowed to it. ok is false when it can't be told apart.
func (b *Builder) totalPoints(ctx context.Context, s detect.Signal, from, to time.Time) ([]query.Point, bool) {
	q, ok := promql.Narrow(s.Query, s.Labels)
	if !ok {
		return nil, false
	}
	ss, err := b.Sources.Metrics.Range(ctx, q, from, to, time.Minute)
	if err != nil || len(ss) != 1 {
		return nil, false
	}
	return ss[0].Points, true
}

// partsOf is what the parts are shown against: the times they're compared over, and the total.
type partsOf struct {
	before, during span
	total          window
	hasTotal       bool
	// share is set when the values are a count's share of another, counted over counted, and totalCount is the total's.
	share      bool
	counted    span
	totalCount *shareCount
}

// partsText renders a label's parts, those that changed most first, with the counts behind each when it's a share.
func (b *Builder) partsText(label string, ss []query.Series, counts []shareCount, of partsOf) string {
	type part struct {
		name  string
		w     window
		count *shareCount
	}
	var parts []part
	add := func(labels map[string]string, w window, n *shareCount) {
		// A masked label's part is its placeholder: in the series' job, or in any when the split drops the job.
		name := b.Redact.Label(labels["job"], label, labels[label])
		if name == "" {
			name = "(none)"
		}
		if len(name) > listValueLen {
			name = name[:listValueLen] + "…"
		}
		parts = append(parts, part{name, w, n})
	}
	left := map[string]*shareCount{}
	for i := range counts {
		left[seriesOf(counts[i].labels)] = &counts[i]
	}
	for _, q := range ss {
		w := medians(q.Points, of.before, of.during)
		if !w.hasBefore && !w.hasDuring {
			continue
		}
		k := seriesOf(q.Labels)
		add(q.Labels, w, left[k])
		delete(left, k)
	}
	// The query may give no share for a part with little of the whole, which can be what failed.
	few := false
	for _, n := range counts {
		if left[seriesOf(n.labels)] != nil && math.Round(n.part) >= 1 {
			few = true
			add(n.labels, window{}, &n)
		}
	}
	if len(parts) < 2 {
		return ""
	}
	// A part missing on one side changed by what it has on the other.
	change := func(w window) float64 { return math.Abs(w.during - w.before) }
	counted := func(p part) float64 {
		if p.count == nil {
			return 0
		}
		return p.count.part
	}
	sort.SliceStable(parts, func(i, j int) bool {
		if ci, cj := change(parts[i].w), change(parts[j].w); ci != cj {
			return ci > cj
		}
		if ni, nj := counted(parts[i]), counted(parts[j]); ni != nj {
			return ni > nj
		}
		return parts[i].name < parts[j].name
	})
	clock := func(t time.Time) string { return t.In(b.Location).Format("15:04") }
	var lines strings.Builder
	fmt.Fprintf(&lines, "by %s, %d parts; the median from %s to %s, before the signal, and from %s to %s, during it", label, len(parts),
		clock(of.before.from), clock(of.before.to), clock(of.during.from), clock(of.during.to))
	if of.share {
		fmt.Fprintf(&lines, ", and the counts behind it from %s to %s", clock(of.counted.from), clock(of.counted.to))
	}
	lines.WriteString(":\n")
	value := func(v float64, ok bool) string {
		switch {
		case !ok:
			return "none"
		case of.share:
			return number(v*100) + "%"
		}
		return number(v)
	}
	behind := func(n *shareCount) string {
		if n == nil || !n.hasWhole && math.Round(n.part) < 1 {
			return ""
		}
		return " (" + n.String() + ")"
	}
	if t := of.total; of.hasTotal && t.hasBefore && t.hasDuring {
		fmt.Fprintf(&lines, "  the total: %s → %s%s\n", value(t.before, true), value(t.during, true), behind(of.totalCount))
	}
	for _, pt := range parts[:min(len(parts), breakdownParts)] {
		if !pt.w.hasBefore && !pt.w.hasDuring {
			fmt.Fprintf(&lines, "  %s: about %s, too few in all for a share\n", pt.name, number(math.Round(pt.count.part)))
			continue
		}
		fmt.Fprintf(&lines, "  %s: %s → %s%s\n", pt.name, value(pt.w.before, pt.w.hasBefore), value(pt.w.during, pt.w.hasDuring), behind(pt.count))
	}
	if left := len(parts) - breakdownParts; left > 0 {
		fmt.Fprintf(&lines, "  and %d more that changed less\n", left)
	}
	ws := make([]window, len(parts))
	for i, pt := range parts {
		ws[i] = pt.w
	}
	if of.hasTotal && !few && mixChanged(of.total, ws) {
		lines.WriteString("No part changed nearly as much as the total did: the mix of parts changed, not the parts themselves.\n")
	}
	return strings.TrimRight(lines.String(), "\n")
}

// mixChanged reports whether the total changed, relatively, several times more than any of the parts. A part that
// appeared or went is itself a change of mix, unless a new part at least as large as the total is what raised it.
func mixChanged(total window, parts []window) bool {
	if !total.hasBefore || !total.hasDuring || total.before == 0 {
		return false
	}
	t := math.Abs(total.during-total.before) / math.Abs(total.before)
	if t < 0.5 {
		return false
	}
	for _, p := range parts {
		switch {
		case !p.hasBefore:
			if total.during > total.before && p.during >= total.during {
				return false
			}
		case !p.hasDuring:
		case p.before == 0:
			if p.during != 0 {
				return false
			}
		case math.Abs(p.during-p.before)/math.Abs(p.before)*mixRatio >= t:
			return false
		}
	}
	return true
}
