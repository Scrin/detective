// Package runner is Detective's live loop: every interval it evaluates the detectors, correlates their signals into
// candidates, stores them and shows them as Grafana annotations.
package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pconfig "github.com/prometheus/common/config"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/links"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/memlimit"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/source/grafana"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/suppress"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/otlp"
	"github.com/Scrin/detective/internal/version"
	"github.com/Scrin/detective/internal/webapi"
	"github.com/Scrin/detective/internal/webui"
)

// Startup history for the log template catalogue: a week the first time, a day after that to rebuild rates.
const (
	firstSeed      = 7 * 24 * time.Hour
	laterSeed      = 24 * time.Hour
	saveStateEvery = 10 * time.Minute
	// saveBaselinesEvery is how often the signals' history is saved besides at a stop, for a crash to cost little
	// to read again. It's megabytes, so it's saved seldom.
	saveBaselinesEvery = 6 * time.Hour
	// selfLoadKept is how long Detective keeps the record of its own requests that triage gets.
	selfLoadKept = 26 * time.Hour
	// linksLookup bounds finding the datasources for links into Grafana at start, so a slow Grafana doesn't hold
	// the start up.
	linksLookup = 10 * time.Second
)

// Runner holds the live loop's state.
type Runner struct {
	// rules are the configuration's suppression rules; held, the candidates they hold back, by ID, as last seen.
	rules *suppress.Rules
	held  map[string]*correlate.Suppression
	cfg   *config.Config
	log   *slog.Logger
	clk   clock.Clock
	m     *metrics

	st       *store.Store
	srv      *server.Server
	set      detect.Settings
	engine   *detect.Engine
	intake   *detect.Intake
	corr     *correlate.Correlator
	ann      *finding.Annotator
	grafana  *grafana.Client
	links    *links.Resolver
	work     *worker
	notifier *finding.Notifier
	sources  detect.Sources
	logsQ    *query.Logs
	metricsQ *query.Metrics
	// metricml is the learned models of metric series, when the configuration turns them on; api, what /api
	// serves, which their displays are set on.
	metricml *mlState
	// alerts is the intake of Alertmanager's webhook, with alerts.enabled.
	alerts *alertsState
	// traces is the detector of new kinds of error in traces, when Tempo is configured and answers its query;
	// tracesOff, since when it's been off because Tempo doesn't.
	traces    *traceState
	tracesOff time.Time
	api       *webapi.API
	// load is Detective's record of its own requests, which triage gets as evidence.
	load *query.Load

	// pending holds the candidates waiting for triage; findings, the open candidates' findings. lastSeen keeps
	// the latest snapshot of candidates that may still need triage after they close.
	pending    map[string]*pendingTriage
	findings   map[string]*finding.Finding
	lastSeen   map[string]correlate.Candidate
	annIDs     map[string]int64
	notifiedOn []time.Time
	// enrichedOn are when enrichments were first sent, over the last day, for alerts.enrichment.max_per_day.
	enrichedOn []time.Time
	// capped holds the candidates that grew past the judgements' limit, with how many signals joined, so the log
	// says so once per growth.
	capped map[string]int
	// failing holds the parts of an evaluation whose reads are failing: since when, and the first error.
	failing map[string]readFailure
	// unsent holds the open findings whose notification failed to send, to try again each evaluation; unsentSince
	// is the evaluation that first found it not empty.
	unsent      map[string]bool
	unsentSince time.Time
	// For the Status page's problems: when Grafana refused annotations; the runs of failed LLM work and store
	// operations; the endpoints given credentials over plain HTTP; the signals skipped at start.
	annotationsOff   time.Time
	llmFailing       llmFailure
	storeFailing     failure
	plainCredentials []string
	skipped          []detect.Skipped
	// For the Status page's stats: how Detective is set up, each signal's configuration by name, the last
	// evaluation's per-signal numbers, the last triage, and each Alertmanager's last post.
	setupInfo   Setup
	signalInfo  map[string]config.Signal
	lastSignals []detect.SignalStat
	lastTriage  *LastTriage
	amPosts     map[string]lastPost
	// recheckedAt is when the skipped signals were last checked again.
	recheckedAt time.Time
	// red masks what goes to the LLM, with the LLM only; learnedAt is when it last read the masked labels' values.
	red       *redact.Redactor
	learnedAt time.Time

	// annotated holds each open candidate's annotation and how many signals it showed.
	annotated map[string]annotated
	// unwritten holds the candidates whose annotation's last write failed, to write again each evaluation.
	unwritten map[string]*unwrittenAnnotation
	savedAt   time.Time
	// baselinesSavedAt is when the signals' history was last saved; readWhole, how many signals read theirs whole at
	// start.
	baselinesSavedAt time.Time
	readWhole        int
	// storeCountedAt is when what the store holds was last counted, for metrics.
	storeCountedAt time.Time

	// logs are the components' loggers; levels, the logging levels the API changes; reg, the metrics the summary
	// reads; evaluations, how many there have been, so the first after a start can be told apart.
	logs        loggers
	levels      *logging.Controller
	reg         *prometheus.Registry
	summary     summaryState
	evaluations int
	running     bool

	mu        sync.Mutex
	status    Status
	unhealthy bool
}

type readFailure struct {
	since time.Time
	err   string
}

type annotated struct {
	id      int64
	signals int
}

// annotationRetryFor is how long a failed annotation write is tried again before it's given up.
const annotationRetryFor = time.Hour

// unwrittenAnnotation is a candidate whose annotation's last write failed. It's written again at each evaluation,
// as the candidate is then, until a write goes through or annotationRetryFor has passed since the first failure. It
// lives in memory only: a restart forgets it, and the candidate's next change writes its annotation again.
type unwrittenAnnotation struct {
	// c is the candidate as it was last to be written, with its finding f; an open candidate is taken from the
	// correlator instead, as it is at the retry.
	c correlate.Candidate
	f *finding.Finding
	// id is the annotation, 0 when creating it failed; del, that the candidate was folded into another, so its
	// annotation goes.
	id  int64
	del bool
	// since is the first failure; at, the evaluation of the last, which isn't tried again until the next.
	since time.Time
	at    int
}

// Status is what /api/status shows. It has no log content.
type Status struct {
	Version        string           `json:"version"`
	Started        time.Time        `json:"started"`
	Phase          string           `json:"phase"`
	Interval       string           `json:"interval"`
	LastEvaluation time.Time        `json:"last_evaluation,omitzero"`
	EvaluatedUpTo  time.Time        `json:"evaluated_up_to,omitzero"`
	LastErrors     []string         `json:"last_errors,omitempty"`
	Signals        []string         `json:"signals"`
	Skipped        []detect.Skipped `json:"skipped,omitempty"`
	Scopes         []string         `json:"scopes,omitempty"`
	Templates      int              `json:"templates"`
	Unclassified   int              `json:"unclassified_templates"`
	ActiveSignals  int              `json:"active_signals"`
	OpenCandidates int              `json:"open_candidates"`
	Annotations    string           `json:"annotations"`
	// Problems are what's wrong now, worst first; none when all is well.
	Problems []Problem `json:"problems,omitempty"`
	// Stats are the runner's numbers as of the last evaluation; missing before it, and under detective serve.
	Stats *Stats `json:"stats,omitempty"`
}

