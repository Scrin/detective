package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
)

// TestLabelsWrittenToMask: labels written for the LLM quote a value that isn't a plain word, so a label masked by name
// is masked whole, spaces and all, and the other labels stay.
func TestLabelsWrittenToMask(t *testing.T) {
	ls := map[string]string{"friendly_name": "John's phone", "entity": "sensor.johns_phone", "domain": "sensor", "path": "/var/a b"}
	if got := labelText(ls); got != `domain=sensor entity=sensor.johns_phone friendly_name="John's phone" path="/var/a b"` {
		t.Errorf("labelText %s: want plain values bare and the rest quoted", got)
	}
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := red.MaskLabels(map[string][]string{"friendly_name": nil, "entity": nil}).String("{" + labelText(ls) + "} min 0")
	if strings.Contains(got, "John") || strings.Contains(got, "johns") || !strings.Contains(got, "domain=sensor") || !strings.Contains(got, `path="/var/a b"`) {
		t.Errorf("masked %s: want the friendly name and entity masked whole, the rest kept", got)
	}
}

// TestListedValuesMasked: list_metrics lists a masked label's values as their placeholders.
func TestListedValuesMasked(t *testing.T) {
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	red.MaskLabels(map[string][]string{"friendly_name": {"home"}})
	series := []map[string]string{
		{"__name__": "state", "job": "home", "friendly_name": "John's phone", "domain": "sensor"},
		{"__name__": "state", "job": "home", "friendly_name": "Hall lamp", "domain": "switch"},
		{"__name__": "state", "job": "app", "friendly_name": "orders queue", "domain": "app"},
	}
	got := describeLabels(series, red.Label)
	if strings.Contains(got, "John") || strings.Contains(got, "Hall") || !strings.Contains(got, "orders queue") ||
		!strings.Contains(got, "domain (3: app, sensor, switch)") || !strings.Contains(got, "friendly_name (3: friendly_name_") {
		t.Errorf("got %s: want the home job's friendly names as placeholders, the app's and the domains as they are", got)
	}
}

// TestFieldValuesMasked: the counts of log fields' values give a field named as a masked label its placeholders,
// whether it took one value or many.
func TestFieldValuesMasked(t *testing.T) {
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{Redact: red.MaskLabels(map[string][]string{"friendly_name": {"home"}, "room": nil}), Location: time.UTC}
	at := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	var lines []query.LogLine
	for i, who := range []string{"John's phone", "Hall lamp", "John's phone"} {
		lines = append(lines, query.LogLine{T: at.Add(time.Duration(i) * time.Minute), Line: `level=error msg="unavailable" room="Anna's room" friendly_name="` + who + `"`})
	}
	got := b.fieldsText(lines, false, "unavailable", at, at.Add(time.Hour))
	if strings.Contains(got, "John") || strings.Contains(got, "Hall") || strings.Contains(got, "Anna") ||
		!strings.Contains(got, "friendly_name_") || !strings.Contains(got, `room="room_`) {
		t.Errorf("got\n%s\nwant the friendly names and the room as placeholders", got)
	}
}
