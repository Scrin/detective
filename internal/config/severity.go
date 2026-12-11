package config

import "fmt"

// Severity follows the Prometheus-ecosystem convention used by the upstream mixins.
type Severity string

const (
	// SeverityCritical pages: act now.
	SeverityCritical Severity = "critical"
	// SeverityWarning means look today.
	SeverityWarning Severity = "warning"
	// SeverityInfo is context only.
	SeverityInfo Severity = "info"
)

// Severities lists every severity, most severe first.
var Severities = []Severity{SeverityCritical, SeverityWarning, SeverityInfo}

func (s Severity) rank() int {
	switch s {
	case SeverityCritical:
		return 3
	case SeverityWarning:
		return 2
	case SeverityInfo:
		return 1
	}
	return 0
}

// AtLeast reports whether s is as severe as min or more.
func (s Severity) AtLeast(minimum Severity) bool { return s.rank() >= minimum.rank() }

func (s Severity) Validate() error {
	if s.rank() == 0 {
		return fmt.Errorf("unknown severity %q (want critical, warning or info)", string(s))
	}
	return nil
}

// Entity presets and the sources entity mappings apply to. The label lists live in package inventory.
var (
	PresetNames   = []string{"kubernetes", "compose", "prometheus"}
	EntitySources = []string{"loki", "metrics", "traces", "alerts"}
)
