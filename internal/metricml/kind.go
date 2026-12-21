package metricml

import "strings"

// Kind is what a series' values are modelled as.
type Kind uint8

// The kinds of series.
const (
	// KindGauge models the value as it is.
	KindGauge Kind = iota
	// KindRate models a counter as its per-second rate.
	KindRate
	// KindMean models a histogram's or summary's _sum over its _count: the mean of what it observed in each interval,
	// such as a latency.
	KindMean
	// KindAge models a point in time as the seconds since it, so a timestamp that stops being refreshed shows as an
	// age that grows, instead of a value that only ever grows. An age under Config.FreshAge reads as 0.
	KindAge
)

func (k Kind) String() string {
	switch k {
	case KindRate:
		return "rate"
	case KindMean:
		return "mean"
	case KindAge:
		return "age"
	}
	return "gauge"
}

// part says which half of a _sum and _count pair a raw series is.
type part uint8

const (
	whole part = iota
	partSum
	partCount
)

// typing is what classify decides about a raw series.
type typing struct {
	kind Kind
	// family is the name the series is modelled and grouped under: the metric's name, or a histogram's base name.
	family string
	part   part
	skip   bool
}

// classify decides how a raw series of metric name is modelled, from its family's type in the metrics store's
// metadata (counter, gauge, histogram, summary, or "" when unknown) and otherwise from the name. A _sum or _count
// only becomes a mean when its other half turns up; until then the caller treats it as a counter.
func classify(name string, types map[string]string) typing {
	switch {
	case name == "" || name == "ALERTS" || name == "ALERTS_FOR_STATE":
		return typing{skip: true}
	case strings.HasSuffix(name, "_bucket"), strings.HasSuffix(name, "_created"):
		// Buckets are covered by the mean; _created series are creation times, which never change.
		return typing{skip: true}
	}
	if base, ok := strings.CutSuffix(name, "_sum"); ok && pairable(base, types) {
		return typing{kind: KindMean, family: base, part: partSum}
	}
	if base, ok := strings.CutSuffix(name, "_count"); ok && pairable(base, types) {
		return typing{kind: KindMean, family: base, part: partCount}
	}
	switch familyType(name, types) {
	case "counter":
		return typing{kind: KindRate, family: name}
	case "gauge":
		switch {
		case strings.HasSuffix(name, "_total"):
			// OpenMetrics keeps _total for counters: a gauge named so is a counter its exporter mistyped.
			return typing{kind: KindRate, family: name}
		case timestampName(name):
			return typing{kind: KindAge, family: name}
		}
		return typing{kind: KindGauge, family: name}
	}
	switch {
	case strings.HasSuffix(name, "_total"):
		return typing{kind: KindRate, family: name}
	case timestampName(name):
		return typing{kind: KindAge, family: name}
	}
	return typing{kind: KindGauge, family: name}
}

// pairable reports whether base's _sum and _count make a mean: its family is a histogram or summary, or, without
// metadata, both halves may exist (the caller pairs them only when they do).
func pairable(base string, types map[string]string) bool {
	switch types[base] {
	case "histogram", "summary", "gaugehistogram":
		return true
	case "":
		// No metadata for the base: a gauge named like x_count has a type of its own.
		_, sum := types[base+"_sum"]
		_, count := types[base+"_count"]
		return !sum && !count
	}
	return false
}

// familyType is name's type in the metadata. A counter's family may be named with or without _total.
func familyType(name string, types map[string]string) string {
	if t, ok := types[name]; ok {
		return t
	}
	if base, ok := strings.CutSuffix(name, "_total"); ok {
		return types[base]
	}
	return ""
}

// timestampName reports whether a gauge's name says it holds a point in time that's meant to be refreshed. Start,
// boot and creation times stay as they are: their changing is the event.
func timestampName(name string) bool {
	for _, not := range []string{"start_time", "boot_time", "created", "_seconds_total"} {
		if strings.Contains(name, not) {
			return false
		}
	}
	for _, is := range []string{"timestamp", "last_seen", "last_update", "lastupdate", "last_success"} {
		if strings.Contains(name, is) {
			return true
		}
	}
	return strings.HasSuffix(name, "_time_seconds")
}