// Run runs Detective until ctx ends. log is the root logger; levels controls its levels, for the API.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger, levels *logging.Controller) error {
	r := &Runner{
		cfg: cfg, clk: clock.Real{}, annotated: map[string]annotated{}, logs: newLoggers(log), levels: levels,
		pending: map[string]*pendingTriage{}, findings: map[string]*finding.Finding{}, lastSeen: map[string]correlate.Candidate{}, annIDs: map[string]int64{},
		capped: map[string]int{}, failing: map[string]readFailure{}, unsent: map[string]bool{},
		rules: suppress.New(cfg.Suppress), held: map[string]*correlate.Suppression{},
	}
	r.log = r.logs.runner
	r.status = Status{Version: version.String(), Started: r.clk.Now(), Phase: "starting", Annotations: "off: no sources.grafana"}
	for _, s := range cfg.Scopes {
		r.status.Scopes = append(r.status.Scopes, s.Name)
	}
	err := r.run(ctx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		r.log.Log(context.Background(), logging.LevelNotice, "stopped", "while", "starting")
		return nil //nolint:nilerr // asked to stop while starting: a normal stop, not a failure
	case r.running:
		r.log.Log(context.Background(), logging.LevelCritical, "stopping because of a failure", "err", err)
	default:
		r.log.Log(context.Background(), logging.LevelCritical, "can't start", "err", err)
	}
	return err
}

func (r *Runner) run(ctx context.Context) error {
	cfg := r.cfg
	limit := memlimit.Current()
	attrs := []any{"version", version.String(), "timezone", cfg.Location.String(), "memory_limit", limit.Bytes, "memory_limit_from", limit.Source}
	if r.levels != nil {
		level, components := r.levels.State().Effective.Names()
		attrs = append(attrs, "log_level", level, "log_components", components)
	}
	r.log.Log(ctx, logging.LevelNotice, "starting", attrs...)
	r.logConfiguration()
	r.logRules(ctx)

	r.reg = prometheus.NewRegistry()
	tp, err := r.startTracing(ctx)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(ctx); err != nil {
			r.logs.tracing.Warn("spans not sent at stop", "err", err)
		}
	}()
	sctx, span := tracing.Start(ctx, "start")
	err = r.start(sctx)
	tracing.End(span, &err)
	if err != nil {
		return err
	}
	defer r.st.Close()
	defer r.stopServer()

	err = r.loop(ctx)
	if errors.Is(err, context.Canceled) {
		r.log.Log(context.Background(), logging.LevelNotice, "stopping", "reason", "asked to stop")
		r.saveState(context.Background())
		r.saveBaselines(context.Background())
		r.metricml.stop(context.Background(), r.clk.Now())
		r.log.Log(context.Background(), logging.LevelNotice, "stopped")
		return nil
	}
	return err
}

// startTracing sets up the tracing the config or the OTEL_* variables ask for, and logs what it is.
func (r *Runner) startTracing(ctx context.Context) (*otlp.Provider, error) {
	settings, err := otlp.Resolve(r.cfg, os.Getenv)
	if err != nil {
		return nil, err
	}
	tp, err := otlp.Setup(ctx, settings, otlp.Options{Registerer: r.reg, Log: r.logs.tracing, Command: "run"})
	if err != nil {
		return nil, fmt.Errorf("tracing: %w", err)
	}
	if settings == nil {
		r.logs.tracing.Info("tracing off", "reason", "no tracing section and no OTEL_EXPORTER_OTLP_ENDPOINT")
		return tp, nil
	}
	from := "config"
	if settings.FromEnv {
		from = "OTEL_* variables"
	}
	r.logs.tracing.Info("tracing", "endpoint", settings.URL, "from", from, "sampling", settings.Sampling,
		"evaluation_sampling", settings.EvaluationSampling, "propagate", settings.Propagate, "capture_llm_content", settings.CaptureLLMContent,
		"resource_attributes", settings.Resource)
	return tp, nil
}

// start starts the server, opens the store and sets up everything the loop needs, in the start span. The server
// comes first, so /healthz and /metrics answer while the store waits for its database.
func (r *Runner) start(ctx context.Context) (err error) {
	cfg := r.cfg
	st, err := store.New(cfg.Store, "run")
	if err != nil {
		return err
	}
	r.st = st
	defer func() {
		if err != nil {
			if r.srv != nil {
				r.stopServer()
			}
			_ = st.Close()
		}
	}()

	r.m = newMetrics(r.reg)
	r.m.zero(cfg)
	st.Observe(r.m.observeStore)
	r.m.shadow.Set(flag(cfg.Notify.Shadow))
	r.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "detective_healthy", Help: "1 while /healthz answers healthy."},
		func() float64 { return flag(r.checkHealth() == nil) }))
	if r.levels != nil {
		r.levels.CountLines(r.m.loggedLine)
	}
	// Until the first evaluation, the last one is as old as the process: startup reads history for minutes, and
	// 0 would make "time since the last evaluation" decades and fire stall alerts.
	r.m.lastEvaluation.Set(float64(r.clk.Now().Unix()))
	if r.links, err = links.NewResolver(cfg, r.clk, r.logs.server); err != nil {
		return err
	}
	r.api = &webapi.API{
		Store: st, Clock: r.clk, Config: cfg, Log: r.logs.server, Levels: r.levels, Links: r.links,
		OnFeedback: func(fb string) { r.m.feedback.WithLabelValues(fb).Inc() },
		Pushes:     cfg.MetricML.Enabled,
		Alerts:     cfg.Alerts.Enabled,
	}
	srv, err := server.New(cfg.Server, r.reg, r.health, r.snapshot, r.api, webui.Handler(), r.logs.server)
	if err != nil {
		return err
	}
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("server.listen: %w", err)
	}
	r.srv = srv
	r.logs.server.Info("serving /healthz, /metrics and /api", "addr", srv.Addr(), "web_ui", cfg.Server.WebUI, "tls", cfg.Server.TLS != nil)
	if cfg.Server.WebUI {
		if how, ok := cfg.Server.WebUIAccess(); ok {
			r.logs.server.Info("web UI on every other path", "protected_by", how)
		} else {
			r.logs.server.Warn("web UI on every other path", "protected_by", how)
		}
	}
	if cfg.MetricML.Enabled {
		r.logs.server.Info("remote_write on /api/v1/write", "protected_by", cfg.Server.PushAccess())
	}
	if cfg.Alerts.Enabled {
		r.logs.server.Info("alerts webhook on /api/alertmanager", "protected_by", cfg.Server.AlertsAccess())
	}

	octx, span := tracing.Start(ctx, "open store")
	err = r.openStore(octx)
	tracing.End(span, &err)
	if err != nil {
		return err
	}
	return r.setup(ctx)
}

// Waits while the store can't start: how often to try again at most while the database can't be reached, how often
// to ask whether another Detective still holds the lock, and how often to log that it's still waiting.
const (
	storeRetryMax = 30 * time.Second
	storeLockPoll = 10 * time.Second
	storeWaitLog  = 5 * time.Minute
)

