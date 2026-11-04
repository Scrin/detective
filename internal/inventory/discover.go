package inventory

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/source/tempo"
)

// discoverWindow is how much recent data discovery looks at. Index-only queries over it are cheap.
const discoverWindow = time.Hour

// metricAnchors are the series discovery reads metric entities from: scrape targets and containers.
const metricAnchors = `{__name__=~"up|container_cpu_usage_seconds_total|kube_pod_container_info"}`

// partitionCandidates are labels that commonly mark HA replicas or zones rather than distinct entities.
var partitionCandidates = []string{"cluster", "availability_zone", "__replica__", "prometheus_replica", "replica"}

// Discovery is what discover found.
type Discovery struct {
	Preset          string
	PresetReason    string
	PartitionLabels []string
	Mapping         Mapping
	// Labels are the label names seen per source.
	Labels map[string][]string
	// Entities are the distinct entities seen per source.
	Entities map[string][]Entity
	// Unplaced are series or streams per source that map to neither a group nor a workload.
	Unplaced map[string][]map[string]string
	Report   *report.Report
}

// Sources are the clients discovery reads from. Any may be nil.
type Sources struct {
	Loki  *loki.Client
	Prom  *prom.Client
	Tempo *tempo.Client
}

// NewSources builds clients for the configured endpoints.
func NewSources(eps *conn.Endpoints) (Sources, error) {
	var s Sources
	if eps.Loki != nil {
		s.Loki = loki.New(eps.Loki)
	}
	if eps.Prometheus != nil {
		c, err := prom.New(eps.Prometheus)
		if err != nil {
			return s, err
		}
		s.Prom = c
	}
	if eps.Tempo != nil {
		s.Tempo = tempo.New(eps.Tempo)
	}
	return s, nil
}

// Discover lists label names and entities from each source over the last hour before now, picks the closest
// preset, and flags entities that don't line up across sources.
func Discover(ctx context.Context, src Sources, now time.Time) (*Discovery, error) {
	d := &Discovery{Labels: map[string][]string{}, Entities: map[string][]Entity{}, Unplaced: map[string][]map[string]string{}}
	start := now.Add(-discoverWindow)

	if src.Loki != nil {
		names, err := src.Loki.Labels(ctx, start, now)
		if err != nil {
			return nil, fmt.Errorf("loki: %w", err)
		}
		d.Labels[SourceLoki] = names
	}
	if src.Prom != nil {
		names, _, _, err := src.Prom.LabelNames(ctx, nil, start, now)
		if err != nil {
			return nil, fmt.Errorf("prometheus: %w", err)
		}
		for _, n := range names {
			d.Labels[SourceMetrics] = append(d.Labels[SourceMetrics], string(n))
		}
	}
	if src.Tempo != nil {
		scopes, err := src.Tempo.Tags(ctx, "resource", start, now)
		if err != nil {
			return nil, fmt.Errorf("tempo: %w", err)
		}
		for _, s := range scopes {
			d.Labels[SourceTraces] = append(d.Labels[SourceTraces], s.Tags...)
		}
	}
	if len(d.Labels) == 0 {
		return nil, fmt.Errorf("no sources configured")
	}

	d.Preset, d.PresetReason = choosePreset(d.Labels)
	d.PartitionLabels = choosePartitions(d.Preset, d.Labels)
	d.Mapping = NewMapping(config.Entities{Preset: d.Preset, PartitionLabels: d.PartitionLabels})

	if src.Loki != nil {
		if err := d.lokiEntities(ctx, src.Loki, start, now); err != nil {
			return nil, fmt.Errorf("loki: %w", err)
		}
	}
	if src.Prom != nil {
		if err := d.metricEntities(ctx, src.Prom, now); err != nil {
			return nil, fmt.Errorf("prometheus: %w", err)
		}
	}
	if src.Tempo != nil {
		services, err := src.Tempo.TagValues(ctx, "resource.service.name", start, now)
		if err != nil {
			return nil, fmt.Errorf("tempo: %w", err)
		}
		for _, s := range services {
			d.Entities[SourceTraces] = append(d.Entities[SourceTraces], Entity{Workload: Ref{Label: "service.name", Value: s}})
		}
	}
	d.Report = d.buildReport()
	return d, nil
}

