// Package inventory maps series and streams onto entities, and discovers which entities exist.
//
// An entity has three levels: scope, group and workload. Each level is an ordered list of label names and the
// first one present wins, because one Loki typically mixes container logs, systemd units, syslog devices and
// files, each labelled differently.
package inventory

import (
	"slices"
	"strings"

	"github.com/Scrin/detective/internal/config"
)

// Sources an entity mapping applies to.
const (
	SourceLoki    = "loki"
	SourceMetrics = "metrics"
	SourceTraces  = "traces"
	// SourceAlerts is the alerts Alertmanager sends: their labels come from rules over metrics or logs, so its levels
	// are the metrics source's, then the log source's labels the metrics source lacks.
	SourceAlerts = "alerts"
)

// DefaultPreset is used when the config names none.
const DefaultPreset = "prometheus"

var (
	kubernetes = config.Levels{Scope: []string{"cluster"}, Group: []string{"namespace"}, Workload: []string{"container", "pod", "service_name"}}
	compose    = config.Levels{
		Scope: []string{"host"},
		Group: []string{"compose_project", "job"},
		// Loki fills in service_name on its own, often with something generic such as the job, so the labels that
		// name a program go before it.
		Workload: []string{"container_name", "compose_service", "unit", "syslog_identifier", "app_name", "service_name", "filename"},
	}
	plain = config.Levels{Scope: []string{"cluster"}, Group: []string{"job"}, Workload: []string{"instance"}}
)

// Presets are the label lists of each preset, per source. Traces use OpenTelemetry resource attributes.
var Presets = map[string]map[string]config.Levels{
	"kubernetes": {
		SourceLoki:    kubernetes,
		SourceMetrics: kubernetes,
		SourceTraces:  {Scope: []string{"k8s.cluster.name"}, Group: []string{"k8s.namespace.name", "service.namespace"}, Workload: []string{"service.name"}},
	},
	"compose": {
		SourceLoki:    compose,
		SourceMetrics: compose,
		SourceTraces:  {Scope: []string{"host.name"}, Group: []string{"service.namespace"}, Workload: []string{"service.name"}},
	},
	"prometheus": {
		SourceLoki:    plain,
		SourceMetrics: plain,
		SourceTraces:  {Group: []string{"service.namespace"}, Workload: []string{"service.name"}},
	},
}

// Mapping resolves labels to entities.
type Mapping struct {
	Preset          string
	Levels          map[string]config.Levels
	PartitionLabels []string
}

// MappingFor is what of a mapping resolves one source's entities: its levels, and the partition labels. What's saved
// with a source's entities is fingerprinted with it alone, so a change to another source's lists, such as a new
// source's defaults, doesn't make it look stale.
type MappingFor struct {
	Levels          config.Levels
	PartitionLabels []string
}

// For returns what of m resolves source's entities.
func (m Mapping) For(source string) MappingFor {
	return MappingFor{Levels: m.Levels[source], PartitionLabels: m.PartitionLabels}
}

// NewMapping builds the mapping from the entities config: the preset, then Levels, then per-source overrides.
func NewMapping(e config.Entities) Mapping {
	preset := e.Preset
	if preset == "" {
		preset = DefaultPreset
	}
	m := Mapping{Preset: preset, Levels: map[string]config.Levels{}, PartitionLabels: e.PartitionLabels}
	for src, lv := range Presets[preset] {
		lv = override(lv, e.Levels)
		lv = override(lv, e.Sources[src])
		m.Levels[src] = lv
	}
	m.Levels[SourceAlerts] = override(union(m.Levels[SourceMetrics], m.Levels[SourceLoki]), e.Sources[SourceAlerts])
	return m
}

// union is a's labels at each level, then b's that a lacks.
func union(a, b config.Levels) config.Levels {
	add := func(x, y []string) []string {
		out := slices.Clone(x)
		for _, n := range y {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
		return out
	}
	return config.Levels{Scope: add(a.Scope, b.Scope), Group: add(a.Group, b.Group), Workload: add(a.Workload, b.Workload)}
}

func override(base, o config.Levels) config.Levels {
	if len(o.Scope) > 0 {
		base.Scope = o.Scope
	}
	if len(o.Group) > 0 {
		base.Group = o.Group
	}
	if len(o.Workload) > 0 {
		base.Workload = o.Workload
	}
	return base
}

// Ref is the label that set an entity level, and its value.
type Ref struct {
	Label string `json:"label,omitempty"`
	Value string `json:"value,omitempty"`
}

// Entity is where a series or stream comes from.
type Entity struct {
	Scope    Ref `json:"scope"`
	Group    Ref `json:"group"`
	Workload Ref `json:"workload"`
}

// Resolve returns the entity for labels from source. Levels with no label present are left empty.
func (m Mapping) Resolve(source string, labels map[string]string) Entity {
	lv := m.Levels[source]
	return Entity{Scope: first(lv.Scope, labels), Group: first(lv.Group, labels), Workload: first(lv.Workload, labels)}
}

func first(names []string, labels map[string]string) Ref {
	for _, n := range names {
		if v := labels[n]; v != "" {
			return Ref{Label: n, Value: v}
		}
	}
	return Ref{}
}

// String renders the entity as label=value pairs, such as host=web1/compose_project=shop/container_name=api.
// Labels are the entity's labels and their values, such as host and container_name, for the levels it has.
func (e Entity) Labels() map[string]string {
	out := map[string]string{}
	for _, r := range []Ref{e.Scope, e.Group, e.Workload} {
		if r.Label != "" {
			out[r.Label] = r.Value
		}
	}
	return out
}

func (e Entity) String() string {
	var parts []string
	for _, r := range []Ref{e.Scope, e.Group, e.Workload} {
		if r.Label != "" {
			parts = append(parts, r.Label+"="+r.Value)
		}
	}
	if len(parts) == 0 {
		return "(none)"
	}
	return strings.Join(parts, "/")
}

// AllLabels returns every label name a level list of the source uses.
func (m Mapping) AllLabels(source string) []string {
	lv := m.Levels[source]
	var out []string
	for _, n := range slices.Concat(lv.Scope, lv.Group, lv.Workload) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}
