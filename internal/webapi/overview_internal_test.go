package webapi

import (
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