// openStore connects, brings the schema up to date and takes the runner's lock, trying again until it can or ctx
// ends: a database that's down, or slower to start than Detective, and another Detective still running on it, make
// the start wait instead of fail.
func (r *Runner) openStore(ctx context.Context) error {
	wait := time.Second
	var logged time.Time
	for {
		err := r.st.Migrate(ctx)
		holder := ""
		if err == nil {
			holder, err = r.st.Lock(ctx)
		}
		if err == nil && holder == "" {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if now := r.clk.Now(); now.Sub(logged) >= storeWaitLog {
			logged = now
			if err != nil {
				r.logs.store.WarnContext(ctx, "store unreachable", "err", err, "retry_in", wait)
			} else {
				r.logs.store.Log(ctx, logging.LevelNotice, "waiting for the store", "holder", holder,
					"reason", "another Detective runs on this database; this one starts when it stops")
			}
		}
		phase := "starting: waiting for the store"
		if err == nil {
			phase = "starting: waiting for another Detective on the store to stop"
		}
		r.update(func(s *Status) { s.Phase = phase })
		sleep := storeLockPoll
		if err != nil {
			sleep, wait = wait, min(2*wait, storeRetryMax)
		}
		if err := r.clk.Sleep(ctx, sleep); err != nil {
			return err
		}
	}
	r.update(func(s *Status) { s.Phase = "starting" })
	host, database, user := r.st.Target()
	schema, applied := r.st.Schema()
	attrs := []any{"host", host, "database", database, "user", user, "schema", schema, "migrations_applied", applied}
	if st, err := r.st.Stats(ctx); err == nil {
		attrs = append(attrs, "server", st.Server, "bytes", st.Database)
	}
	r.logs.store.InfoContext(ctx, "store opened", attrs...)
	return nil
}

// keepLock checks before each evaluation that this runner still holds the store's lock. If another Detective took
// it while the lock's connection was down, evaluation waits until that one stops; if the database can't be asked,
// the evaluation goes ahead, and its writes fail and count as store failures until the database is back.
func (r *Runner) keepLock(ctx context.Context) error {
	holder, err := r.st.Lock(ctx)
	switch {
	case err != nil:
		r.storeFailed(ctx, "read", err)
		return nil
	case holder == "":
		return nil
	}
	r.logs.store.WarnContext(ctx, "store taken", "holder", holder,
		"reason", "another Detective took this database's lock while this one's connection was down; waiting for it to stop")
	if err := r.openStore(ctx); err != nil {
		return err
	}
	r.update(func(s *Status) { s.Phase = "running" })
	return nil
}

// stopServer stops the HTTP server, waiting a few seconds for requests in flight.
func (r *Runner) stopServer() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.srv.Shutdown(ctx)
}

func (r *Runner) setup(ctx context.Context) error {
	cfg := r.cfg
	eps, err := conn.Build(cfg)
	if err != nil {
		return fmt.Errorf("%w (run `detective check` for details)", err)
	}
	if eps.Prometheus == nil {
		return errors.New("the config has no sources.prometheus, which the detectors read")
	}
	r.warnPlainCredentials(eps)
	r.setupInfo = setupOf(cfg, eps)
	pc, err := prom.New(eps.Prometheus)
	if err != nil {
		return err
	}
	r.load = query.NewLoad(selfLoadKept)
	r.load.Start(r.status.Started)
	observe := func(ctx context.Context, req query.Request) {
		r.m.observeQuery(ctx, req)
		r.load.Observe(ctx, req)
	}
	metricsQ := query.NewMetrics(pc, 4)
	metricsQ.Observe = observe
	metricsQ.Log = r.logs.query
	signals, err := detect.Signals(cfg.CustomSignals, cfg.Detect.Disable)
	if err != nil {
		return err
	}
	sources := detect.Sources{Metrics: metricsQ}
	var logsQ *query.Logs
	if eps.Loki != nil {
		logsQ = query.NewLogs(loki.New(eps.Loki))
		logsQ.Observe = observe
		logsQ.Halved = func(what string) { r.m.lokiHalved.WithLabelValues(what).Inc() }
		logsQ.Log = r.logs.query
		sources.Logs = logsQ
		signals = append(signals, detect.ScopeSignals(cfg.Scopes)...)
	}
	r.sources, r.logsQ, r.metricsQ = sources, logsQ, metricsQ
	if cfg.LLM != nil {
		// Made before the learned models start, so it learns the masked labels' values of the series they restore.
		if r.red, err = redact.ForConfig(cfg); err != nil {
			return fmt.Errorf("redact: %w", err)
		}
		r.red.Counted = func(mask string) { r.m.redactions.WithLabelValues(mask).Inc() }
	}

	now := r.clk.Now()
	scrape := detect.ScrapeInterval(ctx, metricsQ, now)
	r.set = detect.NewSettings(cfg.Detect, cfg.Location, scrape)
	r.log.Info("scrape interval", "detected", scrape, "evaluation_interval", r.set.Interval)
	mapping := inventory.NewMapping(cfg.Entities)
	r.engine = detect.New(r.set, sources, mapping, signals, r.logs.detect)
	if err := r.startMetricML(ctx, pc, observe, mapping, scrape, now); err != nil {
		return fmt.Errorf("metricml: %w", err)
	}
	if err := r.startAlerts(ctx, eps, mapping, now); err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	r.signalInfo = map[string]config.Signal{}
	for _, s := range signals {
		r.signalInfo[s.Name] = s
	}
	pctx, span := tracing.Start(ctx, "prune signals")
	skipped := r.engine.Prune(pctx, now)
	span.SetAttributes(attribute.Int("detective.signals", len(r.engine.Names())), attribute.Int("detective.skipped", len(skipped)))
	span.End()
	r.skipped, r.recheckedAt = skipped, now
	for _, s := range skipped {
		r.m.skipped.WithLabelValues(s.Name).Set(1)
		r.logs.detect.Info("signal skipped", "signal", s.Name, "reason", s.Reason)
	}
	if err := r.restoreBaselines(ctx, now); err != nil {
		return err
	}
	r.update(func(s *Status) {
		s.Interval, s.Signals, s.Skipped = r.set.Interval.String(), r.engine.Names(), skipped
	})

	if logsQ != nil && len(cfg.Scopes) > 0 {
		r.intake = detect.NewIntake(r.set, logsQ, cfg.Scopes, mapping)
		r.intake.Log = r.logs.intake
		templates, known, err := r.st.Templates(ctx)
		if err != nil {
			return err
		}
		r.intake.Restore(templates, known)
		if cfg.LLM != nil {
			// Stored classes first, so reading history doesn't queue templates already classified.
			classes, err := r.st.Classes(ctx)
			if err != nil {
				return err
			}
			r.intake.SetClasses(classes)
			r.intake.Wait = classifyWait
		}
		seedFrom := now.Add(-firstSeed)
		if len(templates) > 0 {
			seedFrom = now.Add(-laterSeed)
			// Rates an earlier run saved spare reading the day again: only what it hadn't read yet.
			snaps, err := r.st.Snapshots(ctx, detect.IntakeSnapshot)
			if err != nil {
				return err
			}
			var snap detect.Snapshot
			if len(snaps) > 0 {
				snap = snaps[0]
			}
			if readTo, why := r.intake.RestoreSnapshot(snap); why != "" {
				r.logs.intake.InfoContext(ctx, "log rates not restored", "reason", why)
			} else {
				seedFrom = later(seedFrom, readTo)
				r.logs.intake.InfoContext(ctx, "log rates restored", "read_to", readTo.UTC())
			}
		}
		seed := now.Sub(seedFrom)
		r.logs.intake.InfoContext(ctx, "reading log history to learn templates and their rates", "hours", seed.Hours(), "scopes", len(cfg.Scopes))
		started := time.Now()
		hctx, span := tracing.Start(ctx, "read log history", trace.WithAttributes(attribute.Float64("detective.hours", seed.Hours())))
		err = r.intake.Seed(hctx, seedFrom, now.Add(-time.Duration(cfg.Detect.Lag)))
		span.SetAttributes(tracing.Lines.Int(r.intake.Lines), tracing.Templates.Int(r.intake.Templates()))
		tracing.End(span, &err)
		if err != nil {
			return err
		}
		r.logs.intake.InfoContext(ctx, "log history read", "lines", r.intake.Lines, "templates", r.intake.Templates(), "duration", time.Since(started).Round(time.Second))
		r.saveState(ctx)
	}

	if err := r.startTraces(ctx, eps, observe, mapping, now); err != nil {
		return err
	}

	r.corr = newCorrelator(cfg)
	starts, err := r.st.Starts(ctx, now.AddDate(0, 0, -(correlate.RecurrenceDays+1)))
	if err != nil {
		return err
	}
	r.corr.Remember(starts)

	if eps.Grafana != nil {
		// Find where links into Grafana open now, to log it; a failure is tried again when links are needed.
		lctx, cancel := context.WithTimeout(ctx, linksLookup)
		r.links.Builder(lctx)
		cancel()
		r.grafana = grafana.New(eps.Grafana)
		ep := eps.GrafanaAnnotations
		if ep == nil {
			ep = eps.Grafana
		}
		if cfg.Notify.GrafanaAnnotations.Disabled {
			r.update(func(s *Status) { s.Annotations = "off: notify.grafana_annotations.disabled" })
		} else {
			r.ann = finding.NewAnnotator(ep, cfg.Notify.GrafanaAnnotations.Tags, cfg.Server.ExternalURL)
			r.update(func(s *Status) { s.Annotations = "on" })
			r.reg.MustRegister(r.m.annotationsOn)
			r.m.annotationsOn.Set(1)
		}
	}

	ectx, span := tracing.Start(ctx, "resume left-open candidates")
	err = r.resumeLeftOpen(ectx)
	tracing.End(span, &err)
	if err != nil {
		return err
	}
	// The daily cap counts the last 24 hours' notifications, an earlier run's too, so a restart doesn't free it.
	if r.notifiedOn, err = r.st.NotifiedSince(ctx, now.Add(-24*time.Hour)); err != nil {
		return err
	}
	if cfg.LLM != nil {
		if err := r.startWorker(ctx, eps, observe); err != nil {
			return fmt.Errorf("llm: %w", err)
		}
		// Triage waiting when Detective stopped lives in memory; take it up again for candidates young enough.
		waiting, err := r.st.UntriagedCandidates(ctx, now.Add(-finding.TriageWindow))
		if err != nil {
			return err
		}
		for _, c := range waiting {
			r.lastSeen[c.ID] = c.Candidate
			if c.AnnotationID != 0 {
				r.annIDs[c.ID] = c.AnnotationID
			}
			if r.hold(ctx, c.Candidate, r.suppression(c.Candidate)) {
				continue
			}
			r.pending[c.ID] = &pendingTriage{due: now, first: c.Start, wanted: c.Start.Add(settleFor)}
		}
		if len(waiting) > 0 {
			r.logs.triage.Info("triaging candidates an earlier run left waiting", "candidates", len(waiting))
		}
	}
	return nil
}

