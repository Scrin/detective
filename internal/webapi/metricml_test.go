package webapi_test

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
	"github.com/Scrin/detective/internal/webapi"
)

// stack serves two hosts' queue depths and request counters, the first host's two queues, orders and mail, each a
// series of its own, the orders queue with a fault from fault on.
type stack struct{ t0, fault time.Time }

func (s stack) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	var out []query.Series
	for _, host := range []string{"h1.example.com", "h2.example.com"} {
		for _, name := range []string{"queue_depth", "requests_total"} {
			queues := []string{""}
			if host == "h1.example.com" && name == "queue_depth" {
				queues = []string{"orders", "mail"}
			}
			for _, queue := range queues {
				ser := query.Series{Labels: map[string]string{"__name__": name, "host": host, "job": "app"}}
				if queue != "" {
					ser.Labels["queue"] = queue
				}
				for t := start; !t.After(end); t = t.Add(step) {
					m := t.Sub(s.t0).Minutes()
					v := 100 + 20*math.Sin(2*math.Pi*m/1440) + float64(int64(m)*7%5)/2
					if name == "requests_total" {
						v = 30*m + float64(int64(m)*3%7)
					}
					if queue == "orders" && !t.Before(s.fault) {
						v += 200
					}
					ser.Points = append(ser.Points, query.Point{T: t, V: v})
				}
				out = append(out, ser)
			}
		}
	}
	return out, nil
}

type liveViews struct{ l *metricml.Live }

func (v liveViews) Wall(d metricml.Display, version int) (metricml.WallView, error) {
	return v.l.Wall(d, version), nil
}

func (v liveViews) Overview() (metricml.OverviewView, error) { return v.l.Overview(), nil }

func (v liveViews) SeriesDetail(key string) (metricml.SeriesDetailView, error) {
	d, ok := v.l.SeriesDetail(key)
	if !ok {
		return d, server.ErrNotFound
	}
	return d, nil
}

func (v liveViews) RemoteWrite(context.Context, []byte) error { return server.ErrNotFound }

func (v liveViews) Changes() <-chan struct{} { return nil }

func (v liveViews) Pixel(d metricml.Display, version, pixel int) (metricml.PixelView, error) {
	p, ok := v.l.Pixel(d, version, pixel)
	if !ok {
		return p, server.ErrNotFound
	}
	return p, nil
}

func (v liveViews) Jury(d metricml.Display, pin metricml.Pin) (metricml.JuryView, error) {
	j, ok := v.l.Jury(d, pin)
	if !ok {
		return j, errors.New("nothing scored")
	}
	return j, nil
}

