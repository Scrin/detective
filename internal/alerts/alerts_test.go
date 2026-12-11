package alerts_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// memStore keeps alerts by fingerprint and start, as the store does.
type memStore struct {
	alerts map[string]alerts.Alert
	fail   error
}

func (m *memStore) SaveAlerts(_ context.Context, as []alerts.Alert) error {
	if m.fail != nil {
		return m.fail
	}
	if m.alerts == nil {
		m.alerts = map[string]alerts.Alert{}
	}
	for _, a := range as {
		m.alerts[a.Fingerprint+"@"+a.StartsAt.String()] = a
	}
	return nil
}

func (m *memStore) Alerts(_ context.Context, since time.Time) ([]alerts.Alert, error) {
	var out []alerts.Alert
	for _, a := range m.alerts {
		if a.EndsAt.IsZero() || !a.Received.Before(since) {
			out = append(out, a)
		}
	}
	return out, nil
}

// counts records what the intake told its observer.
type counts struct {
	received map[string]int
	ended    map[string]int
	signals  map[bool]int
	firing   int
}

func (c *counts) Received(status, outcome string) { c.received[status+"/"+outcome]++ }
func (c *counts) Ended(why string)                { c.ended[why]++ }
func (c *counts) Signal(joinOnly bool)            { c.signals[joinOnly]++ }
func (c *counts) Firing(n int)                    { c.firing = n }

func newCounts() *counts {
	return &counts{received: map[string]int{}, ended: map[string]int{}, signals: map[bool]int{}}
}

var t0 = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

func intake(t *testing.T, cfg config.Alerts) (*alerts.Intake, *memStore, *counts) {
	t.Helper()
	st, c := &memStore{}, newCounts()
	return alerts.New(cfg, inventory.NewMapping(config.Entities{Preset: "compose"}), st, c, nil), st, c
}

func defaults() config.Alerts {
	cfg := config.DefaultAlerts()
	cfg.Enabled = true
	return cfg
}

func firing(name string, start time.Time, ls ...string) alerts.MessageAlert {
	labels := map[string]string{"alertname": name}
	for i := 0; i+1 < len(ls); i += 2 {
		labels[ls[i]] = ls[i+1]
	}
	return alerts.MessageAlert{
		Status: "firing", Labels: labels, StartsAt: start, Fingerprint: alerts.Fingerprint(labels),
		Annotations: map[string]string{"summary": "  disk  nearly\nfull "},
	}
}

func resolved(a alerts.MessageAlert, end time.Time) alerts.MessageAlert {
	a.Status, a.EndsAt = "resolved", end
	return a
}

func message(as ...alerts.MessageAlert) alerts.Message {
	return alerts.Message{Version: "4", GroupKey: `{}:{alertname="x"}`, Receiver: "detective", Alerts: as}
}

