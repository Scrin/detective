package runner

import (
	"context"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/version"
)

// metrics are Detective's own, at /metrics.
type metrics struct {
	evaluations      *prometheus.CounterVec
	lastEvaluation   prometheus.Gauge
	evaluatedUpTo    prometheus.Gauge
	duration         prometheus.Gauge
	signalsOpened    *prometheus.CounterVec
	signalsActive    *prometheus.GaugeVec
	changes          *prometheus.CounterVec
	candidates       prometheus.Counter
	merged           prometheus.Counter
	candidatesOpen   prometheus.Gauge
	errors           prometheus.Counter
	logLines         prometheus.Counter
	templates        prometheus.Gauge
	annotations      prometheus.Counter
	annotationErrors prometheus.Counter
	skipped          *prometheus.GaugeVec
	queries          *prometheus.CounterVec
	queryDuration    *prometheus.HistogramVec
	llmDuration      *prometheus.HistogramVec
	llmRequests      *prometheus.CounterVec
	llmRetries       *prometheus.CounterVec
	llmTokens        *prometheus.CounterVec
	logEvents        *prometheus.CounterVec
	unclassified     prometheus.Gauge
	findings         *prometheus.CounterVec
	rejudgements     *prometheus.CounterVec
	storeErrors      *prometheus.CounterVec
	notifications    *prometheus.CounterVec
	feedback         *prometheus.CounterVec
	pendingTriage    prometheus.Gauge
	triageOldest     prometheus.Gauge
	unsent           prometheus.Gauge
	toolCalls        *prometheus.CounterVec
	triageEndings    *prometheus.CounterVec
	verifierCauses   *prometheus.CounterVec
	verifierDrops    *prometheus.CounterVec
	verifierAdded    *prometheus.CounterVec
	verifierLowered  *prometheus.CounterVec
	judgements       *prometheus.CounterVec
	notifyDecisions  *prometheus.CounterVec
	loggedLines      *prometheus.CounterVec
	ready            prometheus.Gauge
	startSeconds     prometheus.Gauge
	startHistory     *prometheus.GaugeVec
	shadow           prometheus.Gauge
	annotationsOn    prometheus.Gauge
	readsFailing     *prometheus.GaugeVec
	llmInfo          *prometheus.GaugeVec

	logLinesSeen int
}

