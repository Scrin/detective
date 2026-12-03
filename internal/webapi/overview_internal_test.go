package webapi

import (
	"math"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/store"
)

// TestOverviewMetricML: what the learned models added, by the part their signals played in each candidate, with its
// finding's verdict and feedback; and only with metricml on or its signals in the period.
func TestOverviewMetricML(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	ml := func(joinOnly bool) detect.Signal {
		return detect.Signal{ID: "metricml/x", Detector: "metricml", Name: "x", Start: t0, JoinOnly: joinOnly}
	}
	dev := detect.Signal{ID: "deviation/x", Detector: "deviation", Name: "cpu", Start: t0}
	cands := []correlate.Candidate{
		{ID: "alone", Start: t0, Signals: []detect.Signal{ml(false)}},
		{ID: "led", Start: t0, Signals: []detect.Signal{ml(false), dev}},
		{ID: "joined", Start: t0, Signals: []detect.Signal{dev, ml(true)}},
		{ID: "without", Start: t0, Signals: []detect.Signal{dev}},
	}
	judge := func(id, verdict, feedback string) store.Judged {
		f := finding.Finding{ID: id, Start: t0, Feedback: feedback}
		f.Verdict.Verdict, f.Verdict.Severity = verdict, "warning"
		return store.Judged{Finding: f}
	}
	in := overviewInput{
		from: t0.Add(-time.Hour), now: t0.Add(time.Hour), loc: time.UTC, min: config.Severity("warning"), candidates: cands,
		judged: []store.Judged{judge("alone", "anomaly", finding.Useful), judge("joined", "expected", finding.Noise)},
	}
	v := in.compute().MetricML
	if v == nil {
		t.Fatal("no metricml in an overview with its signals")
	}
	if v.Alone.Candidates != 1 || v.Alone.Findings != 1 || v.Alone.Anomalies != 1 || v.Alone.WouldNotify != 1 || v.Alone.Feedback.Useful != 1 {
		t.Errorf("alone = %+v", v.Alone)
	}
	if v.Led.Candidates != 1 || v.Led.Findings != 0 || v.Joined.Candidates != 1 || v.Joined.Feedback.Noise != 1 || v.Joined.Anomalies != 0 {
		t.Errorf("led = %+v, joined = %+v", v.Led, v.Joined)
	}
	if v.Without.Candidates != 1 || v.Signals != 3 || v.Promoted != 2 {
		t.Errorf("without = %+v, signals %d, promoted %d", v.Without, v.Signals, v.Promoted)
	}

	in.candidates, in.judged = cands[3:], nil
	if o := in.compute(); o.MetricML != nil {
		t.Errorf("metricml off and none of its signals: %+v, want none", o.MetricML)
	}
	in.metricml = true
	if o := in.compute(); o.MetricML == nil || o.MetricML.Without.Candidates != 1 {
		t.Errorf("metricml on, none of its signals: %+v, want it, with nothing added", o.MetricML)
	}
}

// TestSpend: the month's spend is its judgements' cost since the month began, in the configured time zone, and the
// month at the last week's daily rate; a judgement without a cost counts as unpriced; with no cost at all, there's
// no spend to show.
func TestSpend(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 11, 21, 0, 0, 0, 0, loc)
	var judged []store.Judged
	// One a day, from October's last day to the 20th, each costing 1; the 20th's had no cost.
	for d := time.Date(2026, 10, 31, 12, 0, 0, 0, loc); d.Before(now); d = d.AddDate(0, 0, 1) {
		j := store.Judged{Finding: finding.Finding{JudgedAt: d, Prompt: "triage/1"}}
		if d.Day() == 20 {
			j.Case.Usage.Unpriced = 2
		} else {
			j.Case.Usage.Cost, j.Case.Usage.CostFrom = 1, "prices"
		}
		judged = append(judged, j)
	}
	s := spendOf(judged, now, loc, "EUR")
	// November's 19 costed days; the last week, the 14th to the 20th, 6 costed in 7 days, for the 10 days left.
	if s == nil || s.MonthSoFar != 19 || s.Unpriced != 1 || s.Currency != "EUR" || math.Abs(s.Month-(19+6.0/7*10)) > 1e-9 {
		t.Errorf("spend %+v, want 19 so far, 1 unpriced, %.3f for the month", s, 19+6.0/7*10)
	}
	if s := spendOf(judged[:0], now, loc, "EUR"); s != nil {
		t.Errorf("without costs: %+v, want none", s)
	}
}