// choosePreset picks the preset whose distinctive labels are present.
func choosePreset(labels map[string][]string) (string, string) {
	has := func(names ...string) []string {
		var found []string
		for _, n := range names {
			for _, src := range []string{SourceLoki, SourceMetrics} {
				if slices.Contains(labels[src], n) && !slices.Contains(found, n) {
					found = append(found, n)
				}
			}
		}
		return found
	}
	if k := has("namespace", "pod"); len(k) == 2 {
		return "kubernetes", "namespace and pod labels found"
	}
	if c := has("compose_project", "compose_service", "container_name", "host"); len(c) > 0 {
		return "compose", strings.Join(c, ", ") + " labels found"
	}
	return "prometheus", "no Kubernetes or Compose labels found"
}

func choosePartitions(preset string, labels map[string][]string) []string {
	var out []string
	for _, n := range partitionCandidates {
		if n == "cluster" && preset != "compose" {
			continue // it's the scope level in the other presets
		}
		for _, src := range []string{SourceLoki, SourceMetrics} {
			if slices.Contains(labels[src], n) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

func (d *Discovery) lokiEntities(ctx context.Context, cl *loki.Client, start, end time.Time) error {
	var matchers []string
	for _, n := range d.Mapping.AllLabels(SourceLoki) {
		if slices.Contains(d.Labels[SourceLoki], n) {
			matchers = append(matchers, fmt.Sprintf(`{%s=~".+"}`, n))
		}
	}
	if len(matchers) == 0 {
		return nil
	}
	streams, err := cl.Series(ctx, matchers, start, end)
	if err != nil {
		return err
	}
	d.add(SourceLoki, streams)
	return nil
}

func (d *Discovery) metricEntities(ctx context.Context, cl *prom.Client, now time.Time) error {
	var by []string
	for _, n := range d.Mapping.AllLabels(SourceMetrics) {
		if slices.Contains(d.Labels[SourceMetrics], n) {
			by = append(by, n)
		}
	}
	if len(by) == 0 {
		return nil
	}
	v, _, _, err := cl.Query(ctx, fmt.Sprintf("group by (%s) (%s)", strings.Join(by, ", "), metricAnchors), now)
	if err != nil {
		return err
	}
	vec, _ := v.(model.Vector)
	sets := make([]map[string]string, 0, len(vec))
	for _, s := range vec {
		m := map[string]string{}
		for k, val := range s.Metric {
			m[string(k)] = string(val)
		}
		sets = append(sets, m)
	}
	d.add(SourceMetrics, sets)
	return nil
}

func (d *Discovery) add(source string, sets []map[string]string) {
	seen := map[Entity]bool{}
	for _, ls := range sets {
		e := d.Mapping.Resolve(source, ls)
		if e.Group.Label == "" && e.Workload.Label == "" {
			d.Unplaced[source] = append(d.Unplaced[source], ls)
		}
		if !seen[e] {
			seen[e] = true
			d.Entities[source] = append(d.Entities[source], e)
		}
	}
	sort.Slice(d.Entities[source], func(i, j int) bool { return d.Entities[source][i].String() < d.Entities[source][j].String() })
}

func (d *Discovery) buildReport() *report.Report {
	rep := &report.Report{Noun: "source"}
	for _, src := range []string{SourceLoki, SourceMetrics, SourceTraces} {
		if _, ok := d.Labels[src]; !ok {
			continue
		}
		sec := &report.Section{Name: src}
		ents := d.Entities[src]
		sec.Add(report.Item{Name: "labels", Status: report.Info, Detail: fmt.Sprintf("%d in the last hour", len(d.Labels[src]))})
		sec.Add(report.Item{Name: "entities", Status: report.Info, Detail: summarise(ents)})
		if len(ents) > 0 {
			ex := make([]string, 0, 3)
			for _, e := range sample(ents, 3) {
				ex = append(ex, e.String())
			}
			sec.Add(report.Item{Name: "examples", Status: report.Info, Detail: strings.Join(ex, "; ")})
		}
		if u := d.Unplaced[src]; len(u) > 0 {
			sec.Add(report.Item{
				Name: "unplaced", Status: report.Warn, Detail: fmt.Sprintf("%d series or streams have no group or workload label, such as %s", len(u), labelString(u[0])),
				Hint: "add the label that names their workload to entities.sources." + src + ".workload",
			})
		}
		rep.Sections = append(rep.Sections, sec)
	}
	if cross := d.crossSource(); len(cross.Steps) > 0 {
		rep.Sections = append(rep.Sections, cross)
	}
	return rep
}

// crossSource flags workloads and scopes that appear in one source but not another, which usually means the same
// thing is labelled differently, such as a short hostname in logs and a fully qualified one in metrics.
func (d *Discovery) crossSource() *report.Section {
	sec := &report.Section{Name: "across sources", Uncounted: true}
	values := func(src string, level func(Entity) Ref) []string {
		var out []string
		for _, e := range d.Entities[src] {
			if v := level(e).Value; v != "" && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		sort.Strings(out)
		return out
	}
	scope := func(e Entity) Ref { return e.Scope }
	workload := func(e Entity) Ref { return e.Workload }

	if len(d.Entities[SourceLoki]) > 0 && len(d.Entities[SourceMetrics]) > 0 {
		ls, ms := values(SourceLoki, scope), values(SourceMetrics, scope)
		for _, pair := range nearDuplicates(ls, ms) {
			sec.Add(report.Item{
				Name: "scope", Status: report.Warn, Detail: fmt.Sprintf("%q in logs looks like %q in metrics", pair[0], pair[1]),
				Hint: "relabel one side so the same host has the same value everywhere",
			})
		}
		if only := minus(ls, ms); len(only) > 0 {
			sec.Add(report.Item{Name: "scope", Status: report.Info, Detail: "in logs only: " + limit(only, 10)})
		}
		if only := minus(ms, ls); len(only) > 0 {
			sec.Add(report.Item{Name: "scope", Status: report.Info, Detail: "in metrics only: " + limit(only, 10)})
		}
	}
	if len(d.Entities[SourceTraces]) > 0 {
		known := append(values(SourceLoki, workload), values(SourceMetrics, workload)...)
		if only := minus(values(SourceTraces, workload), known); len(only) > 0 {
			sec.Add(report.Item{
				Name: "workload", Status: report.Info, Detail: "services in traces only: " + limit(only, 10),
				Hint: "if these are workloads in logs or metrics under other names, align service.name with them",
			})
		}
	}
	return sec
}

// nearDuplicates pairs values from a and b that differ only by case, a domain suffix, or punctuation. Some devices
// strip the dots from their own hostname, so ap.example.com in metrics is apexamplecom in their syslog.
func nearDuplicates(a, b []string) [][2]string {
	short := func(s string) string {
		s = strings.ToLower(s)
		if i := strings.IndexByte(s, '.'); i > 0 {
			s = s[:i]
		}
		return s
	}
	bare := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, s)
	}
	var out [][2]string
	for _, x := range a {
		if slices.Contains(b, x) {
			continue
		}
		for _, y := range b {
			if !slices.Contains(a, y) && (short(x) == short(y) || bare(x) == bare(y)) {
				out = append(out, [2]string{x, y})
			}
		}
	}
	return out
}

func minus(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func limit(s []string, n int) string {
	if len(s) <= n {
		return strings.Join(s, ", ")
	}
	return strings.Join(s[:n], ", ") + fmt.Sprintf(" and %d more", len(s)-n)
}

func summarise(ents []Entity) string {
	scopes, groups, workloads := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, e := range ents {
		scopes[e.Scope.Value] = true
		groups[e.Group.Value] = true
		workloads[e.Workload.Value] = true
	}
	delete(scopes, "")
	delete(groups, "")
	delete(workloads, "")
	return fmt.Sprintf("%d (%d scopes, %d groups, %d workloads)", len(ents), len(scopes), len(groups), len(workloads))
}

func sample(ents []Entity, n int) []Entity {
	if len(ents) <= n {
		return ents
	}
	return ents[:n]
}

func labelString(ls map[string]string) string {
	keys := make([]string, 0, len(ls))
	for k := range ls {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, ls[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// WriteEntities lists every entity found, per source.
func (d *Discovery) WriteEntities(w io.Writer) error {
	var b strings.Builder
	for _, src := range []string{SourceLoki, SourceMetrics, SourceTraces} {
		for _, e := range d.Entities[src] {
			fmt.Fprintf(&b, "%-8s %s\n", src, e)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// WriteConfig writes the entities section discovery suggests.
func (d *Discovery) WriteConfig(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "entities:\n  preset: %s    # %s\n", d.Preset, d.PresetReason)
	if len(d.PartitionLabels) > 0 {
		fmt.Fprintf(&b, "  partition_labels: [%s]    # replica or zone labels: kept on evidence, don't split entities\n", strings.Join(d.PartitionLabels, ", "))
	}
	if len(d.Unplaced) > 0 {
		b.WriteString("  # Some series or streams have no group or workload label; see above. Override a source's lists like this:\n")
		b.WriteString("  # sources:\n")
		for _, src := range []string{SourceLoki, SourceMetrics} {
			if len(d.Unplaced[src]) > 0 {
				fmt.Fprintf(&b, "  #   %s: { workload: [%s, <label>] }\n", src, strings.Join(d.Mapping.Levels[src].Workload, ", "))
			}
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
