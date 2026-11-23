package suppress_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/suppress"
)

// TestSuggest: a problem with two findings marked noise and none useful or of the wrong cause gets the narrowest
// rules that hold back its candidates marked noise, every signal of them, the signals that only joined by alongside
// rules, as YAML that parses back into working rules with names of their own; one with one noise label is almost
// there; a useful or wrong-cause label, or rules that already cover it, mean no suggestion; and each configured rule
// says whether it works and what it held back.
func TestSuggest(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	media := ent("n1.example.com", "matrix", "media-repo")
	dev := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "dev1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	web := ent("web1", "shop", "api")
	var cands []correlate.Candidate
	var finds []finding.Finding
	addAll := func(id string, sigs []detect.Signal, critical bool, at time.Time, verdict, feedback string, suppressed *correlate.Suppression) {
		sigs = slices.Clone(sigs)
		for i := range sigs {
			sigs[i].ID, sigs[i].Start = sigs[i].Detector+"/"+sigs[i].Name+"/"+sigs[i].Entity.String(), at
		}
		c := correlate.Candidate{ID: id, Fingerprint: sigs[0].ID, Start: at, Signals: sigs, Critical: critical, Suppressed: suppressed}
		cands = append(cands, c)
		if verdict == "" {
			return
		}
		f := finding.New(c, &agent.Case{Candidate: id, Verdict: &agent.Verdict{Verdict: verdict, Severity: "warning", Confidence: "high", Title: id + " title"}})
		f.Feedback = feedback
		if feedback == finding.Noise {
			f.FeedbackNote = "nothing to do"
		}
		finds = append(finds, f)
	}
	add := func(id string, s detect.Signal, at time.Time, verdict, feedback string, suppressed *correlate.Suppression) {
		addAll(id, []detect.Signal{s}, false, at, verdict, feedback, suppressed)
	}
	tmpl := detect.Signal{Detector: "template", Name: "rate/2150", Entity: media}
	add("media@1", tmpl, now.Add(-72*time.Hour), "expected", finding.Noise, nil)
	add("media@2", tmpl, now.Add(-24*time.Hour), "expected", finding.Noise, nil)
	cpu := detect.Signal{Detector: "deviation", Name: "node_cpu", Entity: dev}
	add("cpu@1", cpu, now.Add(-48*time.Hour), "anomaly", finding.Noise, nil)
	add("cpu@2", cpu, now.Add(-12*time.Hour), "expected", finding.Noise, nil)
	add("cpu@3", cpu, now.Add(-6*time.Hour), "expected", "", nil)
	api := detect.Signal{Detector: "deviation", Name: "api_errors", Entity: web}
	add("api@1", api, now.Add(-48*time.Hour), "anomaly", finding.Noise, nil)
	add("api@2", api, now.Add(-12*time.Hour), "anomaly", finding.Noise, nil)
	add("api@3", api, now.Add(-6*time.Hour), "anomaly", finding.WrongCause, nil)
	disk := detect.Signal{Detector: "saturation", Name: "disk", Entity: web}
	add("disk@1", disk, now.Add(-12*time.Hour), "anomaly", finding.Noise, nil)
	lat := detect.Signal{Detector: "shift", Name: "latency", Entity: web}
	add("lat@1", lat, now.Add(-48*time.Hour), "anomaly", finding.Noise, nil)
	add("lat@2", lat, now.Add(-12*time.Hour), "anomaly", finding.Noise, &correlate.Suppression{Rule: "latency", Action: "quiet"})
	finds[len(finds)-1].Suppressed = &correlate.Suppression{Rule: "latency", Action: "quiet"}
	add("held@1", lat, now.Add(-3*time.Hour), "", "", &correlate.Suppression{Rule: "latency", Action: "quiet"})
	// The queue's candidates had other signals join them: the queue's age; a database's log template; the latency the
	// latency rule covers already; and a learned model's join-only signal, which needs no rule. The newer one was
	// critical, and opened with another detector's view of the queue's depth, so the older one's opener joined it.
	worker := ent("worker1", "shop", "worker")
	pg := ent("db1", "shop", "postgres")
	depth := detect.Signal{Detector: "deviation", Name: "queue_depth", Entity: worker}
	age := detect.Signal{Detector: "deviation", Name: "queue_age", Entity: worker}
	pgt := detect.Signal{Detector: "template", Name: "rate/77", Entity: pg}
	ml := detect.Signal{Detector: "metricml", Name: "queue_bytes", Entity: worker, JoinOnly: true}
	shifted := detect.Signal{Detector: "shift", Name: "queue_depth", Entity: worker}
	addAll("queue@1", []detect.Signal{depth, pgt, ml}, false, now.Add(-30*time.Hour), "anomaly", finding.Noise, nil)
	addAll("queue@2", []detect.Signal{shifted, depth, age, lat}, true, now.Add(-8*time.Hour), "anomaly", finding.Noise, nil)

	cfg, err := config.Parse([]byte(`timezone: UTC
suppress:
  - { name: latency, signal: { name: latency }, entity: { host: web1 }, action: quiet, until: '2026-12-31', reason: known }
  - { name: soon, template: 9, action: quiet, until: '2026-11-25', reason: known }
  - { name: node_cpu-dev1, template: 8, action: quiet, until: '2026-11-20', reason: 'ended, and its name taken' }
`), ".")
	if err != nil {
		t.Fatal(err)
	}
	rep := suppress.Suggest(cfg.Suppress, finds, cands, now, time.UTC)

	if len(rep.Rules) != 3 || rep.Rules[0].State != "working" || rep.Rules[0].Candidates != 2 || rep.Rules[0].Quieted != 1 ||
		!rep.Rules[0].Last.Equal(now.Add(-3*time.Hour)) || rep.Rules[1].State != "ending" || rep.Rules[2].State != "ended" {
		t.Errorf("rules %+v", rep.Rules)
	}
	if len(rep.Suggestions) != 3 {
		t.Fatalf("suggestions %+v, want the media template's, the dev box's CPU and the queue's", rep.Suggestions)
	}
	byTitle := map[string]suppress.Suggestion{}
	for _, s := range rep.Suggestions {
		byTitle[s.Title] = s
	}
	covers := func(s suppress.Suggestion) []string {
		var out []string
		for _, r := range s.Rules {
			out = append(out, r.Name+": "+r.Covers)
		}
		return out
	}
	m, c, q := byTitle["media@2 title"], byTitle["cpu@2 title"], byTitle["queue@2 title"]
	if m.Action != "skip_triage" || !slices.Equal(covers(m), []string{"template-2150-media-repo: log template 2150 on compose_project=matrix, container_name=media-repo, host=n1.example.com"}) ||
		len(m.Findings) != 2 || m.Findings[0].Note != "nothing to do" || m.Critical != 0 || m.Existing != nil {
		t.Errorf("the media template's suggestion %+v", m)
	}
	// The configured rule named node_cpu-dev1 has ended, but its name is taken.
	if c.Action != "quiet" || !slices.Equal(covers(c), []string{"node_cpu-dev1-2: deviation's node_cpu on host=dev1, job=node"}) || len(c.Findings) != 3 {
		t.Errorf("the dev box's suggestion %+v: want quiet, for the anomaly verdict among them", c)
	}
	if !slices.Equal(covers(q), []string{
		"queue_depth-worker: queue_depth on compose_project=shop, container_name=worker, host=worker1",
		"queue_age-worker: deviation's queue_age on compose_project=shop, container_name=worker, host=worker1, only alongside another rule's signals",
		"template-77-postgres: log template 77 on compose_project=shop, container_name=postgres, host=db1, only alongside another rule's signals",
	}) || !slices.Equal(q.Existing, []string{"latency"}) || q.Critical != 1 || q.Rules[0].Alongside || !q.Rules[1].Alongside || !q.Rules[2].Alongside {
		t.Errorf("the queue's suggestion %+v: want a rule for the queue's openers by itself, alongside ones for the queue's age and the database's template, with the latency rule there already, and one critical", q)
	}

	// The suggestions parse back, all of them with the configured rules, as rules that work for 30 days and hold back
	// every candidate marked noise; a critical one, once a person adds critical: true.
	all := "timezone: UTC\nsuppress:\n"
	for _, s := range rep.Suggestions {
		t.Logf("%s:\n%s", s.Title, s.YAML)
		all += s.YAML
	}
	parsed, err := config.Parse([]byte(all), ".")
	if err != nil {
		t.Fatalf("the suggestions don't parse together:\n%s\n%v", all, err)
	}
	for _, r := range parsed.Suppress {
		if !r.End.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)) || r.Until != "2026-12-23" {
			t.Errorf("%s ends %v", r.Name, r.End)
		}
	}
	withSuggested := suppress.New(append(slices.Clone(cfg.Suppress), parsed.Suppress...))
	for _, s := range rep.Suggestions {
		for _, e := range s.Findings {
			id, _, _ := strings.Cut(e.Title, " ")
			for _, cd := range cands {
				if cd.ID != id || e.Feedback != finding.Noise {
					continue
				}
				if got := suppress.New(cfg.Suppress).Candidate(cd, now); got != nil {
					t.Errorf("%s is held back without the suggestion", id)
				}
				cd.Critical = false
				if got := withSuggested.Candidate(cd, now); got == nil {
					t.Errorf("%s, marked noise, isn't held back by the rules suggested for it:\n%s", id, s.YAML)
				}
			}
		}
	}
	// A signal that only joined the queue's problem isn't held back alone, nor marked as known noise elsewhere.
	pgt.ID, pgt.Start = "template/rate/77/db1", now
	if got := withSuggested.Candidate(correlate.Candidate{Signals: []detect.Signal{pgt}}, now); got != nil {
		t.Errorf("the database's template alone is held back by %s", got.Rule)
	}
	if r := withSuggested.Signal(pgt, now); r != nil {
		t.Errorf("the database's template is known noise by %s", r.Name)
	}
	if len(rep.Almost) != 1 || rep.Almost[0].Title != "disk@1 title" {
		t.Errorf("almost %+v, want the disk's one noise label", rep.Almost)
	}
}
