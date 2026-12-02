package redact

import (
	"fmt"
	"sync"
	"testing"
)

// TestMaskLabelForms: a masked label's value is masked in the forms log lines write besides selectors and JSON: JSON
// inside a JSON string, a Python dict, after a colon, and unquoted with spaces, as Home Assistant writes a state, up to
// the next label's name; once, these reached the LLM whole, or cut at the first space.
func TestMaskLabelForms(t *testing.T) {
	r, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.MaskLabels(map[string][]string{"friendly_name": nil, "name": nil})
	ph := func(label, v string) string { return r.placeholder(label, v) }
	for _, c := range []struct{ in, want string }{
		{`{"attributes":"{\"friendly_name\":\"Bob's room\",\"x\":1}"}`, `{"attributes":"{\"friendly_name\":\"` + ph("friendly_name", "Bob's room") + `\",\"x\":1}"}`},
		{`{'friendly_name': 'Kitchen lamp', 'state': 'on'}`, `{'friendly_name': '` + ph("friendly_name", "Kitchen lamp") + `', 'state': 'on'}`},
		{"friendly_name: Bob's room\nstate: on", "friendly_name: " + ph("friendly_name", "Bob's room") + "\nstate: on"},
		{
			`<state light.living=on; friendly_name=Living Room Lamp, supported_features=40 @ 2026-12-02T12:00:00+02:00>`,
			`<state light.living=on; friendly_name=` + ph("friendly_name", "Living Room Lamp") + `, supported_features=40 @ 2026-12-02T12:00:00+02:00>`,
		},
		{`friendly_name=Living Room Lamp @ 12:00`, `friendly_name=` + ph("friendly_name", "Living Room Lamp") + ` @ 12:00`},
		{`friendly_name=Lamp level=info msg=done`, `friendly_name=` + ph("friendly_name", "Lamp") + ` level=info msg=done`},
		{`friendly_name=Bob's room`, `friendly_name=` + ph("friendly_name", "Bob's room")},
		{`by name: name=Sauna`, `by name: name=` + ph("name", "Sauna")},
		{`"friendly_name": 3, \"name\": 4`, `"friendly_name": 3, \"name\": 4`},
	} {
		if got := r.String(c.in); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.in, got, c.want)
		}
	}
}

// TestKnownValues: a value learnt of a masked label is masked wherever it stands as words of its own, the longest
// where several start at one place, and gets the placeholder it gets beside its label's name; not inside a longer
// word, nor when shorter than three characters or a single plain word, such as Sun, which would mask the day in every
// timestamp; values are learnt only of labels masked in the series' job.
func TestKnownValues(t *testing.T) {
	r, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.MaskLabels(map[string][]string{"friendly_name": {"homeassistant"}, "entity": nil})
	ph := func(label, v string) string { return r.placeholder(label, v) }
	if n := r.Learn("friendly_name", "Living Room Lamp", "Living Room", "Bob's room", "TV", "Living Room", "Sun", "Backup", "Media-centre"); n != 4 {
		t.Errorf("learnt %d, want 4: the short one, the plain words and the repeat left out", n)
	}
	if n := r.Learn("domain", "sensor"); n != 0 {
		t.Errorf("learnt %d of a label not masked, want none", n)
	}
	if n := r.LearnLabels(map[string]string{"job": "homeassistant", "friendly_name": "Hall light", "entity": "light.hall"}); n != 2 {
		t.Errorf("learnt %d of a homeassistant series, want its friendly name and entity", n)
	}
	if n := r.LearnLabels(map[string]string{"job": "app", "friendly_name": "Server room"}); n != 0 {
		t.Errorf("learnt %d of another job's series, want none", n)
	}
	for _, c := range []struct{ in, want string }{
		{
			"Turned on Living Room Lamp and Living Room heater; Bob's room is warm; TV off",
			"Turned on " + ph("friendly_name", "Living Room Lamp") + " and " + ph("friendly_name", "Living Room") + " heater; " +
				ph("friendly_name", "Bob's room") + " is warm; TV off",
		},
		{"XLiving Room Lamp, Living Rooms, Hall lights", "XLiving Room Lamp, Living Rooms, Hall lights"},
		{"Sun, 29 Nov 2026 12:00:00 GMT: Backup done; Media-centre on", "Sun, 29 Nov 2026 12:00:00 GMT: Backup done; " + ph("friendly_name", "Media-centre") + " on"},
		{"friendly_name=Sun, state=above_horizon", "friendly_name=" + ph("friendly_name", "Sun") + ", state=above_horizon"},
		{`light.hall changed`, ph("entity", "light.hall") + ` changed`},
		{`friendly_name="Living Room Lamp"`, `friendly_name="` + ph("friendly_name", "Living Room Lamp") + `"`},
		{`{\"friendly_name\":\"Hall light\"}`, `{\"friendly_name\":\"` + ph("friendly_name", "Hall light") + `\"}`},
	} {
		if got := r.String(c.in); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.in, got, c.want)
		}
	}

	// At most maxKnown values a label, learnt while the redactor is in use.
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range maxKnown + 10 {
			r.Learn("entity", fmt.Sprintf("sensor.s%05d", i))
		}
	})
	for range 50 {
		_ = r.String("sensor.s00001 and Hall light")
	}
	wg.Wait()
	if got := r.Known()["entity"]; got != maxKnown {
		t.Errorf("%d entity values kept, want %d", got, maxKnown)
	}
	if got, want := r.String("sensor.s00001 is on"), ph("entity", "sensor.s00001")+" is on"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
