package runner

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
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
		queryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "detective_query_duration_seconds", Help: "How long requests to the metrics store and Loki took, by backend.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"backend"}),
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
	build := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "detective_build_info", Help: "Always 1; the labels say what's running."}, []string{"version", "revision"})
	build.WithLabelValues(version.String(), version.Revision).Set(1)
	f(build)
	f(collectors.NewGoCollector())
	f(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// observeQuery is the query layer's Observer.
func (m *metrics) observeQuery(backend string, took time.Duration, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.queries.WithLabelValues(backend, result).Inc()
	m.queryDuration.WithLabelValues(backend).Observe(took.Seconds())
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
	}
	m.candidatesOpen.Set(float64(len(open)))
}
