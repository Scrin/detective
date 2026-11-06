// Package runner is Detective's live loop: every interval it evaluates the detectors, correlates their signals into
// candidates, stores them and shows them as Grafana annotations.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/source/grafana"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/version"
	"github.com/Scrin/detective/internal/webapi"
	"github.com/Scrin/detective/internal/webui"
)

// Startup history for the log template catalogue: a week the first time, a day after that to rebuild rates.
const (
	firstSeed      = 7 * 24 * time.Hour
	laterSeed      = 24 * time.Hour
	saveStateEvery = 10 * time.Minute
)

// Runner holds the live loop's state.
type Runner struct {
	cfg *config.Config
	log *slog.Logger
	clk clock.Clock
	m   *metrics

	st       *store.Store
	set      detect.Settings
	engine   *detect.Engine
	intake   *detect.Intake
	corr     *correlate.Correlator
	ann      *finding.Annotator
	grafana  *grafana.Client
	work     *worker
	notifier *finding.Notifier
	sources  detect.Sources
	logsQ    *query.Logs

	// pending holds the candidates waiting for triage; findings, the open candidates' findings. lastSeen keeps
	// the latest snapshot of candidates that may still need triage after they close.
	pending    map[string]*pendingTriage
	findings   map[string]*finding.Finding
	lastSeen   map[string]correlate.Candidate
	annIDs     map[string]int64
	notifiedOn []time.Time

	// annotated holds each open candidate's annotation and how many signals it showed.
	annotated map[string]annotated
	savedAt   time.Time

	mu     sync.Mutex
	status Status
}

type annotated struct {
	id      int64
	signals int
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
}