func newMetrics(reg *prometheus.Registry) *metrics {
	f := func(c prometheus.Collector) { reg.MustRegister(c) }
	m := &metrics{
		evaluations:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_evaluations_total", Help: "Evaluations by result: ok, or error when any query failed."}, []string{"result"}),
		lastEvaluation:   prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_last_evaluation_timestamp_seconds", Help: "When the last evaluation finished."}),
		evaluatedUpTo:    prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_evaluated_up_to_timestamp_seconds", Help: "The data time the last evaluation reached."}),
		duration:         prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_last_evaluation_duration_seconds", Help: "How long the last evaluation took."}),
		signalsOpened:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_signals_opened_total", Help: "Signals that started, by detector."}, []string{"detector"}),
		signalsActive:    prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_signals_active", Help: "Signals active now, by detector."}, []string{"detector"}),
		changes:          prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_changes_total", Help: "Changes recorded, by kind."}, []string{"kind"}),
		candidates:       prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_candidates_opened_total", Help: "Candidates that opened."}),
		merged:           prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_candidates_merged_total", Help: "Candidates folded into an older one when a signal linked them."}),
		candidatesOpen:   prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_candidates_open", Help: "Candidates open now."}),
		errors:           prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_evaluation_errors_total", Help: "Query and read errors during evaluation."}),
		logLines:         prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_log_lines_read_total", Help: "Log lines read from the scopes."}),
		templates:        prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_log_templates", Help: "Log templates the miner knows."}),
		annotations:      prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_annotations_written_total", Help: "Grafana annotations created, updated or deleted."}),
		annotationErrors: prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_annotation_errors_total", Help: "Grafana annotation writes that failed."}),
		skipped:          prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_signal_skipped", Help: "1 for each catalogue signal skipped because its metric has no series."}, []string{"signal"}),
		queries:          prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_queries_total", Help: "Requests sent to the metrics store and Loki, by backend and result: ok or error."}, []string{"backend", "result"}),
		llmRequests:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_llm_requests_total", Help: "LLM requests by purpose and result: ok, or error once retries ran out."}, []string{"purpose", "result"}),
		llmRetries:       prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_llm_retries_total", Help: "LLM requests repeated after a 429 or a server error, by purpose."}, []string{"purpose"}),
		llmTokens:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_llm_tokens_total", Help: "LLM tokens by purpose and kind: prompt or completion."}, []string{"purpose", "kind"}),
		logEvents:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_log_events_total", Help: "Log lines read from the scopes, by entity group, workload and class: error, warning, info, debug, or unknown while unclassified."}, []string{"group", "workload", "class"}),
		unclassified:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_log_templates_unclassified", Help: "Log templates waiting for the classifier."}),
		findings:         prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_findings_total", Help: "Findings, by verdict and verified severity."}, []string{"verdict", "severity"}),
		rejudgements:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_rejudgements_total", Help: "Findings judged again because signals joined their candidate, by result: done; failed, when the LLM couldn't be reached in time; or capped, when the limit held one back."}, []string{"result"}),
		storeErrors:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_store_errors_total", Help: "Store reads and writes that failed, by what they were about: candidate, finding, cursor, templates, baselines, classifications or read."}, []string{"op"}),
		notifications:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_notifications_total", Help: "Findings sent to Alertmanager, by result."}, []string{"result"}),
		feedback:         prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_feedback_total", Help: "Feedback recorded on findings: useful, noise or wrong-cause."}, []string{"feedback"}),
		pendingTriage:    prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_triage_pending", Help: "Candidates waiting for triage."}),
		triageOldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "detective_triage_oldest_pending_seconds",
			Help: "How long the candidate that has waited longest for triage has waited, at the last evaluation; 0 when none waits.",
		}),
		unsent: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_notifications_unsent", Help: "Findings whose notification failed and is tried again each evaluation."}),
		toolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_tool_calls_total",
			Help: "Tool calls the model asked for in triage, by tool (other for one that doesn't exist) and outcome: ok, empty, cut, error or refused.",
		}, []string{"tool", "outcome"}),
		triageEndings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_triage_endings_total",
			Help: "How triage conversations ended: answered, forced_final (asked for the verdict when the tool rounds ran out), repaired or failed.",
		}, []string{"ending"}),
		verifierCauses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_verifier_causes_total", Help: "Causes the verifier checked, by outcome: kept or dropped.",
		}, []string{"outcome"}),
		verifierDrops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_verifier_drops_total", Help: "Causes the verifier dropped, by reason: citation, no_evidence, quote or number.",
		}, []string{"reason"}),
		verifierAdded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_verifier_citations_added_total",
			Help: "Citations the verifier added to causes, by what it found in the item: quote, time or number.",
		}, []string{"by"}),
		verifierLowered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_verifier_severity_lowered_total",
			Help: "Severities the verifier lowered, by reason: not_anomaly, not_deterministic, llm_cap or untrusted.",
		}, []string{"reason"}),
		judgements: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_judgements_total",
			Help: "Judgements of candidates, by kind (first: its first triage; again: judged again after signals joined; untriaged: critical without the LLM), triage prompt (none without the LLM), verdict and whether they'd notify.",
		}, []string{"kind", "prompt", "verdict", "would_notify"}),
		notifyDecisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_notify_decisions_total",
			Help: "What the notification gate decided for each judgement: notify, changed, shadow, daily_cap, not_anomaly, low_confidence or below_min_severity.",
		}, []string{"decision"}),
		loggedLines: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_logged_lines_total", Help: "Lines Detective logged, by level and component (none for lines without one).",
		}, []string{"level", "component"}),
		ready:        prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_ready", Help: "1 once the first evaluation after a start is done."}),
		startSeconds: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_start_seconds", Help: "How long the last start took, from the process starting to its first evaluation done."}),
		startHistory: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_start_history",
			Help: "Signals whose history the last start restored from the store, or read whole from the backends.",
		}, []string{"how"}),
		shadow:        prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_shadow", Help: "1 in shadow mode, when findings notify nobody."}),
		annotationsOn: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_annotations_enabled", Help: "1 while Grafana annotations are written, 0 after a refused credential turned them off; absent when they're not configured."}),
		readsFailing: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_reads_failing", Help: "1 for each part, a signal, a scope or Grafana, whose reads fail; gone when they recover.",
		}, []string{"part"}),
		llmInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_llm_info", Help: "Always 1; the labels say which models judge and with which triage prompt.",
		}, []string{"model", "classify_model", "prompt"}),
		queryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_query_duration_seconds", Help: "How long requests to the metrics store and Loki took, by backend.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"backend"}),
		llmDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_llm_request_duration_seconds", Help: "How long LLM requests took, retries and pacing included, by purpose and result.",
			Buckets: []float64{1, 2.5, 5, 10, 20, 30, 60, 120, 300},
		}, []string{"purpose", "result"}),
	}
	f(m.evaluations)
	f(m.lastEvaluation)
	f(m.evaluatedUpTo)
	f(m.duration)
	f(m.signalsOpened)
	f(m.signalsActive)
	f(m.changes)
	f(m.candidates)
	f(m.merged)
	f(m.candidatesOpen)
	f(m.errors)
	f(m.logLines)
	f(m.templates)
	f(m.annotations)
	f(m.annotationErrors)
	f(m.skipped)
	f(m.queries)
	f(m.queryDuration)
	f(m.llmDuration)
	f(m.llmRequests)
	f(m.llmRetries)
	f(m.rejudgements)
	f(m.storeErrors)
	f(m.llmTokens)
	f(m.logEvents)
	f(m.unclassified)
	f(m.findings)
	f(m.notifications)
	f(m.feedback)
	f(m.pendingTriage)
	f(m.triageOldest)
	f(m.unsent)
	f(m.toolCalls)
	f(m.triageEndings)
	f(m.verifierCauses)
	f(m.verifierDrops)
	f(m.verifierAdded)
	f(m.verifierLowered)
	f(m.judgements)
	f(m.notifyDecisions)
	f(m.loggedLines)
	f(m.ready)
	f(m.startSeconds)
	f(m.startHistory)
	f(m.shadow)
	f(m.readsFailing)
	f(m.llmInfo)
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_build_info", Help: "Always 1; the labels say what's running."}, []string{"version", "revision"})
	build.WithLabelValues(version.String(), version.Revision).Set(1)
	f(build)
	f(collectors.NewGoCollector())
	f(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// ToolCall counts a tool call in triage. With Ended and Verified, metrics are triage's agent.Observer.
func (m *metrics) ToolCall(tool, outcome string) { m.toolCalls.WithLabelValues(tool, outcome).Inc() }

// Ended counts how a triage's conversation ended.
func (m *metrics) Ended(ending string) { m.triageEndings.WithLabelValues(ending).Inc() }

// Verified counts what the verifier did to an answer.
func (m *metrics) Verified(v agent.Verification) {
	m.verifierCauses.WithLabelValues("kept").Add(float64(v.Kept))
	m.verifierCauses.WithLabelValues("dropped").Add(float64(len(v.Drops)))
	for _, r := range v.Drops {
		m.verifierDrops.WithLabelValues(r).Inc()
	}
	for _, by := range v.Added {
		m.verifierAdded.WithLabelValues(by).Inc()
	}
	for _, r := range v.Lowered {
		m.verifierLowered.WithLabelValues(r).Inc()
	}
}

// loggedLine counts a line Detective logged. It's the logging controller's LineCounter.
func (m *metrics) loggedLine(level, component string) {
	if component == "" {
		component = "none"
	}
	m.loggedLines.WithLabelValues(level, component).Inc()
}

// judged counts one of f's judgements, of kind first, again or untriaged.
func (m *metrics) judged(f finding.Finding, kind string, min config.Severity) {
	prompt := f.Prompt
	if prompt == "" {
		prompt = "none"
	}
	m.judgements.WithLabelValues(kind, prompt, f.Verdict.Verdict, strconv.FormatBool(f.Notifiable(min))).Inc()
}

// llmUsage counts what LLM requests for purpose cost.
func (m *metrics) llmUsage(purpose string, u agent.Usage, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.llmRequests.WithLabelValues(purpose, result).Add(float64(max(u.Requests, 1)))
	m.llmRetries.WithLabelValues(purpose).Add(float64(u.Retries))
	m.llmTokens.WithLabelValues(purpose, "prompt").Add(float64(u.PromptTokens))
	m.llmTokens.WithLabelValues(purpose, "completion").Add(float64(u.CompletionTokens))
}

// observeQuery is the query layer's Observer. A traced query's duration carries its trace as an exemplar.
func (m *metrics) observeQuery(ctx context.Context, r query.Request) {
	result := "ok"
	if r.Err != nil {
		result = "error"
	}
	m.queries.WithLabelValues(r.Backend, result).Inc()
	observe(ctx, m.queryDuration.WithLabelValues(r.Backend), r.Took)
}

// observeLLM is the LLM client's Observer.
func (m *metrics) observeLLM(ctx context.Context, purpose string, took time.Duration, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	observe(ctx, m.llmDuration.WithLabelValues(purpose, result), took)
}

// observe records took, with the trace ctx is in as an exemplar when it's traced.
func observe(ctx context.Context, o prometheus.Observer, took time.Duration) {
	if id := tracing.TraceID(ctx); id != "" {
		if eo, ok := o.(prometheus.ExemplarObserver); ok {
			eo.ObserveWithExemplar(took.Seconds(), prometheus.Labels{"trace_id": id})
			return
		}
	}
	o.Observe(took.Seconds())
}

func (m *metrics) observe(res detect.Result, started time.Time, to time.Time, active []detect.Signal, open []correlate.Candidate, intake *detect.Intake) {
	result := "ok"
	if len(res.Errors) > 0 {
		result = "error"
		m.errors.Add(float64(len(res.Errors)))
	}
	m.evaluations.WithLabelValues(result).Inc()
	m.lastEvaluation.SetToCurrentTime()
	m.evaluatedUpTo.Set(float64(to.Unix()))
	m.duration.Set(time.Since(started).Seconds())
	for _, s := range res.Opened {
		m.signalsOpened.WithLabelValues(s.Detector).Inc()
	}
	for _, ch := range res.Changes {
		m.changes.WithLabelValues(ch.Kind).Inc()
	}
	m.signalsActive.Reset()
	for _, s := range active {
		m.signalsActive.WithLabelValues(s.Detector).Inc()
	}
	if intake != nil {
		for _, s := range intake.Active() {
			m.signalsActive.WithLabelValues(s.Detector).Inc()
		}
		m.logLines.Add(float64(intake.Lines - m.logLinesSeen))
		m.logLinesSeen = intake.Lines
		m.templates.Set(float64(intake.Templates()))
		m.unclassified.Set(float64(intake.Waiting()))
		for k, n := range intake.Events() {
			class := k.Class
			if class == "" {
				class = "unknown"
			}
			m.logEvents.WithLabelValues(k.Group, k.Workload, class).Add(float64(n))
		}
	}
	m.candidatesOpen.Set(float64(len(open)))
}

// flag is 1 for true, 0 for false, as gauges say yes and no.
func flag(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
