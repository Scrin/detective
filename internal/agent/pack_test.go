package agent_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	pconfig "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/tempo"
)

// TestAlertsWithoutSilences checks that silences an Alertmanager couldn't return are reported as unread, not as
// none: a silenced problem is a watched one.
func TestAlertsWithoutSilences(t *testing.T) {
	t0 := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	silences := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/alerts":
			_, _ = w.Write([]byte(`[{"labels": {"alertname": "DiskFull", "host": "web1.example.com"}, "startsAt": "2026-11-06T11:00:00Z", "status": {"state": "active"}}]`))
		case "/api/v2/silences":
			if silences != http.StatusOK {
				http.Error(w, "unavailable", silences)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	ep, err := conn.New("alertmanager[0]", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Alertmanagers: []*alertmanager.Client{alertmanager.New(ep)}, Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1.example.com"}}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{{ID: "s", Entity: host, Start: t0, Summary: "disk filling"}}}
	alerts := func() string {
		for _, it := range b.Build(t.Context(), c, nil, t0).Items {
			if it.Kind == "alerts" {
				return it.Text
			}
		}
		return ""
	}
	if got := alerts(); !strings.Contains(got, "DiskFull") || !strings.Contains(got, "silences couldn't be read") {
		t.Errorf("alerts = %q, want the alert and that silences couldn't be read", got)
	}
	silences = http.StatusOK
	if got := alerts(); strings.Contains(got, "silences couldn't") {
		t.Errorf("with silences read: %q", got)
	}
}

// TestPastFindings checks that earlier findings come with the detector that found them: those a person gave feedback on
// first, whole and with the person's note, and the others without their titles, which nobody checked.
func TestPastFindings(t *testing.T) {
	t0 := time.Date(2026, 11, 9, 7, 10, 0, 0, time.UTC)
	red, err := redact.New([]string{"email"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var asked string
	var found []agent.Past
	b := &agent.Builder{Redact: red, Location: time.UTC, Past: func(_ context.Context, c correlate.Candidate, _, _ int) ([]agent.Past, error) {
		asked = c.Fingerprint
		return found, nil
	}}
	c := correlate.Candidate{ID: "c", Fingerprint: "deviation/span_latency/service=checkout", Start: t0, Signals: []detect.Signal{{ID: "s", Start: t0}}}
	slow := agent.Past{Start: t0.Add(-11 * time.Hour), Detector: "shift", Verdict: "anomaly", Severity: "warning", Title: "checkout p95 at 1 s", Feedback: "noise"}
	noted := slow
	noted.Start, noted.Feedback, noted.Note = t0.AddDate(0, 0, -40), "wrong-cause", "the nightly export,\nask ops@example.com"
	guess := agent.Past{Start: t0.Add(-2 * time.Hour), Detector: "deviation", Verdict: "expected", Severity: "info", Title: "checkout slowed by payments"}
	mail := red.String("ops@example.com")
	const title = "earlier findings for the same signal on the same thing, by any detector\n"
	const own = "Detective's own judgements: no person has confirmed or corrected them, so their explanations, which nobody checked, are left out.\n" +
		"2026-11-09 05:10, deviation: expected, info"
	for _, tc := range []struct {
		name  string
		found []agent.Past
		want  string
	}{
		{"none", nil, ""},
		{"judged by a person", []agent.Past{slow}, title + "Judged by a person:\n2026-11-08 20:10, shift: anomaly, warning: checkout p95 at 1 s (feedback: noise)"},
		{"by nobody", []agent.Past{guess}, title + own},
		{"both, with a note", []agent.Past{guess, slow, noted}, title + "Judged by a person:\n" +
			"2026-11-08 20:10, shift: anomaly, warning: checkout p95 at 1 s (feedback: noise)\n" +
			"2026-09-30 07:10, shift: anomaly, warning: checkout p95 at 1 s (feedback: wrong-cause; their note: the nightly export, ask " + mail + ")\n" + own},
	} {
		found = tc.found
		var past string
		for _, it := range b.Build(t.Context(), c, nil, t0).Items {
			if it.Kind == "past" {
				past = it.Title + "\n" + it.Text
			}
		}
		if asked != c.Fingerprint || past != tc.want {
			t.Errorf("%s: asked for %q; past item\n%s\nwant\n%s", tc.name, asked, past, tc.want)
		}
	}
}

// TestBuildAgain checks a pack for judging a candidate again: an item first says when it was judged and what
// joined since, with the feedback that judgement got and nothing of its verdict; the signals that joined come right
// after the primary one, so the pack's limit never leaves them out.
func TestBuildAgain(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 21, 45, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1.example.com"}}
	c := correlate.Candidate{ID: "c", Start: t0}
	for i := range 14 {
		c.Signals = append(c.Signals, detect.Signal{
			ID: "logs" + string(rune('a'+i)), Detector: "template", Entity: host, Start: t0.Add(time.Duration(i) * time.Minute), Summary: "error line",
		})
	}
	c.Signals[0].Detector, c.Signals[0].Score = "deviation", 9
	memory := detect.Signal{ID: "memory", Detector: "deviation", Entity: host, Start: t0.Add(time.Hour), Summary: "memory at 90.8%", Score: 5}
	c.Signals = append(c.Signals, memory)
	p := b.BuildAgain(t.Context(), c, nil, t0.Add(time.Hour+5*time.Minute), agent.Again{
		Since: t0.Add(10 * time.Minute), Added: []string{"memory"}, Feedback: "noise", Note: "Detective's own queries",
	})
	first, second := p.Items[0], p.Items[1]
	want := "This candidate was judged at 2026-11-11 21:55 UTC. These signals joined it after that:\n" +
		"- memory at 90.8% (deviation, from 22:45)\n" +
		"A person marked that judgement noise: it wasn't worth anyone's attention. Their note: Detective's own queries"
	if first.Kind != "again" || first.Text != want {
		t.Errorf("first item %s:\n%s\nwant\n%s", first.Kind, first.Text, want)
	}
	var signals []string
	for _, it := range p.Items {
		if it.Kind == "signal" {
			signals = append(signals, it.Title)
		}
	}
	// The pack keeps 12 of the 15 signals: the primary one, a log template's, then the memory that joined last.
	if second.Kind != "note" || len(signals) != 12 || signals[0] != "error line" || signals[1] != memory.Summary {
		t.Errorf("signals %v after %s", signals, second.Kind)
	}
}

// TestBuildRecheck: a candidate judged again because its alert has fired long since its judgement says so, with no
// signal joined, or with those that did.
func TestBuildRecheck(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1.example.com"}}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{
		{ID: "disk", Detector: "saturation", Entity: host, Start: t0, Summary: "disk at 91%"},
	}}
	p := b.BuildAgain(t.Context(), c, nil, t0.Add(25*time.Hour), agent.Again{Since: t0.Add(5 * time.Minute), Recheck: true})
	want := "This candidate was judged at 2026-12-18 09:05 UTC, worth someone's attention, and has stayed open since. " +
		"It's judged again to check that it still is, as it is now. No signal joined it after that judgement."
	if first := p.Items[0]; first.Kind != "again" || first.Title != "judged before; still open since" || first.Text != want {
		t.Errorf("first item %s %q:\n%s\nwant\n%s", first.Kind, first.Title, first.Text, want)
	}
	c.Signals = append(c.Signals, detect.Signal{ID: "inodes", Detector: "saturation", Entity: host, Start: t0.Add(time.Hour), Summary: "inodes at 95%"})
	p = b.BuildAgain(t.Context(), c, nil, t0.Add(25*time.Hour), agent.Again{Since: t0.Add(5 * time.Minute), Added: []string{"inodes"}, Recheck: true})
	if got := p.Items[0].Text; !strings.HasSuffix(got, "These signals joined it after that judgement:\n- inodes at 95% (saturation, from 10:00)") {
		t.Errorf("with a signal joined:\n%s", got)
	}
}

// TestAlertsLead: the alerts from the people's own rules come first among the signals, before the primary one, so the
// judgement goes back beside them about them, and the pack's limit never leaves them out.
func TestAlertsLead(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "b.example.com"}}
	c := correlate.Candidate{ID: "c", Start: t0}
	for i := range 14 {
		c.Signals = append(c.Signals, detect.Signal{
			ID: "cpu" + string(rune('a'+i)), Detector: "deviation", Entity: host, Start: t0.Add(time.Duration(i) * time.Minute), Summary: "cpu up",
		})
	}
	c.Signals[0].Detector, c.Signals[0].Summary = "signature", "the OOM killer ended ollama"
	oom := detect.Signal{
		ID: "alert/ContainerOOMKilled/x", Detector: "alert", Name: "ContainerOOMKilled", Entity: host, Start: t0.Add(time.Hour),
		Summary: "the alert ContainerOOMKilled is firing",
	}
	c.Signals = append(c.Signals, oom)
	p := b.Build(t.Context(), c, nil, t0.Add(2*time.Hour))
	var signals []string
	for _, it := range p.Items {
		if it.Kind == "signal" {
			signals = append(signals, it.Title)
		}
	}
	if len(signals) < 2 || signals[0] != oom.Summary || signals[1] != "the OOM killer ended ollama" {
		t.Errorf("signals %v: want the alert, then the primary one", signals)
	}
}