func (r *Runner) loop(ctx context.Context) error {
	lag := time.Duration(r.cfg.Detect.Lag)
	last := r.clk.Now().Add(-lag)
	r.update(func(s *Status) { s.Phase = "running" })
	r.running = true
	r.startSummary(r.clk.Now())
	r.log.Info("running", "interval", r.set.Interval, "lag", lag, "signals", len(r.engine.Names()))
	for {
		due := last.Truncate(r.set.Interval).Add(r.set.Interval).Add(lag)
		if err := r.clk.Sleep(ctx, due.Sub(r.clk.Now())); err != nil {
			return err
		}
		if err := r.keepLock(ctx); err != nil {
			return err
		}
		to := r.clk.Now().Add(-lag)
		r.tick(ctx, last, to)
		last = to
	}
}

// finishWithin is how long an evaluation may go on with what it found once Detective is asked to stop. It's short, as
// what the stop saves after it, seconds of work with many learned models, matters more, and Docker kills a container
// 10 seconds after asking it to stop unless told otherwise.
const finishWithin = 3 * time.Second

// finishing returns a context with ctx's values for what an evaluation does with what it found: it ends finishWithin
// after ctx does, counted from now when ctx has ended already, or when the function returned is called.
func (r *Runner) finishing(ctx context.Context) (context.Context, context.CancelFunc) {
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-ctx.Done():
		case <-fctx.Done():
			return
		}
		t := time.NewTimer(finishWithin)
		defer t.Stop()
		select {
		case <-t.C:
			r.log.WarnContext(fctx, "evaluation cut short by the stop", "after", finishWithin,
				"effect", "what it found and hadn't saved or sent yet is lost, unless it still holds after the next start")
			cancel()
		case <-fctx.Done():
		}
	}()
	return fctx, cancel
}

