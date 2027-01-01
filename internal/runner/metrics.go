package runner

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/logmine"
	"github.com/Scrin/detective/internal/memlimit"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/traces"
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
	candidates       *prometheus.CounterVec
	merged           prometheus.Counter
	sealed           prometheus.Counter
	candidatesOpen   prometheus.Gauge
	errors           prometheus.Counter
	logLines         *prometheus.CounterVec
	templates        prometheus.Gauge
	annotations      *prometheus.CounterVec
	annotationErrors prometheus.Counter
	unwritten        prometheus.Gauge
	annotationsLost  prometheus.Counter
	skipped          *prometheus.GaugeVec
	queries          *prometheus.CounterVec
	queryDuration    *prometheus.HistogramVec
	llmDuration      *prometheus.HistogramVec
	llmRequests      *prometheus.CounterVec
	llmRetries       *prometheus.CounterVec
	llmTokens        *prometheus.CounterVec
	llmCached        *prometheus.CounterVec
	llmReasoning     *prometheus.CounterVec
	llmCost          *prometheus.CounterVec
	llmUnpriced      *prometheus.CounterVec
	logEvents        *prometheus.CounterVec
	unclassified     prometheus.Gauge
	findings         *prometheus.CounterVec
	rejudgements     *prometheus.CounterVec
	storeErrors      *prometheus.CounterVec
	storeSeconds     *prometheus.HistogramVec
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
	verifierRaised   *prometheus.CounterVec
	verifierNotes    *prometheus.CounterVec
	judgements       *prometheus.CounterVec
	notifyDecisions  *prometheus.CounterVec
	alertsResolved   *prometheus.CounterVec
	enrichments      *prometheus.CounterVec
	suppressed       *prometheus.CounterVec
	ordinary         *prometheus.CounterVec
	loggedLines      *prometheus.CounterVec
	ready            prometheus.Gauge
	startSeconds     prometheus.Gauge
	startHistory     *prometheus.GaugeVec
	shadow           prometheus.Gauge
	annotationsOn    prometheus.Gauge
	readsFailing     *prometheus.GaugeVec
	llmInfo          *prometheus.GaugeVec

	signalsClosed      *prometheus.CounterVec
	heldBack           *prometheus.CounterVec
	signalSeries       *prometheus.GaugeVec
	signalSeconds      *prometheus.GaugeVec
	seriesEvents       *prometheus.CounterVec
	logReads           *prometheus.CounterVec
	logReadLag         *prometheus.GaugeVec
	logTruncated       *prometheus.CounterVec
	templatesCreated   *prometheus.CounterVec
	classified         *prometheus.CounterVec
	fellBack           prometheus.Counter
	unclassifiedOldest prometheus.Gauge
	signatures         *prometheus.CounterVec
	lokiHalved         *prometheus.CounterVec
	links              *prometheus.CounterVec
	linksRefused       *prometheus.CounterVec
	candidateSignals   prometheus.Histogram
	resumed            prometheus.Counter
	triageWait         *prometheus.HistogramVec
	triageSeconds      *prometheus.HistogramVec
	evidenceItems      *prometheus.CounterVec
	evidenceMissing    *prometheus.CounterVec
	packBytes          prometheus.Histogram
	redactions         *prometheus.CounterVec
	knownValues        *prometheus.GaugeVec
	rejudgeChanges     *prometheus.CounterVec
	llmErrors          *prometheus.CounterVec
	llmPacing          *prometheus.HistogramVec
	amPosts            *prometheus.CounterVec
	storeBytes         *prometheus.GaugeVec
	storeRows          *prometheus.GaugeVec
	snapshotBytes      *prometheus.GaugeVec
}