func TestParse(t *testing.T) {
	am := `{"version":"4","groupKey":"{}:{alertname=\"DiskFull\"}","receiver":"detective","status":"firing","truncatedAlerts":0,
		"groupLabels":{"alertname":"DiskFull"},"commonLabels":{},"commonAnnotations":{},"externalURL":"https://am.example.com",
		"alerts":[{"status":"firing","labels":{"alertname":"DiskFull","host":"db1"},"annotations":{"summary":"full"},
		"startsAt":"2026-12-11T09:58:00Z","endsAt":"0001-01-01T00:00:00Z","generatorURL":"https://prom.example.com/graph","fingerprint":"abc123"}]}`
	m, err := alerts.Parse([]byte(am))
	if err != nil || len(m.Alerts) != 1 || m.Alerts[0].Fingerprint != "abc123" || m.Receiver != "detective" || m.GroupKey == "" {
		t.Fatalf("Alertmanager's: %+v, %v", m, err)
	}
	// Grafana's contact point: version 1, more fields, the same alerts; a sender without fingerprints gets them.
	grafana := `{"version":"1","orgId":1,"title":"[FIRING:1]","state":"alerting","message":"…","receiver":"detective","status":"firing",
		"groupKey":"{}:{}","alerts":[{"status":"firing","labels":{"alertname":"HighLatency","service":"checkout"},"annotations":{},
		"startsAt":"2026-12-11T09:58:00Z","endsAt":"0001-01-01T00:00:00Z","silenceURL":"https://grafana.example.com","values":{"A":3}}]}`
	m, err = alerts.Parse([]byte(grafana))
	want := alerts.Fingerprint(map[string]string{"alertname": "HighLatency", "service": "checkout"})
	if err != nil || len(m.Alerts) != 1 || m.Alerts[0].Fingerprint != want {
		t.Fatalf("Grafana's: %+v, %v", m, err)
	}
	if want != (model.LabelSet{"alertname": "HighLatency", "service": "checkout"}).Fingerprint().String() {
		t.Errorf("the fingerprint isn't Alertmanager's")
	}
	for name, body := range map[string]string{
		"not json":       `{`,
		"no alerts":      `{"version":"4"}`,
		"no alertname":   `{"alerts":[{"status":"firing","labels":{"host":"a"},"startsAt":"2026-12-11T09:58:00Z"}]}`,
		"unknown status": `{"alerts":[{"status":"pending","labels":{"alertname":"a"},"startsAt":"2026-12-11T09:58:00Z"}]}`,
		"no start":       `{"alerts":[{"status":"firing","labels":{"alertname":"a"}}]}`,
	} {
		if _, err := alerts.Parse([]byte(body)); !errors.Is(err, alerts.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// TestLifecycle: a firing alert's signal goes out once, on its entity, with its labels and summary; resolved, it
// closes at the next evaluation; the store has it all along.
func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	in, st, c := intake(t, defaults())
	a := firing("DiskFull", t0.Add(-2*time.Minute), "host", "db1", "container_name", "postgres", "severity", "critical")
	if err := in.Receive(ctx, message(a), t0); err != nil {
		t.Fatal(err)
	}
	opened, closed, err := in.Evaluate(ctx, t0.Add(time.Minute), t0.Add(time.Minute))
	if err != nil || len(opened) != 1 || len(closed) != 0 {
		t.Fatalf("first evaluation: %v, %v, %v", opened, closed, err)
	}
	s := opened[0]
	if s.Detector != alerts.DetectorName || s.Name != "DiskFull" || s.ID != "alert/DiskFull/"+a.Fingerprint || !s.Start.Equal(a.StartsAt) ||
		s.Entity.String() != "host=db1/container_name=postgres" || s.Labels["severity"] != "critical" || s.JoinOnly ||
		s.Summary != "the alert DiskFull is firing: disk nearly full" {
		t.Errorf("signal: %+v (entity %s)", s, s.Entity)
	}
	if opened, _, _ := in.Evaluate(ctx, t0.Add(2*time.Minute), t0.Add(2*time.Minute)); len(opened) != 0 || len(in.Active()) != 1 {
		t.Errorf("second evaluation opened %v, active %d", opened, len(in.Active()))
	}
	// Alertmanager sends the group again: nothing new goes out.
	if err := in.Receive(ctx, message(a), t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if opened, _, _ := in.Evaluate(ctx, t0.Add(6*time.Minute), t0.Add(6*time.Minute)); len(opened) != 0 {
		t.Errorf("a repeat opened %v", opened)
	}
	if err := in.Receive(ctx, message(resolved(a, t0.Add(9*time.Minute))), t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	_, closed, _ = in.Evaluate(ctx, t0.Add(11*time.Minute), t0.Add(11*time.Minute))
	if len(closed) != 1 || closed[0].ID != s.ID || !closed[0].End.Equal(t0.Add(9*time.Minute)) || len(in.Active()) != 0 || in.Firing() != 0 {
		t.Errorf("resolved: closed %v, active %d", closed, len(in.Active()))
	}
	if got := slices.Collect(maps.Values(st.alerts)); len(got) != 1 || got[0].EndsAt.IsZero() || got[0].LastSeen != t0.Add(5*time.Minute) {
		t.Errorf("stored: %+v", got)
	}
	if c.received["firing/taken"] != 2 || c.received["resolved/taken"] != 1 || c.ended[alerts.EndedResolved] != 1 || c.signals[false] != 1 {
		t.Errorf("observed: %+v", c)
	}
}

// TestNotTaken: Detective's own alerts and those alerts.ignore matches aren't held; nor is a resolve of an alert that
// wasn't.
func TestNotTaken(t *testing.T) {
	ctx := context.Background()
	cfg := defaults()
	cfg.Ignore = []string{`alertname="Watchdog"`, `{severity="none", team=~"ops|db"}`}
	in, st, c := intake(t, cfg)
	m := message(
		firing(alerts.FindingAlertName, t0, "finding", "abc"),
		firing(alerts.EnrichmentAlertName, t0),
		firing("Watchdog", t0),
		firing("Quiet", t0, "severity", "none", "team", "db"),
		firing("Loud", t0, "severity", "none", "team", "web"),
		resolved(firing("Never", t0), t0),
	)
	if err := in.Receive(ctx, m, t0); err != nil {
		t.Fatal(err)
	}
	opened, _, _ := in.Evaluate(ctx, t0.Add(time.Minute), t0.Add(time.Minute))
	if len(opened) != 1 || opened[0].Name != "Loud" || len(st.alerts) != 1 {
		t.Errorf("opened %v, stored %d", opened, len(st.alerts))
	}
	if c.received["firing/own"] != 2 || c.received["firing/ignored"] != 2 || c.received["resolved/unknown"] != 1 {
		t.Errorf("observed %+v", c.received)
	}
}

// TestCap: beyond alerts.max_per_day in 24 hours, alerts only join; a day on, they may open candidates again.
func TestCap(t *testing.T) {
	ctx := context.Background()
	cfg := defaults()
	cfg.MaxPerDay = 2
	in, _, c := intake(t, cfg)
	for i, name := range []string{"A", "B", "C"} {
		if err := in.Receive(ctx, message(firing(name, t0, "host", "h")), t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	opened, _, _ := in.Evaluate(ctx, t0.Add(5*time.Minute), t0.Add(5*time.Minute))
	joinOnly := map[string]bool{}
	for _, s := range opened {
		joinOnly[s.Name] = s.JoinOnly
	}
	if !maps.Equal(joinOnly, map[string]bool{"A": false, "B": false, "C": true}) || c.signals[true] != 1 {
		t.Errorf("join-only: %v", joinOnly)
	}
	if err := in.Receive(ctx, message(firing("D", t0.Add(24*time.Hour), "host", "h")), t0.Add(24*time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}
	opened, _, _ = in.Evaluate(ctx, t0.Add(24*time.Hour+2*time.Minute), t0.Add(24*time.Hour+2*time.Minute))
	if len(opened) != 1 || opened[0].JoinOnly {
		t.Errorf("a day on: %v", opened)
	}
}

// TestEnding: an alert an Alertmanager listed that none lists any more ends, once it's been unheard of for the grace;
// one never listed, as Grafana's own are, doesn't end that way; one unheard for forget_after ends anyway; one firing
// again with a later start ends the earlier episode.
func TestEnding(t *testing.T) {
	ctx := context.Background()
	in, _, c := intake(t, defaults())
	a, b := firing("A", t0, "host", "h1"), firing("B", t0, "host", "h2")
	grafanas := firing("FromGrafana", t0, "host", "h3")
	if err := in.Receive(ctx, message(a, b, grafanas), t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := in.Evaluate(ctx, t0.Add(time.Minute), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := in.Reconcile(ctx, map[string]bool{a.Fingerprint: true, b.Fingerprint: true}, t0.Add(time.Minute)); err != nil || in.Firing() != 3 {
		t.Fatalf("all listed: %d firing, %v", in.Firing(), err)
	}
	listed := map[string]bool{b.Fingerprint: true}
	if err := in.Reconcile(ctx, listed, t0.Add(2*time.Minute)); err != nil || in.Firing() != 3 {
		t.Errorf("within the grace: %d firing, %v", in.Firing(), err)
	}
	// A is gone from the list; Grafana's alert was never in it, and stays.
	if err := in.Reconcile(ctx, listed, t0.Add(10*time.Minute)); err != nil || in.Firing() != 2 || c.ended[alerts.EndedGone] != 1 {
		t.Errorf("gone: %d firing, %v", in.Firing(), err)
	}
	if _, closed, _ := in.Evaluate(ctx, t0.Add(11*time.Minute), t0.Add(11*time.Minute)); len(closed) != 1 || closed[0].Name != "A" || !closed[0].End.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("closed %v", closed)
	}
	if _, closed, _ := in.Evaluate(ctx, t0.Add(25*time.Hour), t0.Add(25*time.Hour)); len(closed) != 2 || c.ended[alerts.EndedForgotten] != 2 {
		t.Errorf("forgotten: closed %v", closed)
	}
	// The same labels firing again, from a later start, without a resolve between.
	if err := in.Receive(ctx, message(a), t0.Add(26*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := in.Evaluate(ctx, t0.Add(26*time.Hour+time.Minute), t0.Add(26*time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}
	again := a
	again.StartsAt = t0.Add(27 * time.Hour)
	if err := in.Receive(ctx, message(again), t0.Add(27*time.Hour)); err != nil {
		t.Fatal(err)
	}
	opened, closed, _ := in.Evaluate(ctx, t0.Add(27*time.Hour+time.Minute), t0.Add(27*time.Hour+time.Minute))
	if len(opened) != 1 || !opened[0].Start.Equal(again.StartsAt) || len(closed) != 1 || !closed[0].End.Equal(again.StartsAt) {
		t.Errorf("firing again: opened %v, closed %v", opened, closed)
	}
}

// TestRestore: a restart takes back the alerts firing and the day's count; those still in candidates go on without
// being sent again, the rest go out at the next evaluation.
func TestRestore(t *testing.T) {
	ctx := context.Background()
	cfg := defaults()
	cfg.MaxPerDay = 2
	in, st, _ := intake(t, cfg)
	a, b := firing("A", t0, "host", "h1"), firing("B", t0, "host", "h2")
	if err := in.Receive(ctx, message(a, b), t0); err != nil {
		t.Fatal(err)
	}
	opened, _, _ := in.Evaluate(ctx, t0.Add(time.Minute), t0.Add(time.Minute))

	again := alerts.New(cfg, inventory.NewMapping(config.Entities{Preset: "compose"}), st, nil, nil)
	if n, err := again.Restore(ctx, t0.Add(time.Hour)); err != nil || n != 2 {
		t.Fatalf("restored %d, %v", n, err)
	}
	going := again.KeepActive(func(s detect.Signal) bool { return s.ID == opened[0].ID })
	if len(going) != 1 || going[0].ID != opened[0].ID {
		t.Errorf("going on: %v", going)
	}
	reopened, _, _ := again.Evaluate(ctx, t0.Add(time.Hour+time.Minute), t0.Add(time.Hour+time.Minute))
	if len(reopened) != 1 || reopened[0].ID != opened[1].ID {
		t.Errorf("sent again: %v", reopened)
	}
	// The day's two count against the cap.
	if err := again.Receive(ctx, message(firing("C", t0, "host", "h3")), t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if more, _, _ := again.Evaluate(ctx, t0.Add(2*time.Hour+time.Minute), t0.Add(2*time.Hour+time.Minute)); len(more) != 1 || !more[0].JoinOnly {
		t.Errorf("after the restart's cap: %v", more)
	}
}

// TestBehindTheClock: an evaluation runs behind the clock, so an alert taken that started after its end waits for
// the next one, and so does the close of one that ended after it.
func TestBehindTheClock(t *testing.T) {
	ctx := context.Background()
	in, _, _ := intake(t, defaults())
	a := firing("A", t0.Add(30*time.Second), "host", "h")
	if err := in.Receive(ctx, message(a), t0.Add(40*time.Second)); err != nil {
		t.Fatal(err)
	}
	if opened, _, _ := in.Evaluate(ctx, t0, t0.Add(time.Minute)); len(opened) != 0 {
		t.Errorf("before its start: %v", opened)
	}
	if opened, _, _ := in.Evaluate(ctx, t0.Add(time.Minute), t0.Add(2*time.Minute)); len(opened) != 1 {
		t.Errorf("after its start: %v", opened)
	}
	if err := in.Receive(ctx, message(resolved(a, t0.Add(150*time.Second))), t0.Add(160*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, closed, _ := in.Evaluate(ctx, t0.Add(2*time.Minute), t0.Add(3*time.Minute)); len(closed) != 0 {
		t.Errorf("before its end: %v", closed)
	}
	if _, closed, _ := in.Evaluate(ctx, t0.Add(3*time.Minute), t0.Add(4*time.Minute)); len(closed) != 1 {
		t.Errorf("after its end: %v", closed)
	}
}

// TestNoEntity: an alert whose labels name no entity is its alertname's.
func TestNoEntity(t *testing.T) {
	ctx := context.Background()
	in, _, _ := intake(t, defaults())
	if err := in.Receive(ctx, message(firing("ClusterQuorum", t0, "severity", "critical")), t0); err != nil {
		t.Fatal(err)
	}
	opened, _, _ := in.Evaluate(ctx, t0.Add(time.Minute), t0.Add(time.Minute))
	if len(opened) != 1 || opened[0].Entity.String() != "alertname=ClusterQuorum" {
		t.Errorf("opened %v", opened)
	}
}

// TestStoreFails: a notification the store can't keep fails, so Alertmanager sends it again.
func TestStoreFails(t *testing.T) {
	in, st, _ := intake(t, defaults())
	st.fail = errors.New("connection refused")
	if err := in.Receive(context.Background(), message(firing("A", t0)), t0); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("Receive: %v", err)
	}
}

// TestEpisodes: ALERTS' samples make one alert for each run without a gap longer than two steps, ending a step after
// its last sample, or still firing when it runs to the end; alertstate and the metric's name aren't labels.
func TestEpisodes(t *testing.T) {
	step := time.Minute
	at := func(ms ...int) []query.Point {
		var ps []query.Point
		for _, m := range ms {
			ps = append(ps, query.Point{T: t0.Add(time.Duration(m) * time.Minute), V: 1})
		}
		return ps
	}
	series := []query.Series{
		{Labels: map[string]string{"__name__": "ALERTS", "alertstate": "firing", "alertname": "A", "host": "h"}, Points: at(0, 1, 2, 10, 11)},
		{Labels: map[string]string{"__name__": "ALERTS", "alertstate": "firing", "alertname": "B"}, Points: at(5, 6, 7, 8, 9)},
		{Labels: map[string]string{"__name__": "ALERTS", "alertstate": "firing"}, Points: at(1)},
	}
	got := alerts.Episodes(series, t0.Add(10*time.Minute), step)
	if len(got) != 3 {
		t.Fatalf("episodes: %+v", got)
	}
	a1, b, a2 := got[0], got[1], got[2]
	if a1.Name() != "A" || !a1.StartsAt.Equal(t0) || !a1.EndsAt.Equal(t0.Add(3*time.Minute)) || a1.Labels["alertstate"] != "" || a1.Labels["__name__"] != "" ||
		a1.Fingerprint != alerts.Fingerprint(map[string]string{"alertname": "A", "host": "h"}) {
		t.Errorf("A's first: %+v", a1)
	}
	if b.Name() != "B" || !b.EndsAt.IsZero() || a2.Name() != "A" || !a2.StartsAt.Equal(t0.Add(10*time.Minute)) || !a2.EndsAt.IsZero() {
		t.Errorf("B, still firing at the end, and A's second: %+v, %+v", b, a2)
	}
}

// TestReplay: an episode's signal opens in the evaluation it started in and closes in the one it ended in, is active
// between; beyond the cap in 24 hours, counted by start, episodes only join; ignored and own ones aren't replayed.
func TestReplay(t *testing.T) {
	cfg := defaults()
	cfg.MaxPerDay = 1
	cfg.Ignore = []string{`alertname="Watchdog"`}
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	ep := func(name string, start, end time.Time) alerts.Alert {
		ls := map[string]string{"alertname": name, "host": "h"}
		return alerts.Alert{Fingerprint: alerts.Fingerprint(ls), Labels: ls, StartsAt: start, EndsAt: end}
	}
	r := alerts.NewReplay(cfg, mapping, []alerts.Alert{
		ep("A", t0, t0.Add(2*time.Hour)), ep("B", t0.Add(time.Hour), time.Time{}),
		ep("Watchdog", t0, time.Time{}), ep(alerts.FindingAlertName, t0, time.Time{}),
	})
	if r.Len() != 2 {
		t.Fatalf("replayed %d", r.Len())
	}
	opened, closed := r.Evaluate(t0, t0.Add(90*time.Minute))
	if len(opened) != 2 || opened[0].Name != "A" || opened[0].JoinOnly || opened[1].Name != "B" || !opened[1].JoinOnly || len(closed) != 0 {
		t.Errorf("first: opened %+v, closed %+v", opened, closed)
	}
	if active := r.Active(t0.Add(90 * time.Minute)); len(active) != 2 {
		t.Errorf("active: %+v", active)
	}
	opened, closed = r.Evaluate(t0.Add(90*time.Minute), t0.Add(3*time.Hour))
	if len(opened) != 0 || len(closed) != 1 || closed[0].Name != "A" || !closed[0].End.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("second: opened %+v, closed %+v", opened, closed)
	}
	if active := r.Active(t0.Add(3 * time.Hour)); len(active) != 1 || active[0].Name != "B" {
		t.Errorf("active after: %+v", active)
	}
}

// TestAnnotate: an episode gets the annotations of the rule named as it whose labels it carries, its labels rendered
// in, and a value the replay can't know as "?".
func TestAnnotate(t *testing.T) {
	eps := []alerts.Alert{
		{Labels: map[string]string{"alertname": "OOM", "host": "b", "container_name": "ollama", "severity": "critical"}},
		{Labels: map[string]string{"alertname": "OOM", "host": "c", "container_name": "db", "severity": "warning"}},
		{Labels: map[string]string{"alertname": "Other"}},
	}
	alerts.Annotate(eps, []alerts.Rule{
		{Name: "OOM", Labels: map[string]string{"severity": "critical"}, Annotations: map[string]string{
			"summary": "A process in {{ $labels.container_name }} on {{$labels.host}} was OOM killed", "description": "{{ $value | humanize }} kills",
		}},
		{Name: "OOM", Annotations: map[string]string{"summary": "a warning OOM on {{ .Labels.host }}"}},
	})
	if got := eps[0].Annotations; got["summary"] != "A process in ollama on b was OOM killed" || got["description"] != "? kills" {
		t.Errorf("first: %v", got)
	}
	if got := eps[1].Annotations["summary"]; got != "a warning OOM on c" {
		t.Errorf("second: %q", got)
	}
	if eps[2].Annotations != nil {
		t.Errorf("no rule: %v", eps[2].Annotations)
	}
}