// TestAlertsUnreadable says so when no Alertmanager answered, rather than leave the alerts out, which reads as none.
func TestAlertsUnreadable(t *testing.T) {
	t0 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	ep, err := conn.New("alertmanager[0]", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Alertmanagers: []*alertmanager.Client{alertmanager.New(ep)}, Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1.example.com"}}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{{ID: "s", Entity: host, Start: t0, Summary: "disk filling"}}}
	var alerts string
	for _, it := range b.Build(t.Context(), c, nil, t0).Items {
		if it.Kind == "alerts" {
			alerts = it.Text
		}
	}
	if !strings.HasPrefix(alerts, "couldn't be read from any Alertmanager: ") {
		t.Errorf("alerts item = %q", alerts)
	}
}

// TestLearnedSeries checks that a learned model's signal brings an item listing its series, each against its usual
// range, untrusted for the labels it carries; and that a join-only signal says it's context only.
func TestLearnedSeries(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1.example.com"}}
	ml := detect.Signal{
		ID: "metricml/queue_depth/host=db1.example.com", Detector: "metricml", Name: "queue_depth", Entity: host, Start: t0,
		Summary: "2 of 3 series of queue_depth on host=db1.example.com behave unlike they have lately (shape and level)", JoinOnly: true,
		Series: []detect.SeriesNote{
			{Query: `queue_depth{host="db1.example.com", queue="mail"}`, Kind: "gauge", Shape: true, Level: true, Value: 512, Lo: 120, Hi: 300, Since: t0},
			{Query: `rate(jobs_total{host="db1.example.com"}[5m])`, Kind: "rate", Level: true, Value: 0.25, Lo: 1.5, Hi: 4.125, Since: t0.Add(5 * time.Minute)},
		},
	}
	dev := detect.Signal{ID: "deviation/x", Detector: "deviation", Name: "x", Entity: host, Start: t0, Summary: "x rose"}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{dev, ml}}
	var learned, signal agent.Evidence
	for _, it := range b.Build(t.Context(), c, nil, t0.Add(10*time.Minute)).Items {
		switch {
		case it.Kind == "learned":
			learned = it
		case it.Kind == "signal" && strings.Contains(it.Text, "metricml"):
			signal = it
		}
	}
	want := "Each series as modelled, against the range its models saw over the last two days:\n" +
		"- queue_depth{host=\"db1.example.com\", queue=\"mail\"} (gauge): now 512, usually 120 to 300; moving unlike it has, and outside its usual range since 14:00\n" +
		"- rate(jobs_total{host=\"db1.example.com\"}[5m]) (rate): now 0.25, usually 1.5 to 4.125; outside its usual range since 14:05\n"
	if learned.Text != want || !learned.Untrusted || !strings.HasPrefix(learned.Title, "the series the learned models find unusual") {
		t.Errorf("learned item %+v, want text\n%s", learned, want)
	}
	if !strings.Contains(signal.Text, "context only") {
		t.Errorf("the join-only signal's item %q doesn't say it's context only", signal.Text)
	}

	// A habitual family's signal says how habitual it is, before its series.
	c.Signals[1].HabitualDays = 5
	for _, it := range b.Build(t.Context(), c, nil, t0.Add(10*time.Minute)).Items {
		if it.Kind == "learned" && !strings.HasPrefix(it.Text, "This family was anomalous on 5 of the 7 days before on this entity") {
			t.Errorf("a habitual family's learned item %q doesn't open by saying so", it.Text)
		}
	}
}