func newMetrics(reg *prometheus.Registry) *metrics {
	f := func(c prometheus.Collector) { reg.MustRegister(c) }
	m := &metrics{
		evaluations:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_evaluations_total", Help: "Evaluations by result: ok, or error when any query failed."}, []string{"result"}),
		lastEvaluation: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_last_evaluation_timestamp_seconds", Help: "When the last evaluation finished."}),
		evaluatedUpTo:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_evaluated_up_to_timestamp_seconds", Help: "The data time the last evaluation reached."}),
		duration:       prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_last_evaluation_duration_seconds", Help: "How long the last evaluation took."}),
		signalsOpened:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_signals_opened_total", Help: "Signals that started, by detector."}, []string{"detector"}),
		signalsActive:  prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_signals_active", Help: "Signals active now, by detector."}, []string{"detector"}),
		changes:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_changes_total", Help: "Changes recorded, by kind."}, []string{"kind"}),
		candidates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_candidates_opened_total", Help: "Candidates that opened, by whether they recurred: true when earlier ones happened at the same time of day.",
		}, []string{"recurring"}),
		merged:         prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_candidates_merged_total", Help: "Candidates folded into an older one when a signal linked them."}),
		sealed:         prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_candidates_sealed_total", Help: "Candidates sealed as their findings had all the judgements they get: signals that link to them open candidates of their own."}),
		candidatesOpen: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_candidates_open", Help: "Candidates open now."}),
		errors:         prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_evaluation_errors_total", Help: "Query and read errors during evaluation."}),
		logLines:       prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_log_lines_read_total", Help: "Log lines read, by scope."}, []string{"scope"}),
		templates:      prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_log_templates", Help: "Log templates the miner knows."}),
		annotations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_annotations_written_total", Help: "Grafana annotations written, by op: created, updated or deleted.",
		}, []string{"op"}),
		annotationErrors: prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_annotation_errors_total", Help: "Grafana annotation writes that failed."}),
		unwritten: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "detective_annotations_unwritten",
			Help: "Candidates whose annotation's last write failed and is tried again each evaluation, for up to an hour.",
		}),
		annotationsLost: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "detective_annotations_given_up_total",
			Help: "Annotation writes given up after an hour of failures: the annotation stays as Grafana last took it.",
		}),
		skipped:     prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_signal_skipped", Help: "1 for each catalogue signal skipped because its metric has no series."}, []string{"signal"}),
		queries:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_queries_total", Help: "Requests sent to the metrics store and Loki, by backend and result: ok or error."}, []string{"backend", "result"}),
		llmRequests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_llm_requests_total", Help: "LLM requests by purpose and result: ok, or error once retries ran out."}, []string{"purpose", "result"}),
		llmRetries:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_llm_retries_total", Help: "LLM requests repeated after a 429 or a server error, by purpose."}, []string{"purpose"}),
		llmTokens:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_llm_tokens_total", Help: "LLM tokens by purpose and kind: prompt or completion."}, []string{"purpose", "kind"}),
		llmCached: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_llm_cached_tokens_total", Help: "Prompt tokens the provider served from its cache, by purpose: part of the prompt's.",
		}, []string{"purpose"}),
		llmReasoning: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_llm_reasoning_tokens_total", Help: "Completion tokens the model spent reasoning, by purpose: part of the completion's.",
		}, []string{"purpose"}),
		llmCost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_llm_cost_total", Help: "What LLM requests cost, by purpose and llm.currency: at llm.prices, or as the provider reported.",
		}, []string{"purpose", "currency"}),
		llmUnpriced: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_llm_unpriced_requests_total", Help: "LLM requests with no cost, by purpose: their model has no price in llm.prices, and the provider reported none.",
		}, []string{"purpose"}),
		logEvents:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_log_events_total", Help: "Log lines read from the scopes, by entity group, workload and class: error, warning, info, debug, or unknown while unclassified."}, []string{"group", "workload", "class"}),
		unclassified:  prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_log_templates_unclassified", Help: "Log templates waiting for the classifier."}),
		findings:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_findings_total", Help: "Findings, by verdict and verified severity."}, []string{"verdict", "severity"}),
		rejudgements:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_rejudgements_total", Help: "Findings judged again because signals joined their candidate, by result: done; failed, when the LLM couldn't be reached in time; or capped, when the limit held one back."}, []string{"result"}),
		storeErrors:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_store_errors_total", Help: "Store reads and writes that failed, by what they were about: candidate, finding, cursor, templates, baselines, classifications, metricml, alerts or read."}, []string{"op"}),
		notifications: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_notifications_total", Help: "Findings sent to Alertmanager, by result."}, []string{"result"}),
		feedback:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_feedback_total", Help: "Feedback recorded on findings: useful, noise or wrong-cause."}, []string{"feedback"}),
		pendingTriage: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_triage_pending", Help: "Candidates waiting for triage."}),
		triageOldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "detective_triage_oldest_pending_seconds",
			Help: "How long the candidate that has waited longest for triage has waited past the time its triage was meant to start, at the last evaluation; 0 when none waits.",
		}),
		unsent: prometheus.NewGauge(prometheus.GaugeOpts{Name: "detective_notifications_unsent", Help: "Findings whose notification failed and is tried again each evaluation."}),
		toolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_tool_calls_total",
			Help: "Tool calls the model asked for in triage, by tool (other for one that doesn't exist) and outcome: ok, empty, cut, error or refused.",
		}, []string{"tool", "outcome"}),
		triageEndings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_triage_endings_total",
			Help: "How triage conversations ended: answered, asked (for the verdict, after an answer that wasn't one), forced_final (asked for the verdict when the tool rounds ran out), repaired or failed.",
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
		verifierRaised: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_verifier_severity_raised_total",
			Help: "Severities the verifier raised, by reason: fault (an anomaly below warning with a signature hit that's a failure in itself).",
		}, []string{"reason"}),
		verifierNotes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_verifier_alert_notes_total",
			Help: "Notes on alerts the verifier checked, by outcome: kept, joined (to an earlier one on the same alert rule), or dropped (on an alert the candidate doesn't hold).",
		}, []string{"outcome"}),
		judgements: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_judgements_total",
			Help: "Judgements of candidates, by kind (first: its first triage; again: judged again after signals joined; untriaged: critical without the LLM), triage prompt (none without the LLM), verdict and whether they'd notify.",
		}, []string{"kind", "prompt", "verdict", "would_notify"}),
		notifyDecisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_notify_decisions_total",
			Help: "What the notification gate decided for each judgement: notify, changed, shadow, daily_cap, not_anomaly, low_confidence, below_min_severity, suppressed, enriched, noise, or cap_freed for a finding the daily cap held back, sent once it had room.",
		}, []string{"decision"}),
		alertsResolved: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_notifications_resolved_total",
			Help: "Alerts of findings resolved, by reason (ended: with the finding; rejudged: a judgement again didn't notify; rechecked: the check of an alert firing long didn't notify; noise: marked noise); in shadow mode, those that would have been.",
		}, []string{"reason"}),
		enrichments: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_enrichments_total",
			Help: "Enrichments of the alerts that joined candidates, by result: sent, updated, resolved, error, shadow or daily_cap.",
		}, []string{"result"}),
		suppressed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_suppressed_total",
			Help: "Candidates a suppression rule held back, by rule and action: quiet (judged, never notifies) or skip_triage (not judged).",
		}, []string{"rule", "action"}),
		ordinary: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_ordinary_bursts_total",
			Help: "Ended candidates a burst opened, by what the trial rule for ordinary bursts would have done: held (never triaged), released (triaged later) or judged (as without it).",
		}, []string{"outcome"}),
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
		storeSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_store_seconds", Help: "How long store calls took, the web UI's reads included, by what they were about and result.",
			Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 10},
		}, []string{"op", "result"}),
		llmDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_llm_request_duration_seconds", Help: "How long LLM requests took, retries and pacing included, by purpose and result.",
			Buckets: []float64{1, 2.5, 5, 10, 20, 30, 60, 120, 300},
		}, []string{"purpose", "result"}),

		signalsClosed: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_signals_closed_total", Help: "Signals that ended, by detector."}, []string{"detector"}),
		heldBack: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_signals_held_back_total",
			Help: "Near misses: series past a detector's threshold whose condition didn't hold, by detector and reason: settled, lasting, too_small, usual_pattern, inconsistent or levelled_off.",
		}, []string{"detector", "reason"}),
		signalSeries: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_signal_series", Help: "Series each signal watched at the last evaluation."}, []string{"signal"}),
		signalSeconds: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_signal_evaluation_seconds", Help: "How long each signal took at the last evaluation, its queries included.",
		}, []string{"signal"}),
		seriesEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_series_events_total", Help: "What happened to the series signals watch: appeared, gone, rearmed or settled.",
		}, []string{"event"}),
		logReads: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_log_reads_total", Help: "Reads of a scope's log lines, by scope and result: ok or error."}, []string{"scope", "result"}),
		logReadLag: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_log_read_lag_seconds", Help: "How far behind now the end of each scope's last good read is, at the last evaluation.",
		}, []string{"scope"}),
		logTruncated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_log_reads_truncated_total", Help: "Reads of a scope's log lines cut at the line limit, by scope.",
		}, []string{"scope"}),
		templatesCreated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_log_templates_created_total", Help: "Log templates new to an entity group, by scope.",
		}, []string{"scope"}),
		classified: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_templates_classified_total",
			Help: "Templates the classifier answered for, by class: error, warning, info, debug, or unanswered when the answer left one out.",
		}, []string{"class"}),
		fellBack: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "detective_templates_fell_back_total", Help: "New templates decided by keywords because the classifier hadn't answered in time.",
		}),
		unclassifiedOldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "detective_unclassified_oldest_seconds", Help: "How long the template that has waited longest for the classifier has waited; 0 when none waits.",
		}),
		signatures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_signature_matches_total", Help: "Log lines a failure signature matched, by signature."}, []string{"signature"}),
		lokiHalved: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_loki_requests_halved_total",
			Help: "Loki requests halved because the answer was too big, by what: chunk (a metric query's time range) or page (the lines a read asks for).",
		}, []string{"what"}),
		links: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_signal_links_total",
			Help: "Signals that joined an open candidate, by reason: same_workload, after_restart, host_wide, related_entity, host_level or wave.",
		}, []string{"reason"}),
		linksRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_signal_links_refused_total",
			Help: "Signals that linked to an open candidate only through a member that draws no others in, by reason: join_only (evidence that only joined) or no_scope (a member without a scope, onto a scope new to the candidate).",
		}, []string{"reason"}),
		candidateSignals: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "detective_candidate_signals", Help: "Signals in each candidate when it ended.", Buckets: []float64{1, 2, 3, 5, 10, 20, 50},
		}),
		resumed: prometheus.NewCounter(prometheus.CounterOpts{Name: "detective_candidates_resumed_total", Help: "Candidates an earlier run left open, carried over a restart."}),
		triageWait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_triage_wait_seconds", Help: "From a candidate opening, or growing for a judgement again, to its first triage starting, by kind: first or again.",
			Buckets: []float64{60, 180, 300, 600, 900, 1800, 3600, 7200, 21600},
		}, []string{"kind"}),
		triageSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_triage_seconds", Help: "How long one triage took, evidence, LLM requests and tools included, by kind: first or again.",
			Buckets: []float64{10, 30, 60, 120, 300, 600, 1200, 1800, 3600},
		}, []string{"kind"}),
		evidenceItems: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "detective_evidence_items_total", Help: "Items in the evidence packs triage starts from, by kind."}, []string{"kind"}),
		evidenceMissing: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_evidence_missing_total",
			Help: "Evidence the pack builder wanted and couldn't read, by item: series, context, fields, breakdown, alerts, silences or past.",
		}, []string{"item"}),
		packBytes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "detective_evidence_pack_bytes", Help: "The size of each evidence pack, before tool calls add to it.",
			Buckets: []float64{2048, 4096, 8192, 16384, 32768, 65536, 131072, 262144},
		}),
		redactions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_redactions_total", Help: "Values masked before text went to the LLM, by mask: secret, ip, email, url or a configured pattern's name.",
		}, []string{"mask"}),
		knownValues: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_redact_known_values", Help: "Values of each label in redact.mask_labels learnt, which are masked wherever they're written.",
		}, []string{"label"}),
		rejudgeChanges: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_rejudgement_changes_total", Help: "Judgements again that switched whether the finding notifies, from and to: notify or quiet.",
		}, []string{"from", "to"}),
		llmErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_llm_errors_total",
			Help: "LLM requests that failed once retries ran out, by purpose and class: timeout, canceled, rate_limited, server, client, response or transport.",
		}, []string{"purpose", "class"}),
		llmPacing: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_llm_pacing_wait_seconds", Help: "How long each LLM request attempt waited for requests_per_minute, by purpose.",
			Buckets: []float64{0.1, 1, 5, 10, 30, 60, 120, 300},
		}, []string{"purpose"}),
		amPosts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_alertmanager_posts_total", Help: "Posts of alerts to each Alertmanager, by result: ok or error.",
		}, []string{"alertmanager", "result"}),
		storeBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_store_bytes", Help: "The size of each of the store's tables, with its indexes and TOAST.",
		}, []string{"table"}),
		storeRows: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_store_rows", Help: "Rows in each of the store's tables."}, []string{"table"}),
		snapshotBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "detective_snapshot_bytes", Help: "The size of the snapshots a restart starts from, by kind: baselines or log_rates.",
		}, []string{"kind"}),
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
	f(m.sealed)
	f(m.candidatesOpen)
	f(m.errors)
	f(m.logLines)
	f(m.templates)
	f(m.annotations)
	f(m.annotationErrors)
	f(m.unwritten)
	f(m.annotationsLost)
	f(m.skipped)
	f(m.queries)
	f(m.queryDuration)
	f(m.llmDuration)
	f(m.llmRequests)
	f(m.llmRetries)
	f(m.rejudgements)
	f(m.storeErrors)
	f(m.llmTokens)
	f(m.llmCached)
	f(m.llmReasoning)
	f(m.llmCost)
	f(m.llmUnpriced)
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
	f(m.verifierRaised)
	f(m.verifierNotes)
	f(m.judgements)
	f(m.notifyDecisions)
	f(m.alertsResolved)
	f(m.enrichments)
	f(m.suppressed)
	f(m.ordinary)
	f(m.loggedLines)
	f(m.ready)
	f(m.startSeconds)
	f(m.startHistory)
	f(m.shadow)
	f(m.readsFailing)
	f(m.llmInfo)
	for _, c := range []prometheus.Collector{
		m.signalsClosed, m.heldBack, m.signalSeries, m.signalSeconds, m.seriesEvents, m.logReads, m.logReadLag, m.logTruncated,
		m.templatesCreated, m.classified, m.fellBack, m.unclassifiedOldest, m.signatures, m.lokiHalved, m.links, m.linksRefused, m.candidateSignals,
		m.resumed, m.triageWait, m.triageSeconds, m.evidenceItems, m.evidenceMissing, m.packBytes, m.redactions, m.knownValues, m.rejudgeChanges,
		m.llmErrors, m.llmPacing, m.amPosts, m.storeBytes, m.storeRows, m.snapshotBytes, m.storeSeconds,
	} {
		f(c)
	}
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_build_info", Help: "Always 1; the labels say what's running."}, []string{"version", "revision"})
	build.WithLabelValues(version.String(), version.Revision).Set(1)
	f(build)
	limit := memlimit.Current()
	memLimit := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "detective_memory_limit_bytes",
		Help: "Go's soft memory limit, by where it came from: GOMEMLIMIT, or 90% of the container's limit or the machine's memory; 0 with none.",
	}, []string{"source"})
	memLimit.WithLabelValues(limit.Source).Set(float64(limit.Bytes))
	f(memLimit)
	// go_gc_heap_live_bytes besides the defaults: the heap left after the last collection, which the limit is about.
	f(collectors.NewGoCollector(collectors.WithGoCollectorRuntimeMetrics(collectors.GoRuntimeMetricsRule{Matcher: regexp.MustCompile(`^/gc/heap/live:bytes$`)})))
	f(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// ToolCall counts a tool call in triage. With Ended and Verified, metrics are triage's agent.Observer.
func (m *metrics) ToolCall(tool, outcome string) { m.toolCalls.WithLabelValues(tool, outcome).Inc() }

// zeroCounters creates the series of v at 0 for every combination of values, a list for each of its labels in order.
// A counter's series made at its first event starts at 1, and increase() and rate() see no increase in it: after a
// restart, the shipped alerts that fire on a single event, such as an ERROR logged, wouldn't.
func zeroCounters(v *prometheus.CounterVec, values ...[]string) {
	var each func(lv []string)
	each = func(lv []string) {
		if len(lv) == len(values) {
			v.WithLabelValues(lv...)
			return
		}
		for _, x := range values[len(lv)] {
			each(append(lv[:len(lv):len(lv)], x))
		}
	}
	each(nil)
}

// zero creates at 0 the series of the counters whose label values a start knows: those fixed in the code and those
// the configuration names, such as its scopes and suppression rules. Those found only as Detective runs, such as the
// entities in detective_log_events_total, appear at their first event. Triage's, which depend on its prompt and
// tools, are made by zeroTriage.
func (m *metrics) zero(cfg *config.Config) {
	result := []string{"ok", "error"}
	zeroCounters(m.evaluations, result)
	detectors := []string{
		"deviation", "shift", "saturation", "health", "absence", "restart", "version", "reload",
		detect.DetectorTemplate, detect.DetectorSignature, metricml.DetectorName, alerts.DetectorName, traces.DetectorName,
	}
	zeroCounters(m.signalsOpened, detectors)
	zeroCounters(m.signalsClosed, detectors)
	zeroCounters(m.heldBack, []string{"deviation"}, []string{detect.HeldSettled, detect.HeldLasting, detect.HeldTooSmall})
	zeroCounters(m.heldBack, []string{"shift"}, []string{detect.HeldTooSmall, detect.HeldUsualPattern, detect.HeldInconsistent})
	zeroCounters(m.heldBack, []string{"saturation"}, []string{detect.HeldLevelled})
	zeroCounters(m.seriesEvents, []string{detect.SeriesAppeared, detect.SeriesGone, detect.SeriesRearmed, detect.SeriesSettled, detect.SeriesGrown})
	zeroCounters(m.changes, []string{"restart", "version", "reload", "annotation"})
	backends := []string{"prometheus", "loki"}
	if cfg.Detect.Traces.On(cfg.Sources.Tempo != nil) {
		backends = append(backends, query.BackendTempo)
	}
	zeroCounters(m.queries, backends, result)
	zeroCounters(m.lokiHalved, []string{"chunk", "page"})
	scopes := make([]string, len(cfg.Scopes))
	for i, s := range cfg.Scopes {
		scopes[i] = s.Name
	}
	zeroCounters(m.logLines, scopes)
	zeroCounters(m.logReads, scopes, result)
	zeroCounters(m.logTruncated, scopes)
	zeroCounters(m.templatesCreated, scopes)
	zeroCounters(m.classified, []string{"error", "warning", "info", "debug", "unanswered"})
	signatures := make([]string, len(logmine.Signatures))
	for i, s := range logmine.Signatures {
		signatures[i] = s.Name
	}
	zeroCounters(m.signatures, signatures)

	zeroCounters(m.candidates, []string{"true", "false"})
	zeroCounters(m.links, []string{
		correlate.LinkSameWorkload, correlate.LinkAfterRestart, correlate.LinkHostWide,
		correlate.LinkRelatedEntity, correlate.LinkHostLevel, correlate.LinkWave, correlate.LinkAlert,
	})
	zeroCounters(m.linksRefused, []string{correlate.RefusedJoinOnly, correlate.RefusedNoScope, correlate.RefusedSealed, correlate.RefusedNotified})
	if cfg.Detect.OrdinaryBursts == config.OrdinaryMark {
		zeroCounters(m.ordinary, []string{correlate.OrdinaryHeld, correlate.OrdinaryReleased, correlate.OrdinaryJudged})
	}
	for _, s := range cfg.Suppress {
		zeroCounters(m.suppressed, []string{s.Name}, []string{s.Action})
	}

	purposes := []string{"triage", "rejudge", "classify"}
	zeroCounters(m.llmRequests, purposes, result)
	zeroCounters(m.llmRetries, purposes)
	zeroCounters(m.llmTokens, purposes, []string{"prompt", "completion"})
	zeroCounters(m.llmCached, purposes)
	zeroCounters(m.llmReasoning, purposes)
	zeroCounters(m.llmUnpriced, purposes)
	if cfg.LLM != nil {
		zeroCounters(m.llmCost, purposes, []string{cfg.LLM.Currency})
	}
	zeroCounters(m.llmErrors, purposes, []string{
		llm.ErrorTimeout, llm.ErrorCanceled, llm.ErrorRateLimited, llm.ErrorQuota, llm.ErrorServer,
		llm.ErrorClient, llm.ErrorResponse, llm.ErrorTransport,
	})
	zeroCounters(m.evidenceItems, []string{
		"signal", "series", "learned", "context", "fields", "breakdown", "operations", "trace", "self", "changes", "restarts",
		"alerts", "neighbours", "recurrence", "past", "again", "note",
	})
	zeroCounters(m.evidenceMissing, []string{"series", "context", "fields", "breakdown", "counts", "operations", "reasons", "trace", "restarts", "alerts", "silences", "past"})
	zeroCounters(m.redactions, []string{"secret", "ip", "email", "url"})
	zeroCounters(m.triageEndings, []string{agent.EndingAnswered, agent.EndingAsked, agent.EndingForcedFinal, agent.EndingRepaired, agent.EndingFailed})
	zeroCounters(m.verifierCauses, []string{"kept", "dropped"})
	zeroCounters(m.verifierDrops, []string{agent.DropCitation, agent.DropNoEvidence, agent.DropQuote, agent.DropNumber})
	zeroCounters(m.verifierAdded, []string{"quote", "time", "number"})
	zeroCounters(m.verifierLowered, []string{agent.LoweredNotAnomaly, agent.LoweredNotDeterministic, agent.LoweredLLMCap, agent.LoweredUntrusted})
	zeroCounters(m.verifierRaised, []string{agent.RaisedFault})
	zeroCounters(m.verifierNotes, []string{"kept", "joined", "dropped"})

	// The verdicts and severities a finding can have: an expected or inconclusive one is info, an untriaged one
	// critical; and only an anomaly can notify.
	zeroCounters(m.findings, []string{"anomaly"}, []string{string(config.SeverityCritical), string(config.SeverityWarning), string(config.SeverityInfo)})
	zeroCounters(m.findings, []string{"expected", "inconclusive"}, []string{string(config.SeverityInfo)})
	zeroCounters(m.findings, []string{finding.VerdictUntriaged}, []string{string(config.SeverityCritical)})
	zeroCounters(m.judgements, []string{"untriaged"}, []string{"none"}, []string{finding.VerdictUntriaged}, []string{"true", "false"})
	zeroCounters(m.rejudgements, []string{"done", "failed", "capped"})
	zeroCounters(m.rejudgeChanges, []string{"notify", "quiet"}, []string{"notify", "quiet"})
	zeroCounters(m.notifyDecisions, []string{
		"notify", "changed", "shadow", "daily_cap", finding.NotAnomaly, finding.LowConfidence,
		finding.BelowMinSeverity, finding.Suppressed, "enriched", "noise", "cap_freed",
	})
	zeroCounters(m.alertsResolved, []string{"ended", finding.AlertRejudged, finding.AlertRechecked, finding.AlertNoise})
	zeroCounters(m.enrichments, []string{"sent", "updated", "resolved", "error", "shadow", "daily_cap"})
	zeroCounters(m.notifications, result)
	ams := make([]string, len(cfg.Alertmanagers))
	for i := range ams {
		ams[i] = conn.AlertmanagerName(i)
	}
	zeroCounters(m.amPosts, ams, result)
	zeroCounters(m.feedback, []string{"useful", "noise", "wrong-cause"})
	zeroCounters(m.annotations, []string{"created", "updated", "deleted"})
	zeroCounters(m.storeErrors, []string{
		store.OpCandidate, store.OpFinding, store.OpCursor, store.OpTemplates, store.OpBaselines,
		store.OpClassifications, store.OpMetricML, store.OpAlerts, store.OpRead,
	})
	levels := make([]string, len(logging.Names))
	for i, n := range logging.Names {
		levels[i] = strings.ToUpper(n)
	}
	zeroCounters(m.loggedLines, levels, append(slices.Clone(logging.Components), "none"))
}

// zeroTriage creates at 0 the series of triage's counters, for the prompt it judges with and the tools it has: see
// zero.
func (m *metrics) zeroTriage(prompt string, tools []llm.Tool) {
	for _, kind := range []string{"first", "again", "recheck"} {
		zeroCounters(m.judgements, []string{kind}, []string{prompt}, []string{"anomaly"}, []string{"true", "false"})
		zeroCounters(m.judgements, []string{kind}, []string{prompt}, []string{"expected", "inconclusive"}, []string{"false"})
	}
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Function.Name
	}
	zeroCounters(m.toolCalls, names, []string{"ok", "empty", "cut", "error", "refused"})
}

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
	for _, r := range v.Raised {
		m.verifierRaised.WithLabelValues(r).Inc()
	}
	m.verifierNotes.WithLabelValues("kept").Add(float64(v.AlertNotes))
	m.verifierNotes.WithLabelValues("joined").Add(float64(v.AlertNotesJoined))
	m.verifierNotes.WithLabelValues("dropped").Add(float64(v.AlertNotesDropped))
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
	m.llmCached.WithLabelValues(purpose).Add(float64(u.CachedTokens))
	m.llmReasoning.WithLabelValues(purpose).Add(float64(u.ReasoningTokens))
	m.llmUnpriced.WithLabelValues(purpose).Add(float64(u.Unpriced))
	if u.CostFrom != "" {
		m.llmCost.WithLabelValues(purpose, u.Currency).Add(u.Cost)
	}
}