// Run runs Detective until ctx ends.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	r := &Runner{
		cfg: cfg, log: log, clk: clock.Real{}, annotated: map[string]annotated{},
		pending: map[string]*pendingTriage{}, findings: map[string]*finding.Finding{}, lastSeen: map[string]correlate.Candidate{}, annIDs: map[string]int64{},
	}
	r.status = Status{Version: version.String(), Started: r.clk.Now(), Phase: "starting", Annotations: "off: no sources.grafana"}
	for _, s := range cfg.Scopes {
		r.status.Scopes = append(r.status.Scopes, s.Name)
	}

	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	st, err := store.Open(ctx, filepath.Join(cfg.DataDir, "detective.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	r.st = st

	reg := prometheus.NewRegistry()
	r.m = newMetrics(reg)
	// Until the first evaluation, the last one is as old as the process: startup reads history for minutes, and
	// 0 would make "time since the last evaluation" decades and fire stall alerts.
	r.m.lastEvaluation.Set(float64(r.clk.Now().Unix()))
	srv, err := server.New(cfg.Server, reg, r.health, r.snapshot, &webapi.API{
		Store: st, Clock: r.clk, Config: cfg,
		OnFeedback: func(fb string) { r.m.feedback.WithLabelValues(fb).Inc() },
	}, webui.Handler())
	if err != nil {
		return err
	}
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("server.listen: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	log.Info("serving /healthz, /metrics and /api", "addr", srv.Addr(), "web_ui", cfg.Server.WebUI)
	if cfg.Server.WebUI {
		if how, ok := cfg.Server.WebUIAccess(); ok {
			log.Info("web UI on every other path", "protected_by", how)
		} else {
			log.Warn("web UI on every other path", "protected_by", how)
		}
	}

	if err := r.setup(ctx); err != nil {
		return err
	}
	err = r.loop(ctx)
	if errors.Is(err, context.Canceled) {
		r.saveState(context.Background())
		log.Info("stopped")
		return nil
	}
	return err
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
	pc, err := prom.New(eps.Prometheus)
	if err != nil {
		return err
	}
	metricsQ := query.NewMetrics(pc, 4)
	metricsQ.Observe = r.m.observeQuery
	signals, err := detect.Signals(cfg.CustomSignals, cfg.Detect.Disable)
	if err != nil {
		return err
	}
	sources := detect.Sources{Metrics: metricsQ}
	var logsQ *query.Logs
	if eps.Loki != nil {
		logsQ = query.NewLogs(loki.New(eps.Loki))
		logsQ.Observe = r.m.observeQuery
		sources.Logs = logsQ
		signals = append(signals, detect.ScopeSignals(cfg.Scopes)...)
	}
	r.sources, r.logsQ = sources, logsQ

	now := r.clk.Now()
	r.set = detect.NewSettings(cfg.Detect, cfg.Location, detect.ScrapeInterval(ctx, metricsQ, now))
	mapping := inventory.NewMapping(cfg.Entities)
	r.engine = detect.New(r.set, sources, mapping, signals, r.log)
	skipped := r.engine.Prune(ctx, now)
	for _, s := range skipped {
		r.m.skipped.WithLabelValues(s.Name).Set(1)
		r.log.Info("signal skipped", "signal", s.Name, "reason", s.Reason)
	}
	r.update(func(s *Status) {
		s.Interval, s.Signals, s.Skipped = r.set.Interval.String(), r.engine.Names(), skipped
	})

	if logsQ != nil && len(cfg.Scopes) > 0 {
		r.intake = detect.NewIntake(r.set, logsQ, cfg.Scopes, mapping)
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
		seed := firstSeed
		if len(templates) > 0 {
			seed = laterSeed
		}
		r.log.Info("reading log history to learn templates and their rates", "hours", seed.Hours())
		if err := r.intake.Seed(ctx, now.Add(-seed), now.Add(-time.Duration(cfg.Detect.Lag))); err != nil {
			return err
		}
		r.log.Info("log history read", "lines", r.intake.Lines, "templates", r.intake.Templates())
		r.saveState(ctx)
	}

	r.corr = correlate.New(cfg.Location)
	starts, err := r.st.Starts(ctx, now.AddDate(0, 0, -(correlate.RecurrenceDays+1)))
	if err != nil {
		return err
	}
	r.corr.Remember(starts)

	if eps.Grafana != nil {
		r.grafana = grafana.New(eps.Grafana)
		ep := eps.GrafanaAnnotations
		if ep == nil {
			ep = eps.Grafana
		}
		if cfg.Notify.GrafanaAnnotations.Disabled {
			r.update(func(s *Status) { s.Annotations = "off: notify.grafana_annotations.disabled" })
		} else {
			r.ann = finding.NewAnnotator(ep, cfg.Notify.GrafanaAnnotations.Tags, cfg.Location)
			r.update(func(s *Status) { s.Annotations = "on" })
		}
	}

	if err := r.endLeftOpen(ctx); err != nil {
		return err
	}
	if cfg.LLM != nil {
		if err := r.startWorker(ctx, eps); err != nil {
			return fmt.Errorf("llm: %w", err)
		}
		// Triage waiting when Detective stopped lives in memory; take it up again for candidates young enough.
		waiting, err := r.st.UntriagedCandidates(ctx, now.Add(-untriagedAfter))
		if err != nil {
			return err
		}
		for _, c := range waiting {
			r.pending[c.ID] = &pendingTriage{due: now, first: c.Start}
			r.lastSeen[c.ID] = c.Candidate
			if c.AnnotationID != 0 {
				r.annIDs[c.ID] = c.AnnotationID
			}
		}
		if len(waiting) > 0 {
			r.log.Info("triaging candidates an earlier run left waiting", "candidates", len(waiting))
		}
	}
	return nil
}

func (r *Runner) loop(ctx context.Context) error {
	lag := time.Duration(r.cfg.Detect.Lag)
	last := r.clk.Now().Add(-lag)
	r.update(func(s *Status) { s.Phase = "running" })
	r.log.Info("running", "interval", r.set.Interval, "signals", len(r.engine.Names()))
	for {
		due := last.Truncate(r.set.Interval).Add(r.set.Interval).Add(lag)
		if err := r.clk.Sleep(ctx, due.Sub(r.clk.Now())); err != nil {
			return err
		}
		to := r.clk.Now().Add(-lag)
		r.tick(ctx, last, to)
		last = to
	}
}

// tick evaluates everything after from, up to and including to.
func (r *Runner) tick(ctx context.Context, from, to time.Time) {
	started := time.Now()
	r.classify(ctx)
	res := r.engine.Evaluate(ctx, from, to)
	if r.intake != nil {
		lr := r.intake.Evaluate(ctx, from, to)
		res.Opened = append(res.Opened, lr.Opened...)
		res.Closed = append(res.Closed, lr.Closed...)
		res.Errors = append(res.Errors, lr.Errors...)
	}
	if r.grafana != nil {
		as, err := r.grafana.Annotations(ctx, from, to, 100)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Errorf("grafana annotations: %w", err))
		}
		res.Changes = append(res.Changes, detect.AnnotationChanges(as, r.cfg.Notify.GrafanaAnnotations.Tags)...)
	}
	opened, closed, merged := r.corr.Update(res, to)
	active := r.engine.Active()
	if r.intake != nil {
		active = append(active, r.intake.Active()...)
	}
	r.corr.Refresh(active)

	for _, m := range merged {
		if a, ok := r.annotated[m.ID]; ok {
			r.unannotate(ctx, m.ID, a.id)
			delete(r.annotated, m.ID)
		}
		if err := r.st.DeleteCandidate(ctx, m.ID); err != nil {
			r.log.Warn("store", "candidate", m.ID, "err", err)
		}
		delete(r.pending, m.ID)
		r.endFinding(ctx, m.ID, to, to)
		r.m.merged.Inc()
		r.log.Info("candidate merged", "id", m.ID, "into", m.Into)
	}
	for _, c := range opened {
		r.save(ctx, c)
		r.annotate(ctx, c, 0)
		r.m.candidates.Inc()
		r.log.Info("candidate opened", "id", c.ID, "critical", c.Critical, "signals", len(c.Signals))
		if r.work != nil {
			r.pending[c.ID] = &pendingTriage{due: to.Add(settleFor), first: to}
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
		}
		r.endFinding(ctx, c.ID, c.End, to)
		r.log.Info("candidate closed", "id", c.ID, "minutes", c.End.Sub(c.Start).Minutes())
	}
	r.triage(ctx, to, r.corr.Open(), closed)
	r.m.pendingTriage.Set(float64(len(r.pending)))
	if r.notifier != nil && !r.cfg.Notify.Shadow {
		r.resend(ctx, to)
	}

	var errs []string
	for _, err := range res.Errors {
		r.log.Warn("evaluation", "err", err)
		errs = append(errs, err.Error())
	}
	r.m.observe(res, started, to, r.engine.Active(), r.corr.Open(), r.intake)
	r.update(func(s *Status) {
		s.LastEvaluation, s.EvaluatedUpTo, s.LastErrors = r.clk.Now(), to, errs
		s.OpenCandidates = len(r.corr.Open())
		s.ActiveSignals = len(r.engine.Active())
		if r.intake != nil {
			s.ActiveSignals += len(r.intake.Active())
			s.Templates = r.intake.Templates()
			s.Unclassified = r.intake.Waiting()
		}
	})
	if err := r.st.SetCursor(ctx, "evaluated", to); err != nil {
		r.log.Warn("store", "err", err)
	}
	if r.clk.Now().Sub(r.savedAt) >= saveStateEvery {
		r.saveState(ctx)
	}
}

