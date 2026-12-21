package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/prometheus/common/model"
)

// MetricML is the learned models of metric series (internal/metricml): how they take the series pushed to them, and
// when their anomalous series make signals. Off by default. On, every series Prometheus's remote_write sends to the
// server's /api/v1/write is modelled: what's sent is chosen on Prometheus's side, by write_relabel_configs.
type MetricML struct {
	Enabled bool `yaml:"enabled"`
	// Push is how the pushed series are taken.
	Push MetricMLPush `yaml:"push"`
	// Backfill is how much history a series new to Detective has read from the metrics store, once, so its models
	// needn't learn for days; 0 reads none. BackfillRate is the most points a second those reads take, and
	// BackfillQueryRate the most queries.
	Backfill          model.Duration `yaml:"backfill"`
	BackfillRate      float64        `yaml:"backfill_rate"`
	BackfillQueryRate float64        `yaml:"backfill_query_rate"`
	// Join is when an entity's anomalous series of one family make a signal that joins other detectors' candidates,
	// as evidence; Open, when that signal may open a candidate of its own.
	Join MetricMLConditions `yaml:"join"`
	Open MetricMLConditions `yaml:"open"`
	// CloseAfter is how long a signal's family must not meet the join conditions before the signal ends.
	CloseAfter model.Duration `yaml:"close_after"`
	// MaxCandidatesPerDay caps the signals promoted to open candidates in 24 hours, counting signals, not candidates:
	// several families' signals of one event on one entity take one each. Over it, they only join. 0 means
	// no cap.
	MaxCandidatesPerDay int `yaml:"max_candidates_per_day"`
	// HabitualDays is on how many of the 7 days before a family's signals must have been active on an entity for the
	// family to be habitual there: anomalous that often, it's part of the entity's ordinary life, and its signals only
	// join others' candidates there, never open one. 0 turns it off.
	HabitualDays int `yaml:"habitual_days"`
	// JoinOnly are the families whose signals only join others' candidates, never open one: regular expressions,
	// each matched against a family's whole name, as PromQL's =~ matches. The default is the Go runtime's internals,
	// which every Go program exports and which shift with its garbage collector's moods; not go_goroutines or
	// go_threads, whose growth can be a leak.
	JoinOnly []string `yaml:"join_only"`
	// Workers is how many goroutines feed, score and train the series at once; 0 is one per CPU.
	Workers int `yaml:"workers"`
	// KeepIntervals is how long the spans each series was anomalous in stay in the store, for its page in the web UI;
	// 0 keeps them for good. The default is the 7 days the page shows (webapi's seriesIntervalsFor): older ones serve
	// nothing.
	KeepIntervals model.Duration `yaml:"keep_intervals"`
	// ForgetAfter is how long a series may send nothing, while the rest of its data comes, before its models are let
	// go, with their memory and saved state; 0 keeps every series.
	ForgetAfter model.Duration `yaml:"forget_after"`
}

// minForgetAfter is the shortest forget_after: longer than a scrape interval, an HA pair's failover and a short
// outage, so only series that have gone are let go.
const minForgetAfter = time.Hour

// MetricMLPush is how the learned models take pushed series: the labels telling the replicas of an HA pair apart
// (the replica's samples are taken from one replica of each cluster, and the replica label left out of the series, as
// the metrics store's HA deduplication does), how long the taken replica may be silent before another's are taken,
// and how many series at most.
type MetricMLPush struct {
	ClusterLabel string         `yaml:"cluster_label"`
	ReplicaLabel string         `yaml:"replica_label"`
	Failover     model.Duration `yaml:"failover"`
	MaxSeries    int            `yaml:"max_series"`
}

// metricmlTrainWindow is the models' training window: a restart restores the intervals that ended within it, so
// keep_intervals keeps at least that.
const metricmlTrainWindow = 6 * time.Hour

// MetricMLConditions are when an entity's anomalous series of one family make a signal: Share of its scored series
// anomalous at once, at least MinAnomalous of them; or one series anomalous for SustainedFor at SustainedRatio of
// its models' tolerance or more, seen for Established; either kept for Hold.
type MetricMLConditions struct {
	Share          float64        `yaml:"share"`
	MinAnomalous   int            `yaml:"min_anomalous"`
	SustainedFor   model.Duration `yaml:"sustained_for"`
	SustainedRatio float64        `yaml:"sustained_ratio"`
	Established    model.Duration `yaml:"established"`
	Hold           model.Duration `yaml:"hold"`
}

// DefaultMetricML returns the defaults: off; on, signals that join at L0's default rollup, and signals that open their
// own candidate at its strict one, at most 10 a day.
func DefaultMetricML() MetricML {
	return MetricML{
		Backfill:          model.Duration(54 * time.Hour),
		BackfillRate:      100_000,
		BackfillQueryRate: 2,
		Join: MetricMLConditions{
			Share: 0.3, MinAnomalous: 2, SustainedFor: model.Duration(10 * time.Minute), SustainedRatio: 4,
			Established: model.Duration(24 * time.Hour),
		},
		Open: MetricMLConditions{
			Share: 0.5, MinAnomalous: 3, SustainedFor: model.Duration(time.Hour), SustainedRatio: 8,
			Established: model.Duration(24 * time.Hour), Hold: model.Duration(15 * time.Minute),
		},
		CloseAfter:          model.Duration(30 * time.Minute),
		MaxCandidatesPerDay: 10,
		HabitualDays:        4,
		JoinOnly:            []string{"go_gc_.*", "go_memstats_.*", "go_sched_.*"},
		Push:                MetricMLPush{MaxSeries: 20000, Failover: model.Duration(90 * time.Second)},
		KeepIntervals:       model.Duration(7 * 24 * time.Hour),
		ForgetAfter:         model.Duration(24 * time.Hour),
	}
}