// modelled answers each query with one series that has the metric's name and labels, as Prometheus does for a plain
// selector: 3 until rose, then 9, and NaN at none.
type modelled struct {
	labels     model.Metric
	rose, none time.Time
	asked      *[]string
}

func (m modelled) QueryRange(_ context.Context, q string, r v1.Range, _ ...v1.Option) (model.Value, v1.Warnings, v1.Infos, error) {
	*m.asked = append(*m.asked, q)
	ss := &model.SampleStream{Metric: m.labels}
	for t := r.Start; !t.After(r.End); t = t.Add(r.Step) {
		v := 3.0
		switch {
		case t.Equal(m.none):
			v = math.NaN()
		case !t.Before(m.rose):
			v = 9
		}
		ss.Values = append(ss.Values, model.SamplePair{Timestamp: model.TimeFromUnixNano(t.UnixNano()), Value: model.SampleValue(v)})
	}
	return model.Matrix{ss}, nil, nil, nil
}

// TestLearnedTable: a learned model's signal, whose labels include its metric's name, gets the values of the series its
// query names, through the query layer, which leaves that name out. Only the first two do, and they take none of the
// tables the other signals get.
func TestLearnedTable(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	api := modelled{labels: model.Metric{"__name__": "queue_depth", "host": "db1", "queue": "mail"}, rose: t0, none: t0.Add(-time.Hour), asked: &asked}
	b := &agent.Builder{Sources: detect.Sources{Metrics: query.NewMetrics(api, 1)}, Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
	c := correlate.Candidate{ID: "c", Start: t0}
	for i := range 3 {
		n := strconv.Itoa(i)
		c.Signals = append(c.Signals, detect.Signal{
			ID: "metricml/" + n, Detector: "metricml", Entity: host, Start: t0, Summary: "learned " + n, JoinOnly: true, Source: inventory.SourceMetrics,
			Query: `queue_depth{host="db1", queue="mail"}`, Labels: map[string]string{"__name__": "queue_depth", "host": "db1", "queue": "mail"},
			Series: []detect.SeriesNote{{Query: `queue_depth{host="db1", queue="mail"}`, Kind: "gauge", Shape: true, Since: t0}},
		})
	}
	for i := range 7 {
		n := strconv.Itoa(i)
		c.Signals = append(c.Signals, detect.Signal{
			ID: "deviation/" + n, Detector: "deviation", Entity: host, Start: t0.Add(time.Minute), Summary: "depth " + n, Source: inventory.SourceMetrics,
			Query: "sum by (host) (queue_depth)", Labels: map[string]string{"host": "db1"}, Score: 1,
		})
	}
	tables := map[string]string{}
	for _, it := range b.Build(t.Context(), c, nil, t0.Add(20*time.Minute)).Items {
		if it.Kind == "series" {
			tables[strings.TrimPrefix(it.Title, "the values behind: ")] = it.Text
		}
	}
	learned, others := 0, 0
	for title := range tables {
		if strings.HasPrefix(title, "learned") {
			learned++
		} else {
			others++
		}
	}
	if learned != 2 || others != 6 {
		t.Errorf("%d learned models' signals and %d others got their values, want 2 and 6", learned, others)
	}
	got := tables["learned 0"]
	head := "of the series that was furthest from usual when the signal opened, queue_depth{host=\"db1\", queue=\"mail\"}\n" +
		"every 5m0s from 12:00 to 14:20; min 3, median 3, max 9\n12:00  3\n"
	if !strings.HasPrefix(got, head) || !strings.HasSuffix(got, "13:55  3\n14:00  9  <- during the signal\n14:05  9  <- during the signal\n"+
		"14:10  9  <- during the signal\n14:15  9  <- during the signal\n14:20  9  <- during the signal\n") {
		t.Errorf("got\n%s\nwant it to begin\n%s", got, head)
	}
	// Where the value isn't a number, there's no row.
	if strings.Contains(got, "NaN") || strings.Contains(got, "\n13:00  ") || !strings.Contains(got, "\n12:55  3\n13:05  3\n") {
		t.Errorf("a value that isn't a number: got\n%s", got)
	}
	// Each table is one query and its repeat with a short lookback; the third learned signal isn't asked for.
	if n := len(asked); n != 2*(2+6) {
		t.Errorf("the metrics store was asked %d times, want %d: %q", n, 2*(2+6), asked)
	}
}

// TestKnownNoise checks that a signal a suppression rule matches says so in its item, with the rule's reason, and
// that the other signals don't.
func TestKnownNoise(t *testing.T) {
	t0 := time.Date(2026, 11, 23, 14, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Redact: red, Location: time.UTC, KnownNoise: func(s detect.Signal) (string, bool) {
		return "harmless fetches of remote media", s.Detector == "template"
	}}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "n1.example.com"}}
	tmpl := detect.Signal{ID: "template/rate/2150", Detector: "template", Name: "rate/2150", Entity: host, Start: t0, Summary: "media errors"}
	dev := detect.Signal{ID: "deviation/x", Detector: "deviation", Name: "x", Entity: host, Start: t0, Summary: "memory rose"}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{dev, tmpl}}
	for _, it := range b.Build(t.Context(), c, nil, t0.Add(10*time.Minute)).Items {
		if it.Kind != "signal" {
			continue
		}
		marked := strings.Contains(it.Text, "known noise: people judged this signal not worth attention before; their reason: harmless fetches")
		if want := strings.Contains(it.Text, "rate/2150") || it.Title == "media errors"; marked != want {
			t.Errorf("signal %q: marked as known noise %v, want %v:\n%s", it.Title, marked, want, it.Text)
		}
	}
}