// endLeftOpen ends the candidates an earlier run left open, which can't be continued: their signals' state is gone.
// One whose signals had all ended ends where it was last active; one still active ends at the earlier run's last
// evaluation. Its finding, when it has one, ends with it and stays on its annotation.
func (r *Runner) endLeftOpen(ctx context.Context) error {
	open, err := r.st.OpenCandidates(ctx)
	if err != nil {
		return err
	}
	evaluated, _, err := r.st.Cursor(ctx, "evaluated")
	if err != nil {
		return err
	}
	for _, c := range open {
		c.End = c.LastActive
		if c.Active() && evaluated.After(c.End) {
			c.End = evaluated
		}
		r.save(ctx, c.Candidate)
		f, _, err := r.st.Finding(ctx, c.ID)
		switch {
		case err == nil:
			f.End = c.End
			if err := r.st.SaveFinding(ctx, f, nil, r.clk.Now()); err != nil {
				r.log.Warn("store", "finding", f.Short(), "err", err)
			}
			if c.AnnotationID != 0 {
				r.annotateWith(ctx, c.Candidate, c.AnnotationID, &f)
			}
		case errors.Is(err, store.ErrNotFound):
			if c.AnnotationID != 0 {
				r.annotateWith(ctx, c.Candidate, c.AnnotationID, nil)
			}
		default:
			// Rewriting the annotation without its finding would drop the verdict; leave it open-ended instead.
			r.log.Warn("store", "candidate", c.ID, "err", err)
		}
	}
	return nil
}