// tick evaluates everything after from, up to and including to. Each evaluation is a trace of its own.
func (r *Runner) tick(ctx context.Context, from, to time.Time) {
	started := time.Now()
	ctx, span := tracing.Start(ctx, tracing.EvaluationSpan, trace.WithNewRoot(), trace.WithAttributes(
		tracing.From.String(from.UTC().Format(time.RFC3339)), tracing.To.String(to.UTC().Format(time.RFC3339)),
		attribute.Bool("detective.first", r.evaluations == 0)))
	defer span.End()
	r.classify(ctx)
	r.recheckSkipped(ctx)
	r.learnMasked(ctx)
	res := r.engine.Evaluate(ctx, from, to)
	if r.intake != nil {
		lr := r.intake.Evaluate(ctx, from, to)
		res.Opened = append(res.Opened, lr.Opened...)
		res.Closed = append(res.Closed, lr.Closed...)
		res.Errors = append(res.Errors, lr.Errors...)
	}
	r.evaluateTraces(ctx, from, to, &res)
	if r.metricml != nil {
		r.metricml.evaluate(ctx, to, &res)
	}
	r.alerts.evaluate(ctx, r, to, &res)
	if r.grafana != nil {
		as, err := r.grafana.Annotations(ctx, from, to, 100)
		if err != nil {
			res.Errors = append(res.Errors, &detect.ReadError{Part: "grafana annotations", Err: err})
		}
		res.Changes = append(res.Changes, detect.AnnotationChanges(as, r.cfg.Notify.GrafanaAnnotations.Tags)...)
	}
	// What was found is saved, shown and sent even when Detective has been asked to stop meanwhile: the next start
	// evaluates from its own start on, so it would find it again only if it still holds.
	reading := ctx
	ctx, finished := r.finishing(ctx)
	defer finished()
	cctx, cspan := tracing.Start(ctx, "correlate")
	opened, closed, merged := r.corr.Update(res, to)
	active := r.engine.Active()
	if r.intake != nil {
		active = append(active, r.intake.Active()...)
	}
	active = append(active, r.traceSignals()...)
	active = append(active, r.metricml.active()...)
	active = append(active, r.alerts.active()...)
	r.corr.Refresh(active)
	r.markOrdinary(cctx, to)
	cspan.SetAttributes(attribute.Int("detective.signals.opened", len(res.Opened)), attribute.Int("detective.signals.closed", len(res.Closed)),
		attribute.Int("detective.changes", len(res.Changes)), attribute.Int("detective.candidates.opened", len(opened)),
		attribute.Int("detective.candidates.closed", len(closed)), attribute.Int("detective.candidates.merged", len(merged)))
	cspan.End()
	if len(res.Changes) > 0 && r.logs.correlate.Enabled(ctx, slog.LevelDebug) {
		kinds := map[string]int{}
		for _, ch := range res.Changes {
			kinds[ch.Kind]++
		}
		r.logs.correlate.DebugContext(ctx, "changes read", "changes", len(res.Changes), "kinds", kinds)
	}
	for _, j := range r.corr.Joins() {
		r.m.links.WithLabelValues(cmp.Or(j.Reason, "other")).Inc()
		r.logs.correlate.DebugContext(cctx, "signal joined candidate", "signal", j.Signal, "candidate", j.Candidate, "why", j.Why)
	}
	for _, f := range r.corr.Refused() {
		r.m.linksRefused.WithLabelValues(f.Reason).Inc()
		r.logs.correlate.DebugContext(cctx, "signal link refused", "signal", f.Signal, "candidate", f.Candidate, "through", f.Through, "reason", f.Reason)
	}
	for _, a := range r.corr.Attached() {
		r.logs.correlate.DebugContext(cctx, "change attached", "candidate", a.Candidate, "change", a.Change.Kind, "at", a.Change.At.UTC(),
			"entity", a.Change.Entity.String(), "detail", a.Change.Detail)
	}

	for _, m := range merged {
		if a, ok := r.annotated[m.ID]; ok {
			r.unannotate(ctx, m.ID, a.id)
			delete(r.annotated, m.ID)
		} else if w := r.unwritten[m.ID]; w != nil {
			// A failed create left nothing in Grafana to delete; a failed update left an annotation that goes.
			if w.id == 0 {
				delete(r.unwritten, m.ID)
			} else {
				w.del = true
			}
		}
		if err := r.st.DeleteCandidate(ctx, m.ID); err != nil {
			r.storeFailed(ctx, "candidate", err, "candidate", m.ID)
		}
		delete(r.pending, m.ID)
		r.endFinding(ctx, m.ID, to, to)
		r.m.merged.Inc()
		span.AddEvent("candidate merged", trace.WithAttributes(tracing.Candidate.String(m.ID), attribute.String("detective.into", m.Into)))
		r.logs.correlate.InfoContext(ctx, "candidate merged", "id", m.ID, "into", m.Into)
		delete(r.held, m.ID)
	}
	for _, c := range opened {
		r.save(ctx, c)
		r.annotate(ctx, c, 0)
		r.m.candidates.WithLabelValues(strconv.FormatBool(len(c.Recurrence) > 0)).Inc()
		span.AddEvent("candidate opened", trace.WithAttributes(tracing.Candidate.String(c.ID), tracing.CandidateName.String(c.Title),
			attribute.Int("detective.signals", len(c.Signals))))
		r.logs.correlate.InfoContext(ctx, "candidate opened", "id", c.ID, "title", c.Title, "critical", c.Critical, "signals", len(c.Signals),
			"changes", len(c.Changes), "recurred_on", len(c.Recurrence))
		if skip := r.hold(ctx, c, r.suppression(c)); r.work != nil && !skip {
			link, _ := tracing.LinkTo(ctx)
			r.pending[c.ID] = &pendingTriage{due: to.Add(settleFor), first: to, wanted: to.Add(settleFor), found: link, signals: settling(c)}
			r.logs.triage.DebugContext(ctx, "triage queued", "candidate", c.ID, "due", to.Add(settleFor).UTC())
		}
	}
	for _, c := range r.corr.Open() {
		r.save(ctx, c)
		if a, ok := r.annotated[c.ID]; ok && a.signals != len(c.Signals) {
			r.annotate(ctx, c, a.id)
		}
	}
	for _, c := range closed {
		r.save(ctx, c)
		if a, ok := r.annotated[c.ID]; ok {
			r.annotate(ctx, c, a.id)
			delete(r.annotated, c.ID)
		} else if w := r.unwritten[c.ID]; w != nil {
			// Its annotation was never created: the retry creates it as the candidate ended.
			w.c, w.f = c, cmp.Or(r.findings[c.ID], w.f)
		}
		r.endFinding(ctx, c.ID, c.End, to)
		r.summary.closed++
		r.m.candidateSignals.Observe(float64(len(c.Signals)))
		if c.Ordinary != nil {
			r.m.ordinary.WithLabelValues(c.Ordinary.Outcome()).Inc()
			r.logs.correlate.InfoContext(ctx, "ordinary burst rule tried", "candidate", c.ID, "outcome", c.Ordinary.Outcome(), "why", c.Ordinary.Why)
		}
		r.metricml.closed(c)
		span.AddEvent("candidate closed", trace.WithAttributes(tracing.Candidate.String(c.ID)))
		r.logs.correlate.InfoContext(ctx, "candidate closed", "id", c.ID, "title", c.Title, "minutes", c.End.Sub(c.Start).Minutes(),
			"duration", c.End.Sub(c.Start), "signals", len(c.Signals))
	}
	r.triage(ctx, to, r.corr.Open(), closed)
	r.enrich(ctx, to, r.corr.Open())
	r.followFeedback(ctx, to)
	r.forget(closed)
	r.retryAnnotations(ctx)
	r.m.pendingTriage.Set(float64(len(r.pending)))
	var oldest time.Duration
	for _, p := range r.pending {
		oldest = max(oldest, p.late(to))
	}
	r.m.triageOldest.Set(oldest.Seconds())
	r.m.unsent.Set(float64(len(r.unsent)))
	switch {
	case len(r.unsent) == 0:
		r.unsentSince = time.Time{}
	case r.unsentSince.IsZero():
		r.unsentSince = to
	}
	if r.notifier != nil && !r.cfg.Notify.Shadow {
		r.sendUnsent(ctx, to)
		r.sendCapped(ctx, to)
		r.resend(ctx, to)
	}

	var errs []string
	for _, err := range res.Errors {
		errs = append(errs, err.Error())
	}
	r.logReadErrors(ctx, to, res.Errors)
	took := time.Since(started)
	r.evaluations++
	r.summary.slowest = max(r.summary.slowest, took)
	nActive := len(active)
	span.SetAttributes(attribute.Int("detective.signals.active", nActive), attribute.Int("detective.signals.opened", len(res.Opened)),
		attribute.Int("detective.signals.closed", len(res.Closed)), attribute.Int("detective.candidates.open", len(r.corr.Open())),
		attribute.Int("detective.errors", len(errs)))
	if len(errs) > 0 {
		tracing.Fail(span, fmt.Errorf("%d errors, the first: %s", len(errs), errs[0]))
	}
	if r.evaluations == 1 {
		r.load.Ready(r.clk.Now())
		r.m.ready.Set(1)
		r.m.startSeconds.Set(r.clk.Now().Sub(r.status.Started).Seconds())
		// The first evaluation after a start reads every signal's baseline history, for minutes on a big stack.
		r.log.InfoContext(ctx, "first evaluation done", "duration", took.Round(time.Second), "signals_active", nActive, "errors", len(errs))
	}
	r.log.DebugContext(ctx, "evaluated", "from", from.UTC(), "to", to.UTC(), "duration", took, "signals_active", nActive,
		"signals_opened", len(res.Opened), "signals_closed", len(res.Closed), "candidates_open", len(r.corr.Open()), "errors", len(errs))
	r.m.observe(res, started, to, r.clk.Now(), r.engine.Active(), r.corr.Open(), r.intake)
	problems := r.problems(r.clk.Now())
	if len(res.Signals) > 0 {
		r.lastSignals = res.Signals
	}
	stats := r.stats(r.clk.Now(), r.lastSignals)
	r.update(func(s *Status) {
		s.LastEvaluation, s.EvaluatedUpTo, s.LastErrors, s.Problems, s.Stats = r.clk.Now(), to, errs, problems, &stats
		s.OpenCandidates = len(r.corr.Open())
		s.ActiveSignals = len(r.engine.Active()) + len(r.traceSignals())
		if r.intake != nil {
			s.ActiveSignals += len(r.intake.Active())
			s.Templates = r.intake.Templates()
			s.Unclassified = r.intake.Waiting()
		}
	})
	if err := r.st.SetCursor(ctx, "evaluated", to); err != nil {
		r.storeFailed(ctx, "cursor", err)
	}
	// What was found is saved. A stop saves the rest itself, after the loop.
	finished()
	ctx = reading
	if r.clk.Now().Sub(r.savedAt) >= saveStateEvery {
		sctx, sspan := tracing.Start(ctx, "save state")
		r.saveState(sctx)
		sspan.End()
	}
	if r.clk.Now().Sub(r.storeCountedAt) >= saveStateEvery {
		r.countStore(ctx)
	}
	// History read whole at start is saved at once, so a crash doesn't cost reading it again.
	if r.clk.Now().Sub(r.baselinesSavedAt) >= saveBaselinesEvery || r.evaluations == 1 && r.readWhole > 0 {
		sctx, sspan := tracing.Start(ctx, "save baselines")
		r.saveBaselines(sctx)
		sspan.End()
	}
	r.maybeSummarise(r.clk.Now())
}

