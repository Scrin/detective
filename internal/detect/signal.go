// Package detect turns metric series into signals: deterministic, cheap detectors over seasonal baselines built
// from the metrics store's own history. The same code runs live and in backtests, because time is a parameter.
package detect

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/inventory"
)

// Signal is one detector's finding about one series, from Start until End. End is zero while it's active.
type Signal struct {
	// ID is stable for the same detector, catalogue signal and series, so it fingerprints the signal.
	ID       string           `json:"id"`
	Detector string           `json:"detector"`
	Name     string           `json:"name"`
	Entity   inventory.Entity `json:"entity"`
	// Labels identify the series, including labels kept besides the entity's, such as mountpoint.
	Labels map[string]string `json:"labels"`
	Start  time.Time         `json:"start"`
	End    time.Time         `json:"end,omitzero"`
	// Value, Baseline and Score describe the signal at its peak. Score is comparable within a detector only.
	Value    float64 `json:"value"`
	Baseline float64 `json:"baseline"`
	Score    float64 `json:"score"`
	Summary  string  `json:"summary"`
	// Critical means the signal justifies critical severity on its own, without the LLM's judgement.
	Critical bool `json:"critical,omitempty"`
	// Query is the PromQL or LogQL behind a series signal, run against Source: metrics or loki.
	Query  string `json:"query,omitempty"`
	Source string `json:"source,omitempty"`
	// Examples are a few raw log lines behind a log signal.
	Examples []string `json:"examples,omitempty"`
	// HostWide marks a signal about the whole scope, such as the kernel's OOM killer or journald dropping
	// messages, whatever entity's log reported it.
	HostWide bool `json:"host_wide,omitempty"`
	// JoinOnly marks a signal that may join other signals' candidates, as evidence, but never opens one or keeps one
	// open, such as a learned model's that's too common to stand on its own. Sent again without it, it may.
	JoinOnly bool `json:"join_only,omitempty"`
	// HabitualDays, for a learned model's signal, is on how many of the 7 days before its family's signals were active
	// on its entity, when that's often enough to make it habitual there: it then only joins others' candidates.
	HabitualDays int `json:"habitual_days,omitempty"`
	// Series are the series behind a learned model's signal, worst first: a few of the entity's series of its family
	// that behaved unlike they have lately.
	Series []SeriesNote `json:"series,omitempty"`
}

// SeriesNote is one series behind a learned model's signal: its query, how it's modelled, which of its models' checks
// found it unusual, its value against the range its models know, since when, and its newest values.
type SeriesNote struct {
	// Key is the series' key in the learned models, for its page in the web UI.
	Key string `json:"key,omitempty"`
	// Query is the series as it's modelled, in PromQL: its value, its rate, its mean or its age.
	Query string `json:"query"`
	// Kind is gauge, rate, mean or age.
	Kind string `json:"kind"`
	// Shape is whether it moved unlike its models have seen (the k-means bit), Level whether its value is outside
	// their range.
	Shape bool      `json:"shape"`
	Level bool      `json:"level"`
	Value float64   `json:"value"`
	Lo    float64   `json:"lo"`
	Hi    float64   `json:"hi"`
	Since time.Time `json:"since"`
	// Values are its newest values as modelled when the note was made, oldest first, a step apart: up to an hour of
	// them, to four significant figures, so the stored candidate shows what the models saw after the series moves on.
	Values []float64 `json:"values,omitempty"`
}

// Active reports whether the signal hasn't ended.
func (s *Signal) Active() bool { return s.End.IsZero() }

// Key tells apart the occurrences of a signal, which share its ID: the ID and the instant it started, whichever
// time zone that was read in.
func (s *Signal) Key() string { return s.ID + "@" + strconv.FormatInt(s.Start.UnixNano(), 10) }

// Change is something that changed on an entity and may explain signals after it. A change with an empty entity,
// such as a deploy annotation, applies to everything.
type Change struct {
	At     time.Time         `json:"at"`
	Kind   string            `json:"kind"`
	Name   string            `json:"name"`
	Entity inventory.Entity  `json:"entity"`
	Labels map[string]string `json:"labels"`
	Detail string            `json:"detail"`
}

// Change kinds.
const (
	ChangeRestart    = "restart"
	ChangeVersion    = "version"
	ChangeReload     = "reload"
	ChangeAnnotation = "annotation"
)

// seriesKey renders labels in a stable order.
func seriesKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(labels[k])
	}
	return b.String()
}