// removedMetricML are the keys earlier versions had, each with what replaces it: strict decoding alone would only
// call them unknown.
var removedMetricML = []struct{ key, why string }{
	{"selectors", "the learned models take every series pushed to /api/v1/write; choose the series in Prometheus's " +
		"write_relabel_configs, and take selectors out"},
	{"warm_start", "a start reads no history: the models an earlier run saved are restored, and history is read only " +
		"for series new to Detective, as much as backfill says; take warm_start out"},
	{"push.enabled", "with enabled, the learned models always take pushes; take push.enabled out"},
}

func (m *MetricML) UnmarshalYAML(unmarshal func(any) error) error {
	var keys map[string]any
	if err := unmarshal(&keys); err == nil {
		push, _ := keys["push"].(map[string]any)
		for _, r := range removedMetricML {
			_, here := keys[r.key]
			if name, ok := strings.CutPrefix(r.key, "push."); ok {
				_, here = push[name]
			}
			if here {
				return fmt.Errorf("metricml.%s is gone: %s", r.key, r.why)
			}
		}
	}
	type plain MetricML
	return unmarshal((*plain)(m))
}

func (m *MetricML) validate() error {
	if !m.Enabled {
		return nil
	}
	var errs []error
	switch {
	case m.Push.ClusterLabel != "" && m.Push.ReplicaLabel == "":
		errs = append(errs, errors.New("push.cluster_label needs replica_label: the cluster label only groups the replicas the replica label tells apart"))
	case m.Push.MaxSeries < 0:
		errs = append(errs, errors.New("push.max_series must not be negative (0 means no cap)"))
	}
	if m.Backfill < 0 {
		errs = append(errs, errors.New("backfill must not be negative (0 reads no history)"))
	}
	if m.Backfill > 0 && m.BackfillRate <= 0 {
		errs = append(errs, errors.New("backfill_rate must be positive, such as 100000 points a second, or backfill 0 to read no history"))
	}
	if m.Backfill > 0 && m.BackfillQueryRate <= 0 {
		errs = append(errs, errors.New("backfill_query_rate must be positive, such as 2 queries a second, or backfill 0 to read no history"))
	}
	if m.Push.Failover <= 0 {
		errs = append(errs, errors.New("push.failover must be positive, such as 90s: longer than a replica's longest silence between requests"))
	}
	errs = append(errs, m.Join.validate("join"), m.Open.validate("open"))
	if m.CloseAfter <= 0 {
		errs = append(errs, errors.New("close_after must be positive"))
	}
	if m.MaxCandidatesPerDay < 0 {
		errs = append(errs, errors.New("max_candidates_per_day must not be negative (0 means no cap)"))
	}
	if m.HabitualDays < 0 || m.HabitualDays > 7 {
		errs = append(errs, errors.New("habitual_days must be 0 (off) to 7, of the 7 days before"))
	}
	for _, p := range m.JoinOnly {
		if _, err := regexp.Compile("^(?:" + p + ")$"); err != nil || strings.TrimSpace(p) == "" {
			errs = append(errs, fmt.Errorf("join_only %q isn't a regular expression for family names, such as go_gc_.*", p))
		}
	}
	if m.Workers < 0 {
		errs = append(errs, errors.New("workers must not be negative (0 means one per CPU)"))
	}
	if m.KeepIntervals < 0 || m.KeepIntervals > 0 && time.Duration(m.KeepIntervals) < metricmlTrainWindow {
		errs = append(errs, fmt.Errorf("keep_intervals is %s: keep at least 6h, the training window a restart restores "+
			"intervals from, or 0 to keep them for good", m.KeepIntervals))
	}
	if m.ForgetAfter < 0 || m.ForgetAfter > 0 && time.Duration(m.ForgetAfter) < minForgetAfter {
		errs = append(errs, fmt.Errorf("forget_after is %s: give at least 1h, so a series is let go only once it has gone, "+
			"not in an outage, or 0 to keep every series", m.ForgetAfter))
	}
	return errors.Join(errs...)
}

func (c *MetricMLConditions) validate(field string) error {
	switch {
	case c.Share <= 0 || c.Share > 1:
		return fmt.Errorf("%s.share must be above 0 and at most 1", field)
	case c.MinAnomalous < 1:
		return fmt.Errorf("%s.min_anomalous must be at least 1", field)
	case c.SustainedFor < 0 || c.Established < 0 || c.Hold < 0:
		return fmt.Errorf("%s: sustained_for, established and hold must not be negative", field)
	case c.SustainedRatio <= 0:
		return fmt.Errorf("%s.sustained_ratio must be positive", field)
	}
	return nil
}

// PlainSelector reports whether v has no brackets outside its quoted values, so no function calls or ranges; a
// regular expression's brackets inside quotes are fine. An unterminated quote isn't.
func PlainSelector(v string) bool {
	var quote rune
	escaped := false
	for _, r := range v {
		switch {
		case quote == 0 && strings.ContainsRune(`"'`+"`", r):
			quote = r
		case quote == 0 && strings.ContainsRune("()[]", r):
			return false
		case quote != 0 && escaped:
			escaped = false
		case quote != 0 && quote != '`' && r == '\\':
			escaped = true
		case r == quote:
			quote = 0
		}
	}
	return quote == 0
}
