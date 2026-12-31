package agent

import (
	"regexp"
	"slices"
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
