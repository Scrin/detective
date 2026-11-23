package suppress_test

import (
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/suppress"
)

var t0 = time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)

func ent(host, project, container string) inventory.Entity {
	e := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: host}}
	if project != "" {
		e.Group = inventory.Ref{Label: "compose_project", Value: project}
	}
	if container != "" {
		e.Workload = inventory.Ref{Label: "container_name", Value: container}
	}
	return e
}

func rules(t *testing.T, yaml string) *suppress.Rules {
	t.Helper()
	cfg, err := config.Parse([]byte("timezone: UTC\nsuppress:\n"+yaml), ".")
	if err != nil {
		t.Fatal(err)
	}
	return suppress.New(cfg.Suppress)
}

// TestSignal: a rule matches a log template by its ID, or a signal by detector and name, on the entities its labels
// pick, exactly or by a regular expression, and only until its end.
func TestSignal(t *testing.T) {
	media := ent("n.example.com", "matrix", "media-repo")
	rs := rules(t, `
  - { name: media, template: 2150, entity: { container_name: media-repo }, action: skip_triage, until: 2026-12-31, reason: known }
  - name: dev
    signal: { detector: deviation, name: [node_cpu, node_memory] }
    entity: { host: "=~dev\\..+" }
    action: quiet
    until: 2026-12-31
    reason: a sandbox
  - { name: old, signal: { name: disk }, action: quiet, until: 2026-11-22, reason: known }
`)
	dev := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "dev.example.com"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	for _, tc := range []struct {
		name string
		s    detect.Signal
		want string
	}{
		{"the template, rate", detect.Signal{Detector: "template", Name: "rate/2150", Entity: media}, "media"},
		{"the template, new", detect.Signal{Detector: "template", Name: "new/2150", Entity: media}, "media"},
		{"another template", detect.Signal{Detector: "template", Name: "rate/21500", Entity: media}, ""},
		{"the template elsewhere", detect.Signal{Detector: "template", Name: "rate/2150", Entity: ent("n.example.com", "matrix", "synapse")}, ""},
		{"the dev box's CPU", detect.Signal{Detector: "deviation", Name: "node_cpu", Entity: dev}, "dev"},
		{"another detector's", detect.Signal{Detector: "shift", Name: "node_cpu", Entity: dev}, ""},
		{"another host's", detect.Signal{Detector: "deviation", Name: "node_cpu", Entity: ent("web.example.com", "", "")}, ""},
		{"an expired rule's", detect.Signal{Detector: "saturation", Name: "disk", Entity: dev}, ""},
	} {
		got := ""
		if r := rs.Signal(tc.s, t0); r != nil {
			got = r.Name
		}
		if got != tc.want {
			t.Errorf("%s: rule %q, want %q", tc.name, got, tc.want)
		}
	}
	if exp := rs.Expired(t0); len(exp) != 1 || exp[0].Name != "old" {
		t.Errorf("expired %+v, want old's", exp)
	}
	if r := rs.Signal(detect.Signal{Detector: "deviation", Name: "node_cpu", Entity: dev}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); r != nil {
		t.Errorf("after its end, %s still matches", r.Name)
	}
}

// TestWholeEntity: a rule with entity labels and no template or names matches every signal on what they pick,
// of any detector, or only of its detector when it gives one; and says so in words.
func TestWholeEntity(t *testing.T) {
	rs := rules(t, `
  - { name: dev-box, entity: { host: dev1 }, action: quiet, until: 2026-12-31, reason: a sandbox }
  - { name: web-ml, signal: { detector: metricml }, entity: { host: web1 }, action: quiet, until: 2026-12-31, reason: known }
`)
	dev := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "dev1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	web := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	for _, tc := range []struct {
		name string
		s    detect.Signal
		want string
	}{
		{"the dev box's CPU", detect.Signal{Detector: "deviation", Name: "node_cpu", Entity: dev}, "dev-box"},
		{"a learned family on it", detect.Signal{Detector: "metricml", Name: "node_disk_written_bytes_total", Entity: dev}, "dev-box"},
		{"a log template on it", detect.Signal{Detector: "template", Name: "rate/7", Entity: ent("dev1", "", "app")}, "dev-box"},
		{"web1's learned family", detect.Signal{Detector: "metricml", Name: "node_cpu_seconds_total", Entity: web}, "web-ml"},
		{"web1's CPU deviation", detect.Signal{Detector: "deviation", Name: "node_cpu", Entity: web}, ""},
	} {
		got := ""
		if r := rs.Signal(tc.s, t0); r != nil {
			got = r.Name
		}
		if got != tc.want {
			t.Errorf("%s: rule %q, want %q", tc.name, got, tc.want)
		}
	}
	cfg, err := config.Parse([]byte(`timezone: UTC
suppress:
  - { name: dev-box, entity: { host: dev1 }, action: quiet, until: 2026-12-31, reason: a sandbox }
  - { name: web-ml, signal: { detector: metricml }, entity: { host: web1 }, action: quiet, until: 2026-12-31, reason: known }
  - { name: media, template: 2150, action: quiet, until: 2026-12-31, reason: known }
  - { name: cpu, signal: { detector: deviation, name: [node_cpu, node_load] }, entity: { host: web1, job: node }, action: quiet, until: 2026-12-31, reason: known }
  - { name: pg, template: 41, entity: { host: db1 }, alongside: true, action: quiet, until: 2026-12-31, reason: joined }
`), ".")
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{
		"every signal on host=dev1", "every metricml signal on host=web1", "log template 2150, anywhere",
		"deviation's node_cpu, node_load on host=web1, job=node", "log template 41 on host=db1, only alongside another rule's signals",
	} {
		if got := cfg.Suppress[i].Covers(); got != want {
			t.Errorf("%s covers %q, want %q", cfg.Suppress[i].Name, got, want)
		}
	}
}

