package redact

import (
	"regexp"
	"strings"
	"testing"
)

// TestMaskLabels: a named label's value is masked wherever it's written, quoted or not, in selectors, lists of labels,
// entities and JSON, with every matcher; not another label that ends in its name, nor what a value already masked
// holds; the same value gets the same placeholder.
func TestMaskLabels(t *testing.T) {
	r, err := New([]string{"email"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var counted []string
	r.Counted = func(m string) { counted = append(counted, m) }
	r.MaskLabels(map[string][]string{"friendly_name": nil, "entity": nil, "name": nil})
	ph := func(label, v string) string { return r.placeholder(label, v) }
	counted = nil
	for _, c := range []struct{ in, want string }{
		{
			`home_entity_available{domain="sensor", entity="sensor.johns_phone", friendly_name="John's phone"}`,
			`home_entity_available{domain="sensor", entity="` + ph("entity", "sensor.johns_phone") + `", friendly_name="` + ph("friendly_name", "John's phone") + `"}`,
		},
		{
			`{domain=sensor entity=sensor.johns_phone friendly_name="John's phone"} min 0, max 1`,
			`{domain=sensor entity=` + ph("entity", "sensor.johns_phone") + ` friendly_name="` + ph("friendly_name", "John's phone") + `"} min 0, max 1`,
		},
		{`[{"metric":{"friendly_name": "John's phone","job":"home"}}]`, `[{"metric":{"friendly_name": "` + ph("friendly_name", "John's phone") + `","job":"home"}}]`},
		{`sum by (job) (up{friendly_name=~"John.*", name!="Sauna"})`, `sum by (job) (up{friendly_name=~"` + ph("friendly_name", "John.*") + `", name!="` + ph("name", "Sauna") + `"})`},
		{`one series of tag_temperature (name=Freezer mac=F48A) on host=h1/job=bridge`, `one series of tag_temperature (name=` + ph("name", "Freezer") + ` mac=F48A) on host=h1/job=bridge`},
		{`entity host=h1/name=web/job=app`, `entity host=h1/name=` + ph("name", "web") + `/job=app`},
		{`friendly_name="say \"hi\" to john@example.com"`, `friendly_name="` + ph("friendly_name", `say \"hi\" to john@example.com`) + `"`},
		// Other labels that end in a masked one's name, and values that aren't there to mask, stay as they are.
		{`hostname=web1 k8s.pod.name=api first-name=x nickname="Bo"`, `hostname=web1 k8s.pod.name=api first-name=x nickname="Bo"`},
		{`name= friendly_name="unclosed`, `name= friendly_name="unclosed`},
		{`"friendly_name": 3`, `"friendly_name": 3`},
	} {
		if got := r.String(c.in); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.in, got, c.want)
		}
	}
	if !regexp.MustCompile(`^friendly_name_[0-9a-f]{4}$`).MatchString(ph("friendly_name", "x")) || ph("name", "a") == ph("name", "b") {
		t.Error("placeholders: want the label's name and four hex digits, one for each value")
	}
	if strings.Contains(strings.Join(counted, " "), "email") || !strings.Contains(strings.Join(counted, " "), "friendly_name") {
		t.Errorf("counted %v: want the labels, and no email inside a masked value", counted)
	}

	none, _ := New(nil, nil)
	if s := `{friendly_name="John's phone"}`; none.MaskLabels(nil).String(s) != s {
		t.Error("without labels to mask, a label's value was masked")
	}
}

// TestLabel: a value listed as a masked label's gets the placeholder it gets written beside its label; any other is
// left as it is, also by no redactor.
func TestLabel(t *testing.T) {
	r, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.MaskLabels(map[string][]string{"friendly_name": nil, "name": {"bridge"}})
	if got, want := r.Label("home", "friendly_name", "John's phone"), r.placeholder("friendly_name", "John's phone"); got != want ||
		r.String(`friendly_name="John's phone"`) != `friendly_name="`+want+`"` {
		t.Errorf("Label %s: want %s, as String writes it", got, want)
	}
	if r.Label("app", "domain", "sensor") != "sensor" || (*Redactor)(nil).Label("", "friendly_name", "x") != "x" {
		t.Error("a label not masked, or no redactor: want the value as it is")
	}
	if r.Label("app", "name", "orders") != "orders" || r.Label("bridge", "name", "Sauna") == "Sauna" || r.Label("", "name", "Sauna") == "Sauna" {
		t.Error("a label masked in one job: want it masked there and where the job isn't known, and not in another job")
	}
}

// TestMaskLabelsByJob: a label masked in some jobs is masked where the job label beside it, in the same braces or else
// on the same line, is one of them, or where there's none; not in another job's series.
func TestMaskLabelsByJob(t *testing.T) {
	r, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.MaskLabels(map[string][]string{"name": {"bridge"}, "entity": {"home"}})
	ph := func(label, v string) string { return r.placeholder(label, v) }
	for _, c := range []struct{ in, want string }{
		// A selector each, on one line: the bridge's name masked, the app's kept.
		{
			`tag_temperature{job="bridge", name="Sauna"} and cache_hits{job="app", name="orders"}`,
			`tag_temperature{job="bridge", name="` + ph("name", "Sauna") + `"} and cache_hits{job="app", name="orders"}`,
		},
		// A list of labels, as a tool's result writes it, and JSON.
		{`{entity=sensor.johns_phone job=home} min 0`, `{entity=` + ph("entity", "sensor.johns_phone") + ` job=home} min 0`},
		{`{entity=lb-1 job=haproxy} min 0`, `{entity=lb-1 job=haproxy} min 0`},
		{`{"metric":{"job":"home","entity":"sensor.door"}}`, `{"metric":{"job":"home","entity":"` + ph("entity", "sensor.door") + `"}}`},
		// No braces: the line gives the job, as a signal's summary does with its entity, or gives none.
		{
			`one series of tag_temperature (name=Sauna) on host=h1/job=bridge` + "\n" + `one series of cache_hits (name=orders) on host=h1/job=app`,
			`one series of tag_temperature (name=` + ph("name", "Sauna") + `) on host=h1/job=bridge` + "\n" + `one series of cache_hits (name=orders) on host=h1/job=app`,
		},
		{`by name: name=Sauna`, `by name: name=` + ph("name", "Sauna")},
		// A regex matcher on job says nothing about which job a series is in.
		{`up{job=~"app|web", name="orders"}`, `up{job=~"app|web", name="` + ph("name", "orders") + `"}`},
	} {
		if got := r.String(c.in); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.in, got, c.want)
		}
	}
}
