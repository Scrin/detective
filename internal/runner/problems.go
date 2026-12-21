package runner

import (
	"fmt"
	"maps"
	rtmetrics "runtime/metrics"
	"slices"
	"time"

	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/memlimit"
)

// Problem is something wrong with Detective now, for the Status page: what, in plain words with what to do about
// it; since when, when that's known; and the metric to graph for its history.
type Problem struct {
	Kind   string    `json:"kind"`
	Text   string    `json:"text"`
	Since  time.Time `json:"since,omitzero"`
	Metric string    `json:"metric,omitempty"`
}

// The kinds of Problem.
const (
	ProblemStalled                 = "stalled"
	ProblemReadsFailing            = "reads_failing"
	ProblemAnnotationsOff          = "annotations_off"
	ProblemAnnotationsUnwritten    = "annotations_unwritten"
	ProblemLLMFailing              = "llm_failing"
	ProblemLLMSpendLimit           = "llm_spend_limit"
	ProblemTriageBehind            = "triage_behind"
	ProblemNotificationsUnsent     = "notifications_unsent"
	ProblemClassificationBehind    = "classification_behind"
	ProblemStoreFailing            = "store_failing"
	ProblemPlainCredential         = "plain_credential" //nolint:gosec // a kind of problem, not a credential
	ProblemSignalSkipped           = "signal_skipped"
	ProblemMetricMLSlow            = "metricml_slow"
	ProblemMetricMLPushSilent      = "metricml_push_silent"
	ProblemMetricMLBackfillFailing = "metricml_backfill_failing"
	ProblemMetricMLBackfillBehind  = "metricml_backfill_behind"
	ProblemMemoryHigh              = "memory_high"
	ProblemTracesOff               = "traces_off"
)

const (
	// triageBehind and classificationBehind are how long a candidate or a template may wait before it's a problem,
	// as the shipped rules DetectiveTriageBehind and DetectiveClassificationBehind have it.
	triageBehind         = 30 * time.Minute
	classificationBehind = time.Hour
	// storeFailingFor is how long a failed store operation stays a problem.
	storeFailingFor = 30 * time.Minute
)

// failure is a run of failures: when the first and the last were, and the last one's error.
type failure struct {
	first, last time.Time
	what, err   string
}

// failed records a failure at now. One more than within after the last starts a new run; within 0 never does.
func (f *failure) failed(now time.Time, within time.Duration, what string, err error) {
	if f.first.IsZero() || within > 0 && now.Sub(f.last) > within {
		f.first = now
	}
	f.last, f.what, f.err = now, what, err.Error()
}

