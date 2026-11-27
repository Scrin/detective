package metricml

import (
	"reflect"
	"strings"
	"testing"
	"time"
	"unique"

	"github.com/Scrin/detective/internal/query"
)

// sensors are a bridge's temperature tags on one host, told apart by name and mac, all of one data format; with a
// tag missing its mac, and a lone series of another family.
func sensors(t *testing.T) *Detector {
	t.Helper()
	d := New(DefaultConfig(), compose(), nil)
	at := t0
	var batch []query.Series
	for _, ls := range []map[string]string{
		{"__name__": "tag_temperature", "host": "h1", "job": "bridge", "name": "Freezer", "mac": "F48A", "data_format": "5"},
		{"__name__": "tag_temperature", "host": "h1", "job": "bridge", "name": "Fridge", "mac": "F97C", "data_format": "5"},
		{"__name__": "tag_temperature", "host": "h1", "job": "bridge", "name": "Sauna", "data_format": "5"},
		{"__name__": "tag_temperature", "host": "h2", "job": "bridge", "name": "Balcony", "mac": "D944", "data_format": "5"},
		{"__name__": "home_state", "host": "h1", "job": "home", "entity": "sensor.door", "friendly_name": "Front door", "domain": "binary_sensor"},
		{"__name__": "home_state", "host": "h1", "job": "home", "entity": "sensor.lamp", "friendly_name": "Lamp", "domain": "switch"},
		{"__name__": "bridge_up", "host": "h1", "job": "bridge", "version": "1.2"},
	} {
		batch = append(batch, query.Series{Labels: ls, Points: []query.Point{{T: at, V: 1}}})
	}
	d.Ingest(batch)
	return d
}

// TestSeriesName: a series is named by the labels whose values differ from its family's other series on its entity:
// those with "name" in their name first, then by name; not the labels they all share, nor the entity's, nor ones it
// lacks; a series alone in its family on its entity has none, as has one alone on its host.
func TestSeriesName(t *testing.T) {
	d := sensors(t)
	name := func(ls map[string]string) []NameLabel {
		t.Helper()
		s := d.series[labelKey(ls, ls["__name__"])]
		if s == nil {
			t.Fatalf("no series %v", ls)
		}
		return d.nameOf(s)
	}
	for _, c := range []struct {
		labels map[string]string
		want   []NameLabel
	}{
		{
			map[string]string{"__name__": "tag_temperature", "host": "h1", "job": "bridge", "name": "Freezer", "mac": "F48A", "data_format": "5"},
			[]NameLabel{{"name", "Freezer"}, {"mac", "F48A"}},
		},
		{
			map[string]string{"__name__": "tag_temperature", "host": "h1", "job": "bridge", "name": "Sauna", "data_format": "5"},
			[]NameLabel{{"name", "Sauna"}},
		},
		{
			map[string]string{"__name__": "home_state", "host": "h1", "job": "home", "entity": "sensor.door", "friendly_name": "Front door", "domain": "binary_sensor"},
			[]NameLabel{{"friendly_name", "Front door"}, {"domain", "binary_sensor"}, {"entity", "sensor.door"}},
		},
		{map[string]string{"__name__": "tag_temperature", "host": "h2", "job": "bridge", "name": "Balcony", "mac": "D944", "data_format": "5"}, nil},
		{map[string]string{"__name__": "bridge_up", "host": "h1", "job": "bridge", "version": "1.2"}, nil},
	} {
		if got := name(c.labels); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s: name %v, want %v", c.labels["__name__"], c.labels["name"]+c.labels["friendly_name"], got, c.want)
		}
	}
}

// TestSustainedSummaryNames: a signal of one series names it in its summary, a few of its labels, a long value cut.
func TestSustainedSummaryNames(t *testing.T) {
	long := strings.Repeat("x", 60)
	g := Group{Family: "tag_temperature", Anomalous: []SeriesView{{
		Since: t0, Name: []NameLabel{{"name", "Freezer"}, {"mac", "F48A"}, {"room", "Kitchen"}, {"zone", "north"}},
	}}}
	s := newSignal(t0.Add(time.Hour), "id", g, WhySustained)
	if !strings.Contains(s.Summary, "one series of tag_temperature (name=Freezer mac=F48A room=Kitchen) on ") {
		t.Errorf("summary %q: want the series named by its first three labels", s.Summary)
	}
	g.Anomalous[0].Name = []NameLabel{{"name", long}}
	if s := newSignal(t0.Add(time.Hour), "id", g, WhySustained); !strings.Contains(s.Summary, `(name="`+strings.Repeat("x", maxNameValue-1)+`…")`) {
		t.Errorf("summary %q: want a long value cut at %d characters", s.Summary, maxNameValue)
	}
	g.Anomalous[0].Name = []NameLabel{{"friendly_name", "Hall window sensor"}, {"entity", "sensor.hall_window"}}
	if s := newSignal(t0.Add(time.Hour), "id", g, WhySustained); !strings.Contains(s.Summary, `(friendly_name="Hall window sensor" entity=sensor.hall_window)`) {
		t.Errorf("summary %q: want a value with spaces quoted, a plain one bare", s.Summary)
	}
	g.Anomalous[0].Name = nil
	if s := newSignal(t0.Add(time.Hour), "id", g, WhySustained); !strings.Contains(s.Summary, "one series of tag_temperature on ") {
		t.Errorf("summary %q: want no name for a series alone in its family", s.Summary)
	}
}

// TestNameAnomalous: the anomalous series of the groups an evaluation makes are named among their group's series in
// the shard, as the views name them.
func TestNameAnomalous(t *testing.T) {
	d := sensors(t)
	freezer := d.series[labelKey(map[string]string{"host": "h1", "job": "bridge", "name": "Freezer", "mac": "F48A", "data_format": "5"}, "tag_temperature")]
	var shard []*series
	for _, ss := range d.shards {
		shard = append(shard, ss...)
	}
	groups := map[unique.Handle[string]]*Group{freezer.group: {Anomalous: []SeriesView{{Key: freezer.key, src: freezer}}}}
	nameAnomalous(shard, groups)
	if got, want := groups[freezer.group].Anomalous[0].Name, d.nameOf(freezer); len(got) == 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("named %v, want %v as the views name it", got, want)
	}
}