// observeQuery is the query layer's Observer. A traced query's duration carries its trace as an exemplar.
// observeStore records a store call.
func (m *metrics) observeStore(ctx context.Context, op string, took time.Duration, err error) {
	observe(ctx, m.storeSeconds.WithLabelValues(op, result(err)), took)
}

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
		m.llmErrors.WithLabelValues(purpose, llm.ErrorClass(err)).Inc()
	}
	observe(ctx, m.llmDuration.WithLabelValues(purpose, result), took)
}

// paced is the LLM client's Paced.
func (m *metrics) paced(purpose string, waited time.Duration) {
	m.llmPacing.WithLabelValues(purpose).Observe(waited.Seconds())
}

// posted is the notifier's Posted.
func (m *metrics) posted(alertmanager string, err error) {
	m.amPosts.WithLabelValues(alertmanager, result(err)).Inc()
}

// packed counts what an evidence pack holds.
func (m *metrics) packed(p *agent.Pack) {
	for _, e := range p.Items {
		m.evidenceItems.WithLabelValues(e.Kind).Inc()
	}
	m.packBytes.Observe(float64(len(p.String())))
}

// historyTakenUp records how the start took up the signals' history: restored from their snapshots (res.Signals,
// only those), or read whole (res.Cold).
func (m *metrics) historyTakenUp(res detect.Restored) {
	m.startHistory.WithLabelValues("restored").Set(float64(len(res.Signals)))
	m.startHistory.WithLabelValues("read_whole").Set(float64(len(res.Cold)))
}