// TestCandidate: a candidate is suppressed only when every signal that can open one matches a rule, one of them by
// itself; the mildest action wins; a join-only signal doesn't count; an alongside rule holds its signal back only
// next to another rule's; and a critical candidate needs a rule that says critical.
func TestCandidate(t *testing.T) {
	media := ent("n.example.com", "matrix", "media-repo")
	rs := rules(t, `
  - { name: media, template: 2150, action: skip_triage, until: 2026-12-31, reason: known }
  - { name: media-cpu, signal: { name: container_cpu }, action: quiet, until: 2026-12-31, reason: known }
`)
	tmpl := detect.Signal{ID: "template/rate/2150/m", Detector: "template", Name: "rate/2150", Entity: media, Start: t0, Score: 9}
	cpu := detect.Signal{ID: "deviation/container_cpu/m", Detector: "deviation", Name: "container_cpu", Entity: media, Start: t0.Add(time.Minute), Score: 3}
	mem := detect.Signal{ID: "deviation/container_memory/m", Detector: "deviation", Name: "container_memory", Entity: media, Start: t0.Add(time.Minute)}
	ml := detect.Signal{ID: "metricml/x/m", Detector: "metricml", Name: "x", Entity: media, Start: t0, JoinOnly: true}
	for _, tc := range []struct {
		name string
		c    correlate.Candidate
		want *correlate.Suppression
	}{
		{"the template alone", correlate.Candidate{Signals: []detect.Signal{tmpl}}, &correlate.Suppression{Rule: "media", Action: "skip_triage", Reason: "known"}},
		{"with a join-only signal", correlate.Candidate{Signals: []detect.Signal{tmpl, ml}}, &correlate.Suppression{Rule: "media", Action: "skip_triage", Reason: "known"}},
		{"with another rule's quiet signal", correlate.Candidate{Signals: []detect.Signal{tmpl, cpu}}, &correlate.Suppression{Rule: "media-cpu", Action: "quiet", Reason: "known"}},
		{"with a signal no rule matches", correlate.Candidate{Signals: []detect.Signal{tmpl, mem}}, nil},
		{"critical", correlate.Candidate{Signals: []detect.Signal{tmpl}, Critical: true}, nil},
	} {
		got := rs.Candidate(tc.c, t0)
		if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	// An alongside rule holds its signal back only next to a signal a rule matches by itself; it never marks the
	// signal as known noise, and the rule by itself names the suppression, of equal actions.
	along := rules(t, `
  - { name: media, template: 2150, action: quiet, until: 2026-12-31, reason: known }
  - { name: media-mem, signal: { name: container_memory }, alongside: true, action: quiet, until: 2026-12-31, reason: joined media's }
`)
	for _, tc := range []struct {
		name string
		c    correlate.Candidate
		want *correlate.Suppression
	}{
		{"next to the template", correlate.Candidate{Signals: []detect.Signal{tmpl, mem}}, &correlate.Suppression{Rule: "media", Action: "quiet", Reason: "known"}},
		{"its signal first, the template joining it", correlate.Candidate{Signals: []detect.Signal{mem, tmpl}}, &correlate.Suppression{Rule: "media", Action: "quiet", Reason: "known"}},
		{"its signal alone", correlate.Candidate{Signals: []detect.Signal{mem}}, nil},
		{"its signal with a join-only one", correlate.Candidate{Signals: []detect.Signal{mem, ml}}, nil},
		{"next to a signal no rule matches", correlate.Candidate{Signals: []detect.Signal{mem, cpu}}, nil},
	} {
		got := along.Candidate(tc.c, t0)
		if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("alongside, %s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if r := along.Signal(mem, t0); r != nil {
		t.Errorf("the alongside rule %s marks its signal as known noise", r.Name)
	}
	if r := along.Covering(mem, t0); r == nil || r.Name != "media-mem" {
		t.Errorf("covering %+v, want media-mem", r)
	}

	crit := rules(t, "  - { name: media, template: 2150, action: quiet, until: 2026-12-31, reason: known, critical: true }\n")
	if got := crit.Candidate(correlate.Candidate{Signals: []detect.Signal{tmpl}, Critical: true}, t0); got == nil {
		t.Error("a critical candidate under a rule that says critical: not suppressed")
	}
	if got := (*suppress.Rules)(nil).Candidate(correlate.Candidate{Signals: []detect.Signal{tmpl}}, t0); got != nil {
		t.Errorf("no rules: %+v", got)
	}
}