// warnPlainCredentials logs, once at start, each credential configured to go over plain HTTP to a host that may be
// beyond a private network.
func (r *Runner) warnPlainCredentials(eps *conn.Endpoints) {
	type target struct {
		name string
		u    *url.URL
		hc   pconfig.HTTPClientConfig
	}
	var ts []target
	for _, ep := range eps.All() {
		if ep.Via == "" {
			ts = append(ts, target{ep.Name, ep.Base, ep.HTTPConfig})
		}
	}
	if l := r.cfg.LLM; l != nil {
		if u, err := url.Parse(l.BaseURL); err == nil {
			ts = append(ts, target{conn.LLM, u, l.HTTPConfig})
		}
	}
	if t := r.cfg.Tracing; t != nil {
		if u, err := url.Parse(t.Endpoint); err == nil {
			ts = append(ts, target{"tracing", u, t.HTTPConfig})
		}
	}
	for _, t := range ts {
		if conn.PlainCredential(t.u, t.hc) {
			r.plainCredentials = append(r.plainCredentials, fmt.Sprintf("The credential for %s at %s goes over plain HTTP: "+
				"use an https:// URL, or reach it over a private network.", t.name, t.u.Host))
			r.log.Warn("credential over plain HTTP", "endpoint", t.name, "host", t.u.Host,
				"hint", "use an https:// URL, or reach it over a private network")
		}
	}
	if host := r.st.PlainCredential(); host != "" {
		how := storeTLS[r.st.TLS()]
		r.plainCredentials = append(r.plainCredentials, fmt.Sprintf("The store's password goes to %s %s, readable on the way: "+
			"use sslmode=verify-full, or reach the database over a private network.", host, how))
		r.logs.store.Warn("store password without verified TLS", "host", host, "tls", r.st.TLS(),
			"hint", "use sslmode=verify-full, or reach the database over a private network")
	}
}

// storeTLS says how a password goes to the store, by the store's TLS mode, where that isn't safe on an open network.
var storeTLS = map[string]string{
	store.TLSNone:       "without TLS",
	store.TLSOptional:   "over TLS only when the server offers it",
	store.TLSUnverified: "over TLS to any server that answers",
}

// recheckEvery is how often the signals skipped for want of their metric are checked again. One whose check failed
// is checked again each evaluation.
const recheckEvery = 10 * time.Minute

// recheckSkipped checks the skipped signals again when it's time, and watches those whose metric has series now.
func (r *Runner) recheckSkipped(ctx context.Context) {
	now := r.clk.Now()
	failed := slices.ContainsFunc(r.skipped, func(s detect.Skipped) bool { return s.Failed })
	if len(r.skipped) == 0 || !failed && now.Sub(r.recheckedAt) < recheckEvery {
		return
	}
	r.recheckedAt = now
	ctx, span := tracing.Start(ctx, "recheck skipped signals", trace.WithAttributes(attribute.Int("detective.skipped", len(r.skipped))))
	defer span.End()
	back := r.engine.Recheck(ctx, now)
	r.skipped = r.engine.Skipped()
	if len(back) == 0 {
		return
	}
	for _, name := range back {
		r.m.skipped.DeleteLabelValues(name)
		r.logs.detect.InfoContext(ctx, "signal watched", "signal", name, "reason", "its metric has series now")
	}
	span.SetAttributes(attribute.Int("detective.watched", len(back)))
	r.update(func(s *Status) { s.Signals, s.Skipped = r.engine.Names(), r.skipped })
}

// learnEvery is how often the masked labels' values are read from the metrics store and Loki, for the redactor to
// mask wherever they're written; learnSpan, how far back the series they're read from reach.
const (
	learnEvery = time.Hour
	learnSpan  = 24 * time.Hour
)

// learnMasked reads the values of the labels mask_labels names, in the jobs it names, from the metrics store and Loki
// when it's time, for the redactor to mask them wherever they're written, not only beside their label's name. The
// learned models' series teach it theirs as they come (learnSeries).
func (r *Runner) learnMasked(ctx context.Context) {
	jobs := r.cfg.Redact.LabelJobs()
	if r.red == nil || len(jobs) == 0 {
		return
	}
	defer func() {
		for label, n := range r.red.Known() {
			r.m.knownValues.WithLabelValues(label).Set(float64(n))
		}
	}()
	now := r.clk.Now()
	if !r.learnedAt.IsZero() && now.Sub(r.learnedAt) < learnEvery {
		return
	}
	r.learnedAt = now
	ctx, span := tracing.Start(ctx, "learn masked values")
	defer span.End()
	for _, label := range slices.Sorted(maps.Keys(jobs)) {
		var matchers []string
		selector := ""
		if js := jobs[label]; len(js) > 0 {
			alt := make([]string, len(js))
			for i, j := range js {
				alt[i] = regexp.QuoteMeta(j)
			}
			selector = "{job=~" + strconv.Quote(strings.Join(alt, "|")) + "}"
			matchers = append(matchers, selector)
		}
		n := 0
		vs, err := r.metricsQ.LabelValues(ctx, label, matchers, now.Add(-learnSpan), now)
		if err != nil {
			r.log.WarnContext(ctx, "masked values unread", "label", label, "backend", query.BackendPrometheus, "err", err)
		}
		n += r.red.Learn(label, vs...)
		if r.logsQ != nil {
			vs, err := r.logsQ.LabelValues(ctx, label, selector, now.Add(-learnSpan), now)
			if err != nil {
				r.log.WarnContext(ctx, "masked values unread", "label", label, "backend", query.BackendLoki, "err", err)
			}
			n += r.red.Learn(label, vs...)
		}
		r.log.DebugContext(ctx, "masked values learnt", "label", label, "new", n, "known", r.red.Known()[label])
	}
}

// learnSeries has the redactor learn the masked labels' values of a series the learned models make or restore.
func (r *Runner) learnSeries(labels map[string]string) {
	if r.red != nil {
		r.red.LearnLabels(labels)
	}
}

// storeFailed counts and logs a failed store operation; op says what it was about, such as candidate or finding.
func (r *Runner) storeFailed(ctx context.Context, op string, err error, attrs ...any) {
	if r.cutShort(ctx, op, err, attrs...) {
		return
	}
	r.m.storeErrors.WithLabelValues(op).Inc()
	r.storeFailing.failed(r.clk.Now(), storeFailingFor, op, err)
	r.logs.store.WarnContext(ctx, "store", append([]any{"op", op, "err", err}, attrs...)...)
}

// cutShort says whether a store operation failed only because Detective was asked to stop in the middle of an
// evaluation, which says nothing about the store: it's logged at DEBUG and counted nowhere. What an evaluation found
// isn't cut short like that, unless saving it takes too long (finishing), and the stop saves the rest after the loop.
func (r *Runner) cutShort(ctx context.Context, op string, err error, attrs ...any) bool {
	if !errors.Is(ctx.Err(), context.Canceled) || !errors.Is(err, context.Canceled) {
		return false
	}
	r.logs.store.DebugContext(ctx, "store call cut short by the stop", append([]any{"op", op}, attrs...)...)
	return true
}