// problems lists what's wrong at now, from the loop's own state, worst first: what loses data or findings, then
// what delays them, then what's weaker than it should be. snapshot adds a stall, which the loop can't report itself.
func (r *Runner) problems(now time.Time) []Problem {
	var ps []Problem
	add := func(p Problem) { ps = append(ps, p) }
	if p, ok := memoryHigh(memlimit.Current(), liveHeap()); ok {
		add(p)
	}
	if f := r.storeFailing; !f.last.IsZero() && now.Sub(f.last) <= storeFailingFor {
		add(Problem{
			Kind: ProblemStoreFailing, Since: f.first, Metric: "detective_store_errors_total",
			Text: fmt.Sprintf("Store operations fail, the last at %s UTC, for %s: %s. What isn't saved is lost at the next "+
				"restart; check the database and the connection to it.", f.last.UTC().Format(time.TimeOnly), f.what, f.err),
		})
	}
	for _, part := range slices.Sorted(maps.Keys(r.failing)) {
		f := r.failing[part]
		add(Problem{
			Kind: ProblemReadsFailing, Since: f.since, Metric: "detective_reads_failing",
			Text: fmt.Sprintf("Reads of %s fail, so what it covers sees nothing: %s", part, f.err),
		})
	}
	switch f := r.llmFailing; {
	case f.first.IsZero():
	case f.class == llm.ErrorQuota:
		add(Problem{
			Kind: ProblemLLMSpendLimit, Since: f.first, Metric: "detective_llm_errors_total",
			Text: fmt.Sprintf("The LLM provider's spending limit or credit is spent: %s. Raise the limit, or add credit, with the "+
				"provider. Detective tries again every %s; meanwhile candidates wait, and a critical one is notified without "+
				"a verdict after half an hour.", f.err, minutes(llm.QuotaPause)),
		})
	default:
		add(Problem{
			Kind: ProblemLLMFailing, Since: f.first, Metric: "detective_llm_errors_total",
			Text: fmt.Sprintf("LLM requests for %s fail (%s): %s. Run detective probe to check the endpoint.", f.what, f.class, f.err),
		})
	}
	// Waiting counts from when a triage was meant to start, not the planned waits before it.
	var late time.Duration
	for _, p := range r.pending {
		late = max(late, p.late(now))
	}
	if late > triageBehind {
		add(Problem{
			Kind: ProblemTriageBehind, Since: now.Add(-late), Metric: "detective_triage_oldest_pending_seconds",
			Text: fmt.Sprintf("A candidate has waited %s past its time for triage: the LLM is down, slow or rate-limited. "+
				"Candidates get findings without it after 6 hours.", minutes(late)),
		})
	}
	if n := len(r.unsent); n > 0 {
		add(Problem{
			Kind: ProblemNotificationsUnsent, Since: r.unsentSince, Metric: "detective_notifications_unsent",
			Text: fmt.Sprintf("%d %s couldn't be sent to Alertmanager; Detective tries again each evaluation. Run "+
				"detective check to see which Alertmanager fails.", n, plural(n, "finding", "findings")),
		})
	}
	if n := len(r.unwritten); n > 0 {
		var since time.Time
		for _, w := range r.unwritten {
			if since.IsZero() || w.since.Before(since) {
				since = w.since
			}
		}
		add(Problem{
			Kind: ProblemAnnotationsUnwritten, Since: since, Metric: "detective_annotations_unwritten",
			Text: fmt.Sprintf("Grafana didn't take the latest write of %d %s; Detective tries again each evaluation, for an "+
				"hour. Until then Grafana shows them as they were. Run detective check to see what fails.", n, plural(n, "annotation", "annotations")),
		})
	}
	if !r.tracesOff.IsZero() {
		add(Problem{
			Kind: ProblemTracesOff, Since: r.tracesOff,
			Text: "Tempo answers no TraceQL metrics for the trace detector's query, so new kinds of error in traces aren't " +
				"looked for. Turn TraceQL metrics on in Tempo (its metrics-generator's local-blocks processor), or set " +
				"detect.traces.enabled: false, and restart Detective. detective check says what Tempo answers.",
		})
	}
	if !r.annotationsOff.IsZero() {
		add(Problem{
			Kind: ProblemAnnotationsOff, Since: r.annotationsOff, Metric: "detective_annotations_enabled",
			Text: "Grafana refused the credential for annotations, so Detective stopped writing them. Give " +
				"sources.grafana.annotations_http_config a token with the Editor role, and restart Detective.",
		})
	}
	if r.intake != nil {
		if waited := r.intake.OldestWaiting(now); waited > classificationBehind {
			add(Problem{
				Kind: ProblemClassificationBehind, Since: now.Add(-waited), Metric: "detective_unclassified_oldest_seconds",
				Text: fmt.Sprintf("A log template has waited %s for the classifier; new templates are decided by keywords "+
					"meanwhile, which is rougher. The LLM may be failing, or busy with triage.", minutes(waited)),
			})
		}
	}
	ps = append(ps, r.metricml.problems(now, r.set.Interval)...)
	custom := map[string]bool{}
	for _, s := range r.cfg.CustomSignals {
		custom[s.Name] = true
	}
	for _, s := range r.skipped {
		switch {
		case s.Failed:
			add(Problem{
				Kind: ProblemSignalSkipped, Metric: "detective_signal_skipped",
				Text: fmt.Sprintf("Signal %s is skipped: %s. Detective checks again each evaluation.", s.Name, s.Reason),
			})
		case custom[s.Name]:
			add(Problem{
				Kind: ProblemSignalSkipped, Metric: "detective_signal_skipped",
				Text: fmt.Sprintf("Your signal %s is skipped: %s. Check its requires; Detective checks again every 10 minutes.", s.Name, s.Reason),
			})
		}
	}
	for _, text := range r.plainCredentials {
		add(Problem{Kind: ProblemPlainCredential, Text: text})
	}
	return ps
}