// asked records the queries the metrics store gets.
type asked []string

func (a *asked) Range(_ context.Context, q string, _, _ time.Time, _ time.Duration) ([]query.Series, error) {
	*a = append(*a, q)
	return nil, errors.New("parse error: unexpected character inside braces: '.'")
}

// TestTraceSignalNotCharted: a trace signal's query is TraceQL, so the metrics store isn't asked for its values, and
// the evidence has no failed series in their place; a metric signal beside it still gets its series.
func TestTraceSignalNotCharted(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var store asked
	var missing []string
	b := &agent.Builder{
		Sources: detect.Sources{Metrics: &store}, Redact: red, Location: time.UTC,
		Missing: func(item string) { missing = append(missing, item) },
	}
	checkout := inventory.Entity{Workload: inventory.Ref{Label: "service.name", Value: "checkout"}}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{
		{ID: "d", Detector: "deviation", Entity: checkout, Start: t0, Summary: "slow", Source: inventory.SourceMetrics, Query: `latency{service="checkout"}`},
		{
			ID: "t", Detector: "trace", Entity: checkout, Start: t0, Summary: "new error on checkout", Source: inventory.SourceTraces,
			Query: `{ resource.service.name = "checkout" && status = error }`, JoinOnly: true,
		},
	}}
	p := b.Build(t.Context(), c, nil, t0.Add(10*time.Minute))
	if len(store) == 0 || slices.ContainsFunc(store, func(q string) bool { return strings.Contains(q, "status = error") }) {
		t.Errorf("the metrics store was asked %q: want the metric signal's query only", store)
	}
	if len(missing) != 1 {
		t.Errorf("missing %q: want the metric signal's series only", missing)
	}
	for _, it := range p.Items {
		if it.Kind == "series" && strings.Contains(it.Title, "new error") {
			t.Errorf("a series item for the trace signal: %q", it.Text)
		}
	}
}