// logReadErrors logs the parts of the evaluation at now whose reads failed: once when a part starts failing, with
// its error, and once when it reads again, with how long it failed. The status page and the metrics have the
// errors of every evaluation.
func (r *Runner) logReadErrors(ctx context.Context, now time.Time, errs []error) {
	failed := map[string]bool{}
	for _, err := range errs {
		part := err.Error()
		var re *detect.ReadError
		if errors.As(err, &re) {
			part = re.Part
		}
		failed[part] = true
		if _, ok := r.failing[part]; ok {
			continue
		}
		r.failing[part] = readFailure{since: now, err: err.Error()}
		r.m.readsFailing.WithLabelValues(part).Set(1)
		r.log.WarnContext(ctx, "reads failing", "part", part, "err", err)
	}
	for part, f := range r.failing {
		if !failed[part] {
			delete(r.failing, part)
			r.m.readsFailing.DeleteLabelValues(part)
			r.log.Log(ctx, logging.LevelNotice, "reads recovered", "part", part, "failed_for", now.Sub(f.since).Round(time.Minute),
				"first_err", f.err)
		}
	}
}

// resumeLeftOpen puts the candidates an earlier run left open back in the correlator, with their annotations and
// findings, so a restart doesn't split a problem into two candidates, each triaged. A signal still active at the
// earlier run's last evaluation goes on when the engine took its state over from the snapshot saved at the stop;
// otherwise it ends there, the same signal opening again within correlate.Linger joins its candidate, and a
// candidate whose signals don't come back ends where it was last active, as one that went quiet. A notified finding
// goes on being sent, and is resolved when its candidate ends.
func (r *Runner) resumeLeftOpen(ctx context.Context) error {
	open, err := r.st.OpenCandidates(ctx)
	if err != nil {
		return err
	}
	evaluated, _, err := r.st.Cursor(ctx, "evaluated")
	if err != nil {
		return err
	}
	cands := make([]correlate.Candidate, 0, len(open))
	withFindings := 0
	activeIn := map[string]bool{}
	for _, c := range open {
		cands = append(cands, c.Candidate)
		for _, s := range c.Signals {
			if s.Active() {
				activeIn[s.Key()] = true
			}
		}
		if c.AnnotationID != 0 {
			r.annotated[c.ID] = annotated{id: c.AnnotationID, signals: len(c.Signals)}
			r.annIDs[c.ID] = c.AnnotationID
		}
		// Without its finding, the candidate's next annotation would lose the verdict, so a failed read stops the start.
		f, err := r.st.FindingOf(ctx, c.ID)
		switch {
		case err == nil:
			withFindings++
			r.findings[c.ID] = &f
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		r.logs.correlate.DebugContext(ctx, "candidate resumed", "candidate", c.ID, "signals_active", c.Active(), "finding", err == nil,
			"annotation", c.AnnotationID)
	}
	// The signals the engine took over from the earlier run go on in their candidates; any other it had open belongs
	// to no candidate now, and opens again as new.
	going := r.engine.KeepActive(func(s detect.Signal) bool { return activeIn[s.Key()] })
	going = append(going, r.alerts.keepActive(func(s detect.Signal) bool { return activeIn[s.Key()] })...)
	going = append(going, r.keepTraces(func(s detect.Signal) bool { return activeIn[s.Key()] })...)
	r.corr.Resume(cands, evaluated, going)
	for id, f := range r.findings {
		r.seal(ctx, id, f.CountedJudgements())
		// Saved with the candidate since it notified, unless an earlier version saved it, or the run stopped first.
		if f.Notified || !f.AlertStart.IsZero() || r.cfg.Notify.Shadow && f.Unnotifiable(r.cfg.Notify.Alertmanager.MinSeverity) == "" {
			r.corr.MarkNotified(id)
		}
	}
	r.m.resumed.Add(float64(len(cands)))
	if len(open) > 0 || len(going) > 0 {
		r.logs.correlate.InfoContext(ctx, "candidates resumed", "candidates", len(open), "with_findings", withFindings,
			"signals_going_on", len(going), "evaluated_up_to", evaluated.UTC())
	}
	return nil
}

// unannotate removes the annotation of a candidate that was folded into another.
func (r *Runner) unannotate(ctx context.Context, candidate string, id int64) {
	r.deleteAnnotation(ctx, candidate, id, false)
}

// deleteAnnotation deletes a candidate's annotation; one that's gone already counts as deleted. A delete that fails
// is tried again at the next evaluation; retry says this is that, which logs its failure at DEBUG.
func (r *Runner) deleteAnnotation(ctx context.Context, candidate string, id int64, retry bool) bool {
	if r.ann == nil {
		return false
	}
	err := r.ann.Delete(ctx, id)
	if conn.StatusCode(err) == 404 {
		err = nil
	}
	if !r.annotationOK(ctx, candidate, err, retry) {
		r.writeFailed(correlate.Candidate{ID: candidate}, nil, id, true)
		return false
	}
	delete(r.unwritten, candidate)
	r.m.annotations.WithLabelValues("deleted").Inc()
	r.logs.annotate.DebugContext(ctx, "annotation written", "candidate", candidate, "annotation", id, "action", "deleted", "retry", retry)
	return true
}

// annotationOK reports whether an annotation write succeeded. A credential that may not write annotations turns
// them off, once, with a hint. Another failure is a WARN, or DEBUG when retry says it's a write failing again.
func (r *Runner) annotationOK(ctx context.Context, candidate string, err error, retry bool) bool {
	if code := conn.StatusCode(err); code == 401 || code == 403 {
		r.ann = nil
		clear(r.unwritten)
		msg := "off: the Grafana credential may not write annotations; set sources.grafana.annotations_http_config to a token with the Editor role"
		r.logs.annotate.ErrorContext(ctx, "annotations turned off", "reason", msg, "err", err)
		r.update(func(s *Status) { s.Annotations = msg })
		r.m.annotationsOn.Set(0)
		r.annotationsOff = r.clk.Now()
		return false
	}
	if err != nil {
		r.m.annotationErrors.Inc()
		if retry {
			r.logs.annotate.DebugContext(ctx, "annotation failed again", "candidate", candidate, "err", err)
		} else {
			r.logs.annotate.WarnContext(ctx, "annotation", "candidate", candidate, "err", err, "retry", "each evaluation, for an hour")
		}
		return false
	}
	return true
}

// writeFailed remembers that a write of candidate c's annotation failed, to try it again at the next evaluation.
func (r *Runner) writeFailed(c correlate.Candidate, f *finding.Finding, id int64, del bool) {
	if r.ann == nil {
		return
	}
	if r.unwritten == nil {
		r.unwritten = map[string]*unwrittenAnnotation{}
	}
	since := r.clk.Now()
	if w := r.unwritten[c.ID]; w != nil {
		since = w.since
	}
	r.unwritten[c.ID] = &unwrittenAnnotation{c: c, f: f, id: id, del: del, since: since, at: r.evaluations}
}

// retryAnnotations writes again the annotations whose last write failed in an earlier evaluation, oldest first: an
// open candidate as the correlator has it now, an ended one as it ended, and a folded one deleted. It stops at the first failure, as
// Grafana is then likely still failing, and gives a write up annotationRetryFor after its first failure.
func (r *Runner) retryAnnotations(ctx context.Context) {
	defer func() { r.m.unwritten.Set(float64(len(r.unwritten))) }()
	if len(r.unwritten) == 0 || r.ann == nil {
		return
	}
	now := r.clk.Now()
	open := map[string]correlate.Candidate{}
	for _, c := range r.corr.Open() {
		open[c.ID] = c
	}
	ids := make([]string, 0, len(r.unwritten))
	for id := range r.unwritten {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(r.unwritten[a].since.Compare(r.unwritten[b].since), cmp.Compare(a, b))
	})
	for _, id := range ids {
		w := r.unwritten[id]
		if w == nil {
			continue
		}
		if now.Sub(w.since) > annotationRetryFor {
			delete(r.unwritten, id)
			r.m.annotationsLost.Inc()
			r.logs.annotate.WarnContext(ctx, "annotation given up", "candidate", id, "annotation", w.id, "failing_since", w.since.UTC(),
				"deleting", w.del)
			continue
		}
		if w.at == r.evaluations {
			continue
		}
		var ok bool
		switch c, isOpen := open[id]; {
		case w.del:
			ok = r.deleteAnnotation(ctx, id, w.id, true)
		case isOpen:
			ann := w.id
			if a, found := r.annotated[id]; found {
				ann = a.id
			}
			ok = r.writeAnnotation(ctx, c, ann, cmp.Or(r.findings[id], w.f), true)
		default:
			ok = r.writeAnnotation(ctx, w.c, w.id, w.f, true)
		}
		if !ok {
			return
		}
	}
}

