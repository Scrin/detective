package agent

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/promql"
)

// timeName matches the names of metrics whose value is a point in time, such as node_boot_time_seconds or
// probe_ssl_earliest_cert_expiry. A duration's name may match too: valueText only takes a value that can be a time.
var timeName = regexp.MustCompile(`(?i)(^|_)(timestamp|time|mtime|created|expiry|expires|last_seen|last_updated?|last_success)(_in)?(_seconds|_ms|_milliseconds)?$`)

// How far from now a metric's value may be and still be taken for a point in time: one in seconds, such as when a
// certificate expires or a host booted, and one in milliseconds, where a counter of nanoseconds could pass for a time.
const (
	secondsReach = 20 * 365 * 24 * time.Hour
	millisReach  = 365 * 24 * time.Hour
)

// stampLayout writes a metric's value that's a point in time, to the minute, as the evidence's other times are. It has no
// space, as values are listed with one between them.
const stampLayout = "2006-01-02T15:04Z07:00"

// valueText returns what writes one of query's values for the LLM: as number does, but a point in time as that time.
// Rounded to four digits, two boots a year apart are 1771000000 and 1799000000, which a model takes for made-up numbers,
// and written in full, it has to work out when they were.
func valueText(q string, now time.Time, loc *time.Location) func(float64) string {
	if !slices.ContainsFunc(promql.Metrics(q), timeName.MatchString) {
		return number
	}
	return func(v float64) string {
		if t := time.Unix(int64(v), 0); t.Sub(now).Abs() < secondsReach {
			return t.In(loc).Format(stampLayout)
		}
		if t := time.UnixMilli(int64(v)); t.Sub(now).Abs() < millisReach {
			return t.In(loc).Format(stampLayout)
		}
		return number(v)
	}
}

// maxRuns is the most runs of a template's lines listed with their times.
const maxRuns = 12

// run is lines that came close together: when the first and the last came, and how many they were.
type run struct {
	from, to time.Time
	n        int
}

// runsOf groups times, in order, into runs with at most gap between one line and the next.
func runsOf(times []time.Time, gap time.Duration) []run {
	var runs []run
	for _, t := range times {
		if n := len(runs); n > 0 && t.Sub(runs[n-1].to) <= gap {
			runs[n-1].to = t
			runs[n-1].n++
			continue
		}
		runs = append(runs, run{t, t, 1})
	}
	return runs
}

// when says when lines came, from their times in order: a count and one example read the same for a failure that lasted
// hours and for a few seconds of it at each of nine restarts. Lines at most gap apart are one run.
func when(times []time.Time, gap time.Duration, loc *time.Location) string {
	between := func(from, to time.Time) string {
		a, b := from.In(loc).Format("15:04"), to.In(loc).Format("15:04")
		if a == b {
			return a
		}
		return a + "–" + b
	}
	runs := runsOf(times, gap)
	whole := between(times[0], times[len(times)-1])
	switch {
	case len(runs) == 1:
		return whole
	case len(runs) > maxRuns:
		quiet := 1
		for i := 2; i < len(runs); i++ {
			if runs[i].from.Sub(runs[i-1].to) > runs[quiet].from.Sub(runs[quiet-1].to) {
				quiet = i
			}
		}
		return fmt.Sprintf("%s, in %d runs; the longest quiet %s", whole, len(runs), between(runs[quiet-1].to, runs[quiet].from))
	}
	parts := make([]string, len(runs))
	for i, r := range runs {
		parts[i] = fmt.Sprintf("%s (%d)", between(r.from, r.to), r.n)
	}
	return fmt.Sprintf("in %d runs: %s", len(runs), strings.Join(parts, ", "))
}