// unannotate removes the annotation of a candidate that was folded into another.
func (r *Runner) unannotate(ctx context.Context, candidate string, id int64) {
	if r.ann != nil && r.annotationOK(candidate, r.ann.Delete(ctx, id)) {
		r.m.annotations.Inc()
	}
}

// annotationOK reports whether an annotation write succeeded. A credential that may not write annotations turns
// them off, once, with a hint.
func (r *Runner) annotationOK(candidate string, err error) bool {
	if code := conn.StatusCode(err); code == 401 || code == 403 {
		r.ann = nil
		msg := "off: the Grafana credential may not write annotations; set sources.grafana.annotations_http_config to a token with the Editor role"
		r.log.Warn("annotations turned off", "reason", msg, "err", err)
		r.update(func(s *Status) { s.Annotations = msg })
		return false
	}
	if err != nil {
		r.m.annotationErrors.Inc()
		r.log.Warn("annotation", "candidate", candidate, "err", err)
		return false
	}
	return true
}

func (r *Runner) save(ctx context.Context, c correlate.Candidate) {
	if err := r.st.SaveCandidate(ctx, c, r.annotated[c.ID].id, r.clk.Now()); err != nil {
		r.log.Warn("store", "candidate", c.ID, "err", err)
	}
}

// annotate creates the candidate's annotation when id is 0 and updates it otherwise.
func (r *Runner) annotate(ctx context.Context, c correlate.Candidate, id int64) {
	r.annotateWith(ctx, c, id, r.findings[c.ID])
}

// annotateWith is annotate with the candidate's finding f, when it has one.
func (r *Runner) annotateWith(ctx context.Context, c correlate.Candidate, id int64, f *finding.Finding) {
	if r.ann == nil {
		return
	}
	var err error
	if id == 0 {
		id, err = r.ann.Create(ctx, c, f)
	} else {
		err = r.ann.Update(ctx, id, c, f)
	}
	if !r.annotationOK(c.ID, err) {
		return
	}
	r.m.annotations.Inc()
	r.annIDs[c.ID] = id
	if c.Open() {
		r.annotated[c.ID] = annotated{id: id, signals: len(c.Signals)}
	}
	if err := r.st.SaveCandidate(ctx, c, id, r.clk.Now()); err != nil {
		r.log.Warn("store", "candidate", c.ID, "err", err)
	}
}

func (r *Runner) saveState(ctx context.Context) {
	r.savedAt = r.clk.Now()
	if r.intake == nil {
		return
	}
	templates, known := r.intake.State()
	if err := r.st.SaveTemplates(ctx, templates, known); err != nil {
		r.log.Warn("store", "err", err)
	}
}

func (r *Runner) update(fn func(*Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.status)
}

func (r *Runner) snapshot() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// health fails once evaluation stalls: no evaluation for five intervals, or ten minutes, whichever is longer.
func (r *Runner) health() error {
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