func (r *Runner) save(ctx context.Context, c correlate.Candidate) {
	if err := r.st.SaveCandidate(ctx, r.marked(c), r.annotated[c.ID].id, r.clk.Now()); err != nil {
		r.storeFailed(ctx, "candidate", err, "candidate", c.ID)
	}
}

// annotate creates the candidate's annotation when id is 0 and updates it otherwise.
func (r *Runner) annotate(ctx context.Context, c correlate.Candidate, id int64) {
	r.annotateWith(ctx, c, id, r.findings[c.ID])
}

// annotateWith is annotate with the candidate's finding f, when it has one.
func (r *Runner) annotateWith(ctx context.Context, c correlate.Candidate, id int64, f *finding.Finding) {
	r.writeAnnotation(ctx, c, id, f, false)
}

// writeAnnotation creates candidate c's annotation when id is 0 and updates it otherwise, with its finding f. A
// write that fails is tried again at the next evaluation; retry says this is that, which logs its failure at DEBUG.
func (r *Runner) writeAnnotation(ctx context.Context, c correlate.Candidate, id int64, f *finding.Finding, retry bool) bool {
	if r.ann == nil {
		return false
	}
	c = r.marked(c)
	var err error
	action := "updated"
	if id == 0 {
		action = "created"
		var created int64
		created, err = r.ann.Create(ctx, c, f)
		if err == nil {
			id = created
		}
	} else {
		err = r.ann.Update(ctx, id, c, f)
	}
	if !r.annotationOK(ctx, c.ID, err, retry) {
		r.writeFailed(c, f, id, false)
		return false
	}
	delete(r.unwritten, c.ID)
	r.m.annotations.WithLabelValues(action).Inc()
	r.logs.annotate.DebugContext(ctx, "annotation written", "candidate", c.ID, "annotation", id, "action", action, "with_finding", f != nil,
		"ended", !c.Open(), "retry", retry)
	r.annIDs[c.ID] = id
	if c.Open() {
		r.annotated[c.ID] = annotated{id: id, signals: len(c.Signals)}
	}
	if err := r.st.SaveCandidate(ctx, c, id, r.clk.Now()); err != nil {
		r.storeFailed(ctx, "candidate", err, "candidate", c.ID)
	}
	return true
}

// countStore sets the metrics of what the store holds.
func (r *Runner) countStore(ctx context.Context) {
	r.storeCountedAt = r.clk.Now()
	ctx, span := tracing.Start(ctx, "count store")
	defer span.End()
	st, err := r.st.Stats(ctx)
	if err != nil {
		tracing.Fail(span, err)
		r.storeFailed(ctx, "read", err)
		return
	}
	r.m.stored(st)
}

func (r *Runner) saveState(ctx context.Context) {
	r.savedAt = r.clk.Now()
	r.alerts.deleteEnded(ctx, r, r.savedAt)
	r.saveTraces(ctx)
	if r.intake == nil {
		return
	}
	started := time.Now()
	templates, known := r.intake.State()
	if err := r.st.SaveTemplates(ctx, templates, known); err != nil {
		r.storeFailed(ctx, "templates", err)
		return
	}
	// The rates go with the templates they count, so the two always match.
	snap, err := r.intake.Snapshot()
	if err == nil {
		err = r.st.SaveSnapshots(ctx, detect.IntakeSnapshot, []detect.Snapshot{snap}, r.clk.Now())
	}
	if err != nil {
		r.storeFailed(ctx, "templates", err)
		return
	}
	r.logs.store.DebugContext(ctx, "state saved", "templates", len(templates), "known", len(known), "rates_bytes", len(snap.Data),
		"duration", time.Since(started))
}

// restoreBaselines starts the signals' history from what an earlier run saved, so the first evaluation reads only
// what's newer instead of the whole baseline window.
func (r *Runner) restoreBaselines(ctx context.Context, now time.Time) error {
	ctx, span := tracing.Start(ctx, "restore baselines")
	defer span.End()
	snaps, err := r.st.Snapshots(ctx, detect.BaselinePrefix)
	if err != nil {
		return err
	}
	res := r.engine.Restore(ctx, snaps, now)
	reasons := map[string]int{}
	for _, why := range res.Cold {
		reasons[why]++
	}
	span.SetAttributes(attribute.Int("detective.restored", len(res.Signals)), attribute.Int("detective.cold", len(res.Cold)))
	r.logs.detect.InfoContext(ctx, "baselines restored", "signals", len(res.Signals), "read_whole", len(res.Cold), "why_read_whole", reasons,
		"signals_open", res.Active)
	r.baselinesSavedAt, r.readWhole = now, len(res.Cold)
	r.m.historyTakenUp(res)
	return nil
}

// saveBaselines saves the signals' history, so a restart reads only what's newer.
func (r *Runner) saveBaselines(ctx context.Context) {
	r.baselinesSavedAt = r.clk.Now()
	started := time.Now()
	snaps, err := r.engine.Snapshots()
	if err == nil {
		err = r.st.SaveSnapshots(ctx, detect.BaselinePrefix, snaps, r.clk.Now())
	}
	if err != nil {
		if r.cutShort(ctx, "baselines", err) {
			return
		}
		r.m.storeErrors.WithLabelValues("baselines").Inc()
		r.logs.store.WarnContext(ctx, "baselines not saved", "err", err)
		return
	}
	size := 0
	for _, s := range snaps {
		size += len(s.Data)
	}
	r.logs.store.DebugContext(ctx, "baselines saved", "signals", len(snaps), "bytes", size, "duration", time.Since(started))
}

// later returns the later of a and b.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (r *Runner) update(fn func(*Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.status)
}

// snapshot is the status for the API: the loop's, with a stall first among its problems.
func (r *Runner) snapshot() any {
	err := r.checkHealth()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	if err != nil {
		s.Problems = append([]Problem{stalled(err, s.LastEvaluation)}, s.Problems...)
	}
	return s
}

// health fails once evaluation stalls: no evaluation for five intervals, or ten minutes, whichever is longer.
func (r *Runner) health() error {
	err := r.checkHealth()
	r.logHealth(err)
	return err
}

func (r *Runner) checkHealth() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status.Phase != "running" || r.status.LastEvaluation.IsZero() {
		return nil
	}
	limit := max(5*r.set.Interval, 10*time.Minute)
	if since := r.clk.Now().Sub(r.status.LastEvaluation); since > limit {
		return fmt.Errorf("no evaluation for %s", since.Round(time.Second))
	}
	return nil
}