// traceStore holds traces by ID.
type traceStore map[string][]tempo.Span

func (s traceStore) Trace(_ context.Context, id string) ([]tempo.Span, error) {
	spans, ok := s[id]
	if !ok {
		return nil, errors.New("404 Not Found")
	}
	return spans, nil
}

// TestTraceExample: a trace signal's evidence has its first example trace summarised, masked like the rest, for two of
// a candidate's trace signals at most; a trace the store no longer has is counted as missing.
func TestTraceExample(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	red, err := redact.New([]string{"ip"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	spans := []tempo.Span{
		{Service: "web", Name: "POST /pay", Start: t0, End: t0.Add(30 * time.Second), Error: true, StatusMessage: "upstream failed"},
		{Service: "checkout", Name: "charge card", Start: t0, End: t0.Add(29 * time.Second), Error: true, StatusMessage: "dial 192.0.2.7: timeout"},
		{Service: "stock", Name: "reserve", Start: t0, End: t0.Add(time.Second), Error: true, HTTPStatus: "404", ErrorEvent: "NoSuchItem: no item 7"},
		{Service: "stock", Name: "count", Start: t0, End: t0.Add(time.Second), Error: true, HTTPStatus: "500", StatusMessage: "failed", ErrorEvent: "DBError: gone"},
		{Service: "stock", Name: "list", Start: t0, End: t0.Add(time.Second), Error: true},
	}
	var missing []string
	b := &agent.Builder{
		Redact: red, Location: time.UTC, Traces: traceStore{"4bf92f": spans, "a1b2c3": spans, "d4e5f6": spans},
		Missing: func(item string) { missing = append(missing, item) },
	}
	signal := func(id, trace string, min int) detect.Signal {
		return detect.Signal{
			ID: id, Detector: "trace", Start: t0.Add(time.Duration(min) * time.Minute), Summary: "new error " + id, Source: inventory.SourceTraces,
			Query: "{ status = error }", Examples: []string{trace, "other"},
			Entity: inventory.Entity{Workload: inventory.Ref{Label: "service.name", Value: "checkout"}},
		}
	}
	items := func(signals ...detect.Signal) (out []agent.Evidence) {
		for _, it := range b.Build(t.Context(), correlate.Candidate{ID: "c", Start: t0, Signals: signals}, nil, t0.Add(time.Hour)).Items {
			if it.Kind == "trace" {
				out = append(out, it)
			}
		}
		return out
	}
	got := items(signal("one", "4bf92f", 0), signal("two", "a1b2c3", 1), signal("three", "d4e5f6", 2))
	if len(got) != 2 || !strings.Contains(got[0].Title, "new error one") || !strings.Contains(got[1].Title, "new error two") {
		t.Fatalf("trace items %+v: want the first two signals'", got)
	}
	for _, want := range []string{
		"trace 4bf92f", "5 spans", "checkout (1)", "stock \"reserve\", status 404: NoSuchItem: no item 7\n",
		"stock \"count\", status 500: failed (DBError: gone)\n", "stock \"list\"\n", `checkout "charge card": dial `, `web "POST /pay" 30s`,
	} {
		if !strings.Contains(got[0].Text, want) {
			t.Errorf("no %q in %q", want, got[0].Text)
		}
	}
	if strings.Contains(got[0].Text, "192.0.2.7") || !got[0].Untrusted {
		t.Errorf("an address unmasked, or a request's path trusted: %+v", got[0])
	}
	if got := items(signal("gone", "ffffff", 0)); len(got) != 0 || !slices.Equal(missing, []string{"trace"}) {
		t.Errorf("a trace that's gone: items %+v, missing %q", got, missing)
	}
}

// TestScrapeTargetGone: the evidence for scrape targets that vanished says once that nobody scrapes them any more, which
// isn't the same as down. It doesn't for what also ends when a target is down, or for another metric's absence.
func TestScrapeTargetGone(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := detect.Catalogue()
	i := slices.IndexFunc(all, func(s config.Signal) bool { return s.Name == "scrape_target" })
	shipped := strings.ReplaceAll(all[i].PromQL, "<by>", "host, job, instance")
	api := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1.example.com"}, Workload: inventory.Ref{Label: "job", Value: "api"}}
	notes := func(detector, source string, queries ...string) (n int) {
		c := correlate.Candidate{ID: "c", Start: t0}
		for i, q := range queries {
			c.Signals = append(c.Signals, detect.Signal{
				ID: strconv.Itoa(i), Detector: detector, Name: "s", Entity: api, Start: t0, Summary: "stopped reporting", Source: source, Query: q,
			})
		}
		for _, it := range (&agent.Builder{Redact: red, Location: time.UTC}).Build(t.Context(), c, nil, t0).Items {
			if it.Kind == "note" && strings.Contains(it.Text, "nobody scrapes it any more") {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		what, detector, source string
		queries                []string
		want                   int
	}{
		{"the shipped signal, on two targets", config.DetectorAbsence, inventory.SourceMetrics, []string{shipped, shipped}, 1},
		{"a custom signal of up's", config.DetectorAbsence, inventory.SourceMetrics, []string{`max by (job) (up{zone="a"})`}, 1},
		{"beside another metric's", config.DetectorAbsence, inventory.SourceMetrics, []string{"container_cpu_seconds", shipped}, 1},
		{"a signal that ends when the target is down", config.DetectorAbsence, inventory.SourceMetrics, []string{"max by (job) (up) == 1"}, 0},
		{"another metric's absence", config.DetectorAbsence, inventory.SourceMetrics, []string{"container_cpu_seconds"}, 0},
		{"a target that's down", config.DetectorHealth, inventory.SourceMetrics, []string{"up"}, 0},
	} {
		if got := notes(tc.detector, tc.source, tc.queries...); got != tc.want {
			t.Errorf("%s: %d notes, want %d", tc.what, got, tc.want)
		}
	}
}

// TestQueryMetricsRefusesLogQueries: a log query isn't sent to the metrics store, and the model is told which of the
// tools it has to use instead.
func TestQueryMetricsRefusesLogQueries(t *testing.T) {
	var store asked
	tools := &agent.Tools{Sources: detect.Sources{Metrics: &store}, Now: func() time.Time { return now }, Location: time.UTC}
	call := func(tools *agent.Tools, q string) string {
		_, err := tools.Call(t.Context(), "query_metrics", []byte(`{"query": `+strconv.Quote(q)+`}`))
		if err == nil {
			t.Fatalf("%s: no error", q)
		}
		return err.Error()
	}
	bare := call(tools, `sum(rate({job="api"} |= "error" [5m]))`)
	if len(store) != 0 {
		t.Errorf("the store was asked %q", store)
	}
	if !strings.Contains(bare, "this is a log query") || strings.Contains(bare, "query_logs") || strings.Contains(bare, "list_metrics") {
		t.Errorf("without those tools: %q", bare)
	}
	full := &agent.Tools{Sources: detect.Sources{Metrics: &hypervisor{}}, Lines: &journal{}, Scopes: []config.Scope{{Name: "apps"}}, Now: tools.Now, Location: time.UTC}
	if got := call(full, `rate({job="api"}[5m])`); !strings.Contains(got, "use query_logs") || !strings.Contains(got, "list_metrics shows") {
		t.Errorf("with those tools: %q", got)
	}
	// A metric query still reaches the store, whose own error comes back.
	if got := call(tools, `rate(http_requests_total{job="api"}[5m])`); len(store) != 1 || !strings.Contains(got, "parse error") {
		t.Errorf("a metric query: asked %q, answered %q", store, got)
	}
}

// changesItem builds the evidence for changes around signals that started at starts, and returns the item on them.
func changesItem(t *testing.T, changes []detect.Change, starts ...time.Time) string {
	t.Helper()
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := correlate.Candidate{ID: "c", Start: starts[0], Changes: changes}
	for i, at := range starts {
		c.Signals = append(c.Signals, detect.Signal{ID: strconv.Itoa(i), Detector: config.DetectorAbsence, Name: "s", Start: at, Summary: "stopped reporting"})
	}
	for _, it := range (&agent.Builder{Redact: red, Location: time.UTC}).Build(t.Context(), c, nil, starts[0]).Items {
		if it.Kind == "changes" {
			return it.Text
		}
	}
	return ""
}

// restarted is the change of a container of the shop's restart.
func restarted(at time.Time, group, name string) detect.Change {
	e := inventory.Entity{
		Scope: inventory.Ref{Label: "host", Value: "web1.example.com"}, Group: inventory.Ref{Label: "compose_project", Value: group},
		Workload: inventory.Ref{Label: "container_name", Value: name},
	}
	return detect.Change{At: at, Kind: detect.ChangeRestart, Name: "container_start", Entity: e, Detail: "container start time (" + e.String() + ") restarted"}
}

// TestChangesNearestTheProblem: with too many changes to show, those nearest to when a signal started are kept, not the
// oldest, and the item says how many are left out.
func TestChangesNearestTheProblem(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var changes []detect.Change
	for i := range 110 { // a restart every minute from 10:00 to 11:49
		changes = append(changes, restarted(t0.Add(time.Duration(i-120)*time.Minute), "shop", fmt.Sprintf("api-%d", i)))
	}
	// Another in the first one's minute shares its line, but counts. The latest came in last but isn't the latest to have
	// happened.
	changes = append(changes, restarted(t0.Add(-2*time.Hour), "shop", "db"), restarted(t0.Add(5*time.Minute), "shop", "after"), restarted(t0.Add(-time.Minute), "shop", "cause"))
	before := slices.Clone(changes)
	got := strings.Split(changesItem(t, changes, t0), "\n")
	if len(got) != 31 || !strings.HasPrefix(got[0], "11:22 ") || !strings.Contains(got[28], "=cause)") || !strings.Contains(got[29], "=after)") {
		t.Errorf("%d lines:\n%s", len(got), strings.Join(got, "\n"))
	}
	if want := "and 83 more changes, "; !strings.HasPrefix(got[len(got)-1], want) {
		t.Errorf("last line %q, want %q", got[len(got)-1], want)
	}
	if !reflect.DeepEqual(changes, before) {
		t.Error("the candidate's changes were reordered")
	}

	// A signal that joined later has its own: half of the lines each, here.
	two := changesItem(t, changes, t0, t0.Add(-100*time.Minute))
	if !strings.Contains(two, "=cause)") || !strings.Contains(two, "10:20 ") || strings.Contains(two, "11:00 ") {
		t.Errorf("with two signals:\n%s", two)
	}

	if few := changesItem(t, changes[:30], t0); strings.Count(few, "\n") != 29 || strings.Contains(few, "more changes") {
		t.Errorf("with 30:\n%s", few)
	}
}

// TestChangesOfOneDeploy: the same change on several workloads of a group in the same minute is one line that names them.
func TestChangesOfOneDeploy(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	at := t0.Add(-10 * time.Minute)
	version := restarted(at, "shop", "api")
	version.Kind, version.Detail = detect.ChangeVersion, "a container's image ("+version.Entity.String()+") changed from shop/api:1.4 to shop/api:1.5"
	note := detect.Change{At: at, Kind: detect.ChangeAnnotation, Name: "grafana_annotation", Detail: "annotation: deployed shop"}
	got := changesItem(t, []detect.Change{
		note, note,
		restarted(at, "shop", "api"), restarted(at.Add(2*time.Second), "shop", "db"), restarted(at.Add(9*time.Second), "shop", "api"),
		restarted(at.Add(3*time.Second), "blog", "web"), version, restarted(at.Add(time.Minute), "shop", "worker"),
	}, t0)
	const on = "(host=web1.example.com/compose_project="
	want := strings.Join([]string{
		"11:50 annotation: deployed shop",
		"11:50 annotation: deployed shop",
		"11:50 restart: container start time " + on + "shop/container_name=api, db) restarted",
		"11:50 version: a container's image " + on + "shop/container_name=api) changed from shop/api:1.4 to shop/api:1.5",
		"11:50 restart: container start time " + on + "blog/container_name=web) restarted",
		"11:51 restart: container start time " + on + "shop/container_name=worker) restarted",
	}, "\n")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	var many []detect.Change
	for i := range 40 {
		many = append(many, restarted(at, "shop", fmt.Sprintf("job-%02d", i)))
	}
	if got := changesItem(t, many, t0); strings.Contains(got, "\n") || !strings.Contains(got, "job-11 and 28 more) restarted") {
		t.Errorf("a stack of 40:\n%s", got)
	}
}