// stalled is the problem of evaluations that stopped, from health's error.
func stalled(err error, last time.Time) Problem {
	return Problem{
		Kind: ProblemStalled, Since: last, Metric: "detective_last_evaluation_timestamp_seconds",
		Text: "Evaluations have stopped: " + err.Error() + ". Detective's log says why: usually a source it can't reach.",
	}
}

// llmFailure is a run of failed LLM work, with the kind of failure the last one was.
type llmFailure struct {
	failure
	class string
}

// llmResult records how LLM work for what, such as triage, ended at now: a failure starts or continues a run, and
// a success ends it.
func (r *Runner) llmResult(what string, err error, now time.Time) {
	if err == nil {
		r.llmFailing = llmFailure{}
		return
	}
	r.llmFailing.failed(now, 0, what, err)
	r.llmFailing.class = llm.ErrorClass(err)
}

// minutes writes d in hours and minutes, such as 47 minutes or 1 hour 20 minutes.
func minutes(d time.Duration) string {
	m := int(d.Round(time.Minute).Minutes())
	h, m := m/60, m%60
	switch {
	case h == 0:
		return fmt.Sprintf("%d %s", m, plural(m, "minute", "minutes"))
	case m == 0:
		return fmt.Sprintf("%d %s", h, plural(h, "hour", "hours"))
	}
	return fmt.Sprintf("%d %s %d %s", h, plural(h, "hour", "hours"), m, plural(m, "minute", "minutes"))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// memoryHighAt is the share of the soft memory limit the heap left after a collection may reach before it's a problem,
// as the shipped rule DetectiveMemoryNearlyFull has it.
const memoryHighAt = 0.8

// memoryHigh is the problem when the heap left after the last collection, live bytes, is past memoryHighAt of the
// soft memory limit: near the limit the collector runs harder, and past it the process may be killed.
func memoryHigh(limit memlimit.Limit, live uint64) (Problem, bool) {
	if limit.Bytes <= 0 || float64(live) <= memoryHighAt*float64(limit.Bytes) {
		return Problem{}, false
	}
	from := map[string]string{
		memlimit.FromEnv: "set by GOMEMLIMIT", memlimit.FromContainer: "90% of the container's limit",
		memlimit.FromMachine: "90% of the machine's memory",
	}[limit.Source]
	return Problem{
		Kind: ProblemMemoryHigh, Metric: "go_gc_heap_live_bytes",
		Text: fmt.Sprintf("Detective holds %s after a collection, %.0f%% of its memory limit of %s (%s). Near the limit the "+
			"collector runs harder, and past it Detective may be killed for want of memory. Take fewer series "+
			"(metricml.push.max_series, metricml.selectors), or give Detective more memory.",
			megabytes(live), 100*float64(live)/float64(limit.Bytes), megabytes(uint64(limit.Bytes)), from),
	}, true
}

// liveHeap is the heap left after the last collection.
func liveHeap() uint64 {
	s := []rtmetrics.Sample{{Name: "/gc/heap/live:bytes"}}
	rtmetrics.Read(s)
	if s[0].Value.Kind() != rtmetrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// megabytes renders n bytes as megabytes.
func megabytes(n uint64) string { return fmt.Sprintf("%.0f MB", float64(n)/(1<<20)) }
