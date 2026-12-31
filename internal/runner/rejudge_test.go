package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// TestRejudge follows a host's candidate through its judgements, with the worker played by the test: judged
// harmless; a signal joins and waits for the spacing while another joins, and both are judged together as an
// anomaly, which notifies; a critical signal is judged at once and raises the alert's severity; a later judgement
// that wouldn't notify resolves the alert; and the limit holds the next growth back.
func TestRejudge(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var sent [][]alertmanager.Alert
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var alerts []alertmanager.Alert
		_ = json.NewDecoder(r.Body).Decode(&alerts)
		mu.Lock()
		sent = append(sent, alerts)
		mu.Unlock()
	}))
	defer am.Close()
	ep, err := conn.New("alertmanager", am.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.Default()
	cfg.Location, cfg.Notify.Shadow = time.UTC, false
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	r := &Runner{
		cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clock.NewManual(t0), st: st, m: newMetrics(prometheus.NewRegistry()),
		work: newWorker(), notifier: finding.NewNotifier([]*alertmanager.Client{alertmanager.New(ep)}, cfg.Notify.Alertmanager),
		pending: map[string]*pendingTriage{}, findings: map[string]*finding.Finding{}, lastSeen: map[string]correlate.Candidate{},
		annIDs: map[string]int64{}, annotated: map[string]annotated{}, capped: map[string]int{}, corr: correlate.New(time.UTC),
	}
	r.notifier.Posted = r.m.posted

	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	sig := func(id string, at time.Duration, critical bool) detect.Signal {
		return detect.Signal{ID: id, Detector: "deviation", Name: id, Entity: host, Start: t0.Add(at), Summary: id + " rose", Critical: critical}
	}
	c := correlate.Candidate{ID: "c@1", Fingerprint: "c", Start: t0, LastActive: t0, Title: "memory rose", Signals: []detect.Signal{sig("memory", 0, false)}}
	if err := st.SaveCandidate(ctx, c, 0, t0); err != nil {
		t.Fatal(err)
	}
	grow := func(s detect.Signal) {
		c.Signals = append(c.Signals, s)
	}
	// step runs the loop's triage at now and returns the job it handed the worker, if any.
	step := func(now time.Duration) *triageJob {
		t.Helper()
		r.triage(ctx, t0.Add(now), []correlate.Candidate{c}, nil)
		select {
		case job := <-r.work.triage:
			return &job
		default:
			return nil
		}
	}
	answer := func(job *triageJob, verdict, severity string) {
		t.Helper()
		r.work.triaged <- triaged{candidate: job.candidate, judgement: job.judgement, cs: &agent.Case{
			Candidate: c.ID, Verdict: &agent.Verdict{Verdict: verdict, Severity: severity, Confidence: "high", Title: verdict + " " + severity, Summary: "S."},
		}}
	}
	current := func() finding.Finding {
		t.Helper()
		f, err := st.FindingOf(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// The correlator holds the candidate, which the last judgement seals.
	r.corr.Resume([]correlate.Candidate{c}, t0, c.Signals)

	// The first triage: harmless.
	r.pending[c.ID] = &pendingTriage{due: t0.Add(settleFor), first: t0, wanted: t0.Add(settleFor), signals: len(c.Signals)}
	job := step(3 * time.Minute)
	if job == nil || job.again != nil {
		t.Fatalf("first triage: %+v", job)
	}
	answer(job, "expected", "info")
	if job := step(4 * time.Minute); job != nil {
		t.Fatalf("a job without growth: %+v", job)
	}
	if f := current(); f.Judgements() != 1 || !slices.Equal(f.Signals, []string{"memory"}) || f.Notified {
		t.Fatalf("first finding: %+v", f)
	}
	if err := st.SetFeedback(ctx, c.ID, finding.Noise, "memory is always like this", t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// The disk joins: judged again no sooner than half an hour after the first judgement, with the CPU that joined
	// while it waited.
	grow(sig("disk", 10*time.Minute, false))
	if job := step(10 * time.Minute); job != nil || r.pending[c.ID] == nil || !r.pending[c.ID].due.Equal(t0.Add(4*time.Minute+rejudgeEvery)) {
		t.Fatalf("growth: job %+v, pending %+v", job, r.pending[c.ID])
	}
	// Its wait for the spacing is planned: it's late only after.
	if p := r.pending[c.ID]; p.late(t0.Add(30*time.Minute)) != 0 || p.late(t0.Add(40*time.Minute)) != 6*time.Minute {
		t.Errorf("late: %v at 30 minutes, %v at 40; want 0 and 6 minutes", p.late(t0.Add(30*time.Minute)), p.late(t0.Add(40*time.Minute)))
	}
	grow(sig("cpu", 20*time.Minute, false))
	if job := step(20 * time.Minute); job != nil {
		t.Fatalf("judged again before the spacing: %+v", job)
	}
	job = step(34 * time.Minute)
	if job == nil || job.again == nil || job.judgement != 2 || !slices.Equal(job.again.Added, []string{"disk", "cpu"}) ||
		job.again.Feedback != finding.Noise || !job.again.Since.Equal(t0.Add(4*time.Minute)) {
		t.Fatalf("judging again: %+v %+v", job, job.again)
	}
	answer(job, "anomaly", "warning")
	step(35 * time.Minute)
	f := current()
	if f.Judgements() != 2 || !f.Notified || f.Feedback != "" || !slices.Equal(f.Added, []string{"disk", "cpu"}) || f.Verdict.Verdict != "anomaly" {
		t.Fatalf("second judgement: %+v", f)
	}
	earlier, err := st.Judgements(ctx, c.ID)
	if err != nil || len(earlier) != 1 || earlier[0].Feedback != finding.Noise || earlier[0].Verdict.Verdict != "expected" || earlier[0].Case == nil {
		t.Fatalf("earlier judgements: %+v, %v", earlier, err)
	}
	if len(sent) != 1 || sent[0][0].Labels["severity"] != "warning" {
		t.Fatalf("alerts: %+v", sent)
	}

	// A critical signal is judged at once, though the spacing isn't over; a new severity resolves the old alert.
	grow(sig("oom", 40*time.Minute, true))
	job = step(40 * time.Minute)
	if job == nil || job.judgement != 3 || !slices.Equal(job.again.Added, []string{"oom"}) {
		t.Fatalf("critical growth: %+v", job)
	}
	answer(job, "anomaly", "critical")
	step(41 * time.Minute)
	if len(sent) != 2 || len(sent[1]) != 2 || sent[1][0].Labels["severity"] != "warning" || !sent[1][0].EndsAt.Equal(t0.Add(41*time.Minute)) ||
		sent[1][1].Labels["severity"] != "critical" {
		t.Fatalf("re-alert: %+v", sent)
	}

	// A judgement that wouldn't notify resolves the alert: the labels it had, the new judgement's words.
	grow(sig("swap", 45*time.Minute, true))
	job = step(45 * time.Minute)
	answer(job, "expected", "info")
	step(46 * time.Minute)
	f = current()
	if f.Judgements() != 4 || f.Verdict.Verdict != "expected" || !f.Notified || f.Alerted == nil || f.Alerted.Severity != "critical" ||
		!f.AlertEnd.Equal(t0.Add(46*time.Minute)) || f.AlertEndReason != finding.AlertRejudged || f.Firing() || len(sent) != 3 {
		t.Fatalf("lower judgement: %+v, alerts %d", f, len(sent))
	}
	if a := sent[2]; len(a) != 1 || a[0].Labels["severity"] != "critical" || !a[0].EndsAt.Equal(t0.Add(46*time.Minute)) ||
		a[0].Annotations["summary"] != "Judged again as expected, info: expected info" {
		t.Errorf("the resolve: %+v", a)
	}
	// Resolved, it isn't sent again.
	r.resend(ctx, t0.Add(47*time.Minute))
	if len(sent) != 3 {
		t.Errorf("a resolved alert sent again: %+v", sent[3:])
	}
	// The fourth judgement was the last: it sealed the candidate, so new signals go to candidates of their own.
	if open := r.corr.Open(); len(open) != 1 || !open[0].Sealed || counter(t, r.m.sealed) != 1 {
		t.Errorf("after the last judgement: open %+v, sealed %v; want the candidate sealed, once", open, counter(t, r.m.sealed))
	}

	// The fourth judgement was the last: growth after it is held back, once.
	grow(sig("io", 50*time.Minute, true))
	for _, at := range []time.Duration{50, 51} {
		if job := step(at * time.Minute); job != nil {
			t.Fatalf("judged past the limit: %+v", job)
		}
	}
	if got := counter(t, r.m.rejudgements.WithLabelValues("capped")); got != 1 {
		t.Errorf("capped = %v, want 1", got)
	}
	if got := counter(t, r.m.rejudgements.WithLabelValues("done")); got != 3 {
		t.Errorf("done = %v, want 3", got)
	}
	// Quiet, then notifying at warning and at critical, then quiet again: two switches.
	if got := series(r.m.rejudgeChanges); len(got) != 2 || got[`from="quiet",to="notify"`] != 1 || got[`from="notify",to="quiet"`] != 1 {
		t.Errorf("rejudgement changes = %v", got)
	}
	if got := series(r.m.triageWait); len(got) != 2 || got[`kind="first"`] != 1 || got[`kind="again"`] != 3 {
		t.Errorf("triage waits = %v", got)
	}
	if got := series(r.m.triageSeconds); got[`kind="first"`] != 1 || got[`kind="again"`] != 3 {
		t.Errorf("triages timed = %v", got)
	}
	if got := series(r.m.amPosts); len(got) != 1 || got[`alertmanager="alertmanager",result="ok"`] != 3 {
		t.Errorf("posts = %v", got)
	}
}

// series collects c's series: each one's labels, as name="value" pairs, and its value, or a histogram's count.
func series(c prometheus.Collector) map[string]float64 {
	ch := make(chan prometheus.Metric, 100)
	go func() { c.Collect(ch); close(ch) }()
	out := map[string]float64{}
	for m := range ch {
		var d dto.Metric
		_ = m.Write(&d)
		var labels []string
		for _, l := range d.GetLabel() {
			labels = append(labels, l.GetName()+`="`+l.GetValue()+`"`)
		}
		out[strings.Join(labels, ",")] = d.GetGauge().GetValue() + d.GetCounter().GetValue() + float64(d.GetHistogram().GetSampleCount())
	}
	return out
}

func counter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// TestSettle keeps a first triage waiting while signals keep joining, up to settleUpTo after the candidate opened,
// unless the candidate is critical.
func TestSettle(t *testing.T) {
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	r := &Runner{}
	c := correlate.Candidate{Signals: []detect.Signal{{ID: "a"}}}
	p := &pendingTriage{due: t0.Add(settleFor), first: t0, signals: 1}
	for i, at := range []time.Duration{2, 5, 8, 11, 14} {
		c.Signals = append(c.Signals, detect.Signal{ID: string(rune('b' + i))})
		r.settle(p, c, nil, t0.Add(at*time.Minute))
	}
	if !p.due.Equal(t0.Add(settleUpTo)) {
		t.Errorf("due %v, want %v: the cap", p.due, t0.Add(settleUpTo))
	}
	c.Critical = true
	q := &pendingTriage{due: t0.Add(settleFor), first: t0, signals: 1}
	r.settle(q, c, nil, t0.Add(2*time.Minute))
	if !q.due.Equal(t0.Add(settleFor)) {
		t.Errorf("a critical candidate waited: due %v", q.due)
	}
}

// TestSettleJoinOnly: signals that only join, such as the learned models', don't put a triage back as they join, so a
// candidate on a busy host is judged when its own signals have settled; one that can open a candidate still does.
func TestSettleJoinOnly(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 11, 28, 0, 0, time.UTC)
	r := &Runner{}
	c := correlate.Candidate{Signals: []detect.Signal{{ID: "stopped"}}}
	p := &pendingTriage{due: t0.Add(settleFor), first: t0, signals: settling(c)}
	c.Signals = append(c.Signals, detect.Signal{ID: "alert/HTTP check"})
	r.settle(p, c, nil, t0.Add(2*time.Minute))
	if want := t0.Add(2*time.Minute + settleFor); !p.due.Equal(want) {
		t.Fatalf("after an alert joined: due %v, want %v", p.due, want)
	}
	for i, at := range []time.Duration{5, 6, 8, 11, 13} {
		c.Signals = append(c.Signals, detect.Signal{ID: "metricml/" + string(rune('a'+i)), JoinOnly: true})
		r.settle(p, c, nil, t0.Add(at*time.Minute))
	}
	if want := t0.Add(2*time.Minute + settleFor); !p.due.Equal(want) || p.signals != 2 {
		t.Errorf("after learned-model signals joined: due %v, want %v (signals %d)", p.due, want, p.signals)
	}
}

// TestTriageLateAfterRetry: a triage that fails is tried again later, but it goes on counting as late from when it
// was first meant to start, so an LLM that keeps failing shows as triage falling behind.
func TestTriageLateAfterRetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Default()
	t0 := time.Date(2026, 11, 25, 19, 0, 0, 0, time.UTC)
	r := &Runner{
		cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clock.NewManual(t0), st: st, m: newMetrics(prometheus.NewRegistry()),
		work: newWorker(), pending: map[string]*pendingTriage{}, findings: map[string]*finding.Finding{}, lastSeen: map[string]correlate.Candidate{},
		annIDs: map[string]int64{}, annotated: map[string]annotated{}, capped: map[string]int{}, corr: correlate.New(time.UTC),
	}
	c := correlate.Candidate{
		ID: "c@1", Fingerprint: "c", Start: t0, LastActive: t0, Title: "memory rose",
		Signals: []detect.Signal{{ID: "memory", Detector: "deviation", Name: "memory", Start: t0, Summary: "memory rose"}},
	}
	if err := st.SaveCandidate(ctx, c, 0, t0); err != nil {
		t.Fatal(err)
	}
	r.pending[c.ID] = &pendingTriage{due: t0.Add(settleFor), first: t0, wanted: t0.Add(settleFor), signals: 1}
	r.triage(ctx, t0.Add(settleFor), []correlate.Candidate{c}, nil)
	var job triageJob
	select {
	case job = <-r.work.triage:
	default:
		t.Fatal("no triage handed to the worker")
	}
	r.work.triaged <- triaged{candidate: job.candidate, judgement: job.judgement, err: errors.New("context deadline exceeded")}
	r.triage(ctx, t0.Add(10*time.Minute), []correlate.Candidate{c}, nil)
	p := r.pending[c.ID]
	if p == nil || !p.due.Equal(t0.Add(10*time.Minute+retryTriage)) || p.late(t0.Add(15*time.Minute)) != 12*time.Minute {
		t.Fatalf("after a failure: %+v; want a retry in %s, late since the time it was due", p, retryTriage)
	}
}

// TestJudgedAsItCloses: a verdict that comes back in the evaluation that closes its candidate goes to the candidate as
// it ended. Taken for open, it would stay open in the store and on its annotation, and its alert would fire until the
// next start.
func TestJudgedAsItCloses(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)
	evaluated, quiet := t0.Add(time.Hour), t0.Add(45*time.Minute)
	r, fake, clk, st := annotationRunner(t, evaluated.Add(2*time.Minute))
	sink := &alertSink{}
	n := notifyRunner(t, sink, t0)
	r.cfg.Notify.Shadow = false
	r.work, r.notifier, r.capped, r.unsent = newWorker(), n.notifier, map[string]int{}, map[string]bool{}
	c := correlate.Candidate{
		ID: "c@1", Fingerprint: "c", Start: t0, LastActive: quiet, Title: "disk busy",
		Signals: []detect.Signal{{
			ID: "disk", Detector: "deviation", Entity: inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}},
			Start: t0, End: quiet, Summary: "disk busy",
		}},
	}
	if err := st.SaveCandidate(ctx, c, 6, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCursor(ctx, "evaluated", evaluated); err != nil {
		t.Fatal(err)
	}
	if err := r.resumeLeftOpen(ctx); err != nil {
		t.Fatal(err)
	}

	// Its first triage goes to the worker while it's open.
	r.pending[c.ID] = &pendingTriage{due: evaluated, first: evaluated, wanted: evaluated, signals: 1}
	r.tick(ctx, evaluated, evaluated.Add(time.Minute))
	var job triageJob
	select {
	case job = <-r.work.triage:
	default:
		t.Fatal("no triage handed to the worker")
	}
	r.work.triaged <- triaged{candidate: job.candidate, judgement: job.judgement, cs: &agent.Case{
		Candidate: c.ID, Verdict: &agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "The disk on db1 fails", Summary: "S."},
	}}
	closes := quiet.Add(correlate.Linger)
	clk.Set(closes.Add(time.Minute))
	r.tick(ctx, evaluated.Add(time.Minute), closes)

	stored, err := st.Candidate(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := st.FindingOf(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.End.Equal(quiet) || !f.End.Equal(quiet) {
		t.Errorf("stored: the candidate ends at %v and its finding at %v, want both where it went quiet, %v", stored.End, f.End, quiet)
	}
	if open, err := st.OpenCandidates(ctx); err != nil || len(open) != 0 {
		t.Errorf("open in the store: %d candidates (%v), want none for the next start to take up", len(open), err)
	}
	if end := fake.bodies["PATCH /api/annotations/6"]["timeEnd"]; end != float64(quiet.UnixMilli()) {
		t.Errorf("the annotation ends at %v, want %v", end, quiet.UnixMilli())
	}
	if len(r.findings) != 0 {
		t.Errorf("held as ongoing: %d findings", len(r.findings))
	}
	sent := sink.received()
	if len(sent) != 1 || len(sent[0]) != 1 || !sent[0][0].EndsAt.Equal(quiet) {
		t.Fatalf("sent: %+v, want its alert once, ended", sent)
	}
	clk.Set(closes.Add(2 * time.Minute))
	r.tick(ctx, closes, closes.Add(time.Minute))
	if again := len(sink.received()) - len(sent); again != 0 {
		t.Errorf("its alert was sent again %d times after it ended", again)
	}
}

// TestPastLeavesItsOwnOut: when a candidate is judged again, its own finding isn't among the earlier ones for the same
// problem, which are as many as for one judged for the first time.
func TestPastLeavesItsOwnOut(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	r := &Runner{clk: clock.NewManual(t0), st: st}
	save := func(id string, at time.Time) correlate.Candidate {
		t.Helper()
		c := correlate.Candidate{ID: id, Fingerprint: "peers", Start: at, LastActive: at, Title: "peers lost", Signals: []detect.Signal{{ID: id, Detector: "health", Start: at}}}
		cs := &agent.Case{Candidate: id, Verdict: &agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "medium", Title: id, Summary: "S."}}
		if err := errors.Join(st.SaveCandidate(ctx, c, 0, at), st.SaveFinding(ctx, finding.New(c, cs), cs, at)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	for i := range 3 {
		save("earlier "+strconv.Itoa(i), t0.Add(time.Duration(i-5)*time.Hour))
	}
	own := save("own", t0.Add(-time.Hour))
	other := own
	other.ID = "not judged yet"
	for _, tc := range []struct {
		of    correlate.Candidate
		limit int
		want  []string
	}{
		{own, 2, []string{"earlier 2", "earlier 1"}},
		{own, 5, []string{"earlier 2", "earlier 1", "earlier 0"}},
		{other, 2, []string{"own", "earlier 2"}},
	} {
		past, err := r.past(ctx, tc.of, 3, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range past {
			got = append(got, p.Title)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s, at most %d: %q, want %q", tc.of.ID, tc.limit, got, tc.want)
		}
	}
}

// TestPastKeepsFeedback: the latest earlier findings a person gave feedback on come first, with the note, one judged
// again since as the judgement the feedback is on. However many have feedback, the latest others come after them.
func TestPastKeepsFeedback(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	r := &Runner{clk: clock.NewManual(t0), st: st}
	f := func(id string, days int) finding.Finding {
		return finding.Finding{
			ID: id, Fingerprint: "peers", Start: t0.AddDate(0, 0, -days),
			Verdict: agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "low", Title: id},
		}
	}
	for i := range 12 {
		id := "day " + strconv.Itoa(i+1)
		if err := st.SaveFinding(ctx, f(id, i+1), nil, t0); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"day 2", "day 3", "day 4", "day 5", "day 6", "day 7", "day 9"} {
		if err := st.SetFeedback(ctx, id, finding.Noise, "note on "+id, t0); err != nil {
			t.Fatal(err)
		}
	}
	again := f("day 4", 4)
	again.Verdict.Title, again.Judgement = "day 4 again", 2
	if err := st.Rejudged(ctx, again, nil, t0); err != nil {
		t.Fatal(err)
	}
	past, err := r.past(ctx, correlate.Candidate{ID: "now", Fingerprint: "peers", Start: t0}, 3, 5)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range past {
		got = append(got, strings.TrimSpace(p.Title+" "+p.Note))
	}
	want := []string{"day 2 note on day 2", "day 3 note on day 3", "day 4 note on day 4", "day 1", "day 8", "day 10", "day 11", "day 12"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