// rejudged counts a judgement again that switched whether the finding notifies.
func (m *metrics) rejudged(was, is bool) {
	if was != is {
		m.rejudgeChanges.WithLabelValues(notifyOrQuiet(was), notifyOrQuiet(is)).Inc()
	}
}

func notifyOrQuiet(notifies bool) string {
	if notifies {
		return "notify"
	}
	return "quiet"
}

// classes counts the classifier's answer to the templates asked.
func (m *metrics) classes(asked []string, classes map[string]string) {
	for _, c := range classes {
		m.classified.WithLabelValues(c).Inc()
	}
	m.classified.WithLabelValues("unanswered").Add(float64(max(0, len(asked)-len(classes))))
}

// stored sets what the store holds.
func (m *metrics) stored(st store.Stats) {
	for table, n := range st.Bytes {
		m.storeBytes.WithLabelValues(table).Set(float64(n))
	}
	for table, n := range st.Rows {
		m.storeRows.WithLabelValues(table).Set(float64(n))
	}
	for kind, n := range st.Snapshots {
		m.snapshotBytes.WithLabelValues(kind).Set(float64(n))
	}
}

// result is ok or error, by err.
func result(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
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

func (m *metrics) observe(res detect.Result, started, to, now time.Time, active []detect.Signal, open []correlate.Candidate, intake *detect.Intake) {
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
	for _, s := range res.Closed {
		m.signalsClosed.WithLabelValues(s.Detector).Inc()
	}
	for _, h := range res.HeldBack {
		m.heldBack.WithLabelValues(h.Detector, h.Reason).Inc()
	}
	for _, e := range res.SeriesEvents {
		m.seriesEvents.WithLabelValues(e).Inc()
	}
	for _, s := range res.Signals {
		m.signalSeries.WithLabelValues(s.Name).Set(float64(s.Series))
		m.signalSeconds.WithLabelValues(s.Name).Set(s.Took.Seconds())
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
		m.intake(intake.Stats(), intake.LastRead(), now)
		m.templates.Set(float64(intake.Templates()))
		m.unclassified.Set(float64(intake.Waiting()))
		m.unclassifiedOldest.Set(intake.OldestWaiting(now).Seconds())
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

// intake counts what the log intake did since the last evaluation, and how far behind now each scope's reads are.
func (m *metrics) intake(st detect.IntakeStats, lastRead map[string]time.Time, now time.Time) {
	for scope, n := range st.Lines {
		m.logLines.WithLabelValues(scope).Add(float64(n))
	}
	for scope, n := range st.ReadsOK {
		m.logReads.WithLabelValues(scope, "ok").Add(float64(n))
	}
	for scope, n := range st.ReadsFailed {
		m.logReads.WithLabelValues(scope, "error").Add(float64(n))
	}
	for scope, n := range st.Truncated {
		m.logTruncated.WithLabelValues(scope).Add(float64(n))
	}
	for scope, n := range st.NewTemplates {
		m.templatesCreated.WithLabelValues(scope).Add(float64(n))
	}
	for sig, n := range st.Signatures {
		m.signatures.WithLabelValues(sig).Add(float64(n))
	}
	m.fellBack.Add(float64(st.FellBack))
	for scope, t := range lastRead {
		m.logReadLag.WithLabelValues(scope).Set(max(0, now.Sub(t).Seconds()))
	}
}

// flag is 1 for true, 0 for false, as gauges say yes and no.
func flag(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