// TestMetricMLViews writes the displays' golden files from real models: fed two and a half days of two
// hosts, then a few minutes into a fault on the first.
func TestMetricMLViews(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	fault := t0.Add(56 * time.Hour)
	now := fault.Add(-30 * time.Minute)
	l, err := metricml.NewLive(metricml.LiveOptions{
		Step: time.Minute, Config: metricml.DefaultConfig(), Mapping: inventory.NewMapping(config.Entities{Preset: "compose"}),
		Tiers: metricml.NewTiers(metricml.DefaultRollup(), metricml.DefaultRollup(), 10), Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	src, sel := stack{t0: t0, fault: fault}, []string{`{job="app"}`}
	if err := l.FeedHistory(t.Context(), src, sel, t0, now); err != nil {
		t.Fatal(err)
	}
	for now = fault.Add(-29 * time.Minute); !now.After(fault.Add(4 * time.Minute)); now = now.Add(time.Minute) {
		if _, err := l.FeedTo(t.Context(), src, sel, now); err != nil {
			t.Fatal(err)
		}
	}
	now = fault.Add(4 * time.Minute)
	api := &webapi.API{}
	if _, err := api.MetricMLWall(server.WallDisplay{}, -1); !errors.Is(err, server.ErrUnavailable) {
		t.Errorf("without the models: %v, want unavailable", err)
	}
	// A push before the models are set up: not found where they don't take pushes, which Prometheus drops; busy where
	// they're starting, which it sends again.
	if err := api.RemoteWrite(t.Context(), nil); !errors.Is(err, server.ErrNotFound) {
		t.Errorf("a push without pushes: %v, want not found", err)
	}
	if err := (&webapi.API{Pushes: true}).RemoteWrite(t.Context(), nil); !errors.Is(err, server.ErrBusy) {
		t.Errorf("a push while the models start: %v, want busy", err)
	}
	api.SetMetricML(liveViews{l})
	wall, err := api.MetricMLWall(server.WallDisplay{}, -1)
	if err != nil {
		t.Fatal(err)
	}
	w := wall.(metricml.WallView)
	if w.Layout == nil || len(w.Frame.Pixels) != 5 || w.Frame.Ticker.Lit != 1 {
		t.Fatalf("wall %+v: want the layout and five pixels, one lit: h1's orders queue", w)
	}
	if again, _ := api.MetricMLWall(server.WallDisplay{}, w.Frame.Layout); again.(metricml.WallView).Layout != nil {
		t.Error("the layout again, though the caller has it")
	}
	jury, err := api.MetricMLJury(server.WallDisplay{}, server.JuryPin{Layout: -1, Pixel: -1})
	if err != nil {
		t.Fatal(err)
	}
	if j := jury.(metricml.JuryView); j.Why != "newest" || j.Labels["queue"] != "orders" || len(j.Models) < 10 || !j.Verdict.Level ||
		!reflect.DeepEqual(j.Name, []metricml.NameLabel{{Label: "queue", Value: "orders"}}) {
		t.Fatalf("jury %+v: want h1's orders queue, the series the newest samples lit, named by its queue, with most of a ring, its level bit set", j)
	}
	golden(t, "metricml-wall.json", wall)
	// Grouped by host and showing h1 only: h1's three series, in one group.
	host, err := api.MetricMLWall(server.WallDisplay{GroupBy: "host", Only: []string{"h1.example.com"}}, -1)
	if err != nil {
		t.Fatal(err)
	}
	if hw := host.(metricml.WallView); hw.Layout == nil || len(hw.Frame.Pixels) != 3 || len(hw.Layout.Groups) != 1 || hw.Layout.GroupBy != "host" ||
		len(hw.Layout.Values) != 2 {
		t.Fatalf("wall by host, h1 only %+v: want h1's three series in one group, and both hosts to choose from", hw)
	}
	golden(t, "metricml-wall-host.json", host)
	golden(t, "metricml-jury.json", jury)
	// The hover card's series: the jury's pixel is h1's orders queue, named; a layout gone has none.
	j := jury.(metricml.JuryView)
	px, err := api.MetricMLPixel(server.WallDisplay{}, j.Layout, j.Pixel)
	if p, ok := px.(metricml.PixelView); err != nil || !ok || p.Key != j.Key || !reflect.DeepEqual(p.Name, j.Name) {
		t.Fatalf("pixel %d: %+v %v, want the jury's series and name", j.Pixel, px, err)
	}
	golden(t, "metricml-pixel.json", px)
	if _, err := api.MetricMLPixel(server.WallDisplay{}, j.Layout+100, j.Pixel); !errors.Is(err, server.ErrNotFound) {
		t.Errorf("a layout gone: %v, want not found", err)
	}

	// The store has a candidate a deviation opened on h1's queue, which the models' signal on its family joined, and
	// its finding, marked useful.
	ctx := t.Context()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h1 := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "h1.example.com"}}
	c := correlate.Candidate{
		ID: "deviation/queue_depth/host=h1.example.com@1", Fingerprint: "deviation/queue_depth/host=h1.example.com", Start: fault,
		LastActive: fault, Title: "queue depth on h1 up",
		Signals: []detect.Signal{
			{ID: "deviation/queue_depth/host=h1.example.com", Detector: "deviation", Name: "queue_depth", Entity: h1, Start: fault},
			{
				ID: "metricml/queue_depth/host=h1.example.com", Detector: metricml.DetectorName, Name: "queue_depth", Entity: h1,
				Labels: map[string]string{"__name__": "queue_depth", "host": "h1.example.com", "job": "app"}, Start: fault, JoinOnly: true,
			},
		},
	}
	cs := &agent.Case{Candidate: c.ID, Verdict: &agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "h1's queue backs up"}}
	if err := st.SaveCandidate(ctx, c, 0, fault); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFinding(ctx, finding.New(c, cs), cs, fault.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFeedback(ctx, c.ID, finding.Useful, "", fault.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	api.Store, api.Clock = st, clock.NewManual(fault.Add(4*time.Minute))
	api.Config = &config.Config{Notify: config.Notify{Alertmanager: config.NotifyAlertmanager{MinSeverity: config.SeverityWarning}}}
	ov, err := api.MetricMLOverview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	o := ov.(webapi.MetricMLOverview)
	if o.Totals.Series != 5 || len(o.Families) != 2 || len(o.Anomalous) != 1 || o.Anomalous[0].Labels["queue"] != "orders" || o.States["calm"] != 4 ||
		len(o.Anomalous[0].Name) != 1 {
		t.Fatalf("overview %+v: want 5 series in 2 families, h1's orders queue anomalous and named", o)
	}
	if o.RecentDays != 7 || len(o.Recent) != 1 || o.Recent[0] != (webapi.FamilyRecent{
		Job: "app", Family: "queue_depth", Candidates: 1, Findings: 1, WouldNotify: 1, Feedback: webapi.FeedbackCounts{Useful: 1},
	}) {
		t.Errorf("recent %d days: %+v, want app's queue_depth in the candidate, its finding useful", o.RecentDays, o.Recent)
	}
	golden(t, "metricml-overview.json", ov)
	sd, err := api.MetricMLSeries(ctx, o.Anomalous[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if d := sd.(webapi.MetricMLSeries); !d.Anomalous || len(d.Models) == 0 || len(d.Values) == 0 || d.Intervals == nil || len(d.Name) != 1 {
		t.Fatalf("series %+v: want it anomalous, with models, values, intervals and its name", d)
	}
	golden(t, "metricml-series.json", sd)
	if _, err := api.MetricMLSeries(t.Context(), "nope"); !errors.Is(err, server.ErrNotFound) {
		t.Errorf("a series not modelled: %v, want not found", err)
	}
}
