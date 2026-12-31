package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/grafana"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/traces"
	"github.com/Scrin/detective/internal/tracing"
)

func runBacktest(ctx context.Context, args []string, stdout io.Writer) (err error) {
	fs := newFlagSet("backtest")
	configPath := configFlag(fs)
	fromFlag := fs.String("from", "", "start, as 2006-01-02 or RFC 3339 (default: 7 days before -to)")
	toFlag := fs.String("to", "", "end, as 2006-01-02 or RFC 3339 (default: now)")
	interval := fs.Duration("interval", 0, "evaluation step (default: detect.interval); a longer step runs faster")
	only := fs.String("signals", "", "comma-separated catalogue signals to run (default: all)")
	seed := fs.Duration("seed", 48*time.Hour, "log history read before -from to learn the usual templates; 0 skips logs' templates")
	output := fs.String("output", "text", "text or json")
	triage := fs.Int("triage", 0, "triage up to this many of the candidates, spread over the period, with the LLM as the live loop would")
	parallel := fs.Int("parallel", 1, "how many candidates -triage judges at once; the llm's requests_per_minute still holds")
	withAlerts := fs.Bool("alerts", false, "replay the alerts the metrics store's ALERTS series say fired, as Alertmanager's webhook would have sent them; with -triage, judge the candidates holding them")
	rf := addReplayFlags(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rf.check(); err != nil {
		return err
	}
	if *parallel < 1 {
		return errors.New("-parallel must be 1 or more")
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, end := traceCommand(ctx, cfg, "backtest")
	defer func() { end(err) }()
	ctx = tracing.Bulk(ctx) // days of history: the backends' spans would make the trace too big to keep
	if cfg.Sources.Prometheus == nil {
		return errors.New("the config has no sources.prometheus, which the detectors read")
	}
	to := clock.Real{}.Now().Add(-time.Duration(cfg.Detect.Lag))
	if *toFlag != "" {
		if to, err = parseTime(*toFlag, cfg.Location); err != nil {
			return fmt.Errorf("-to: %w", err)
		}
	}
	from := to.Add(-7 * 24 * time.Hour)
	if *fromFlag != "" {
		if from, err = parseTime(*fromFlag, cfg.Location); err != nil {
			return fmt.Errorf("-from: %w", err)
		}
	}
	if !from.Before(to) {
		return errors.New("-from must be before -to")
	}

	eps, err := conn.Build(cfg)
	if err != nil {
		return fmt.Errorf("%w (run `detective check` for details)", err)
	}
	pc, err := prom.New(eps.Prometheus)
	if err != nil {
		return err
	}
	load := &queryLoad{}
	src := query.NewMetrics(pc, 4)
	src.Log = component(logging.Query)
	src.Observe = load.observe
	signals, err := detect.Signals(cfg.CustomSignals, cfg.Detect.Disable)
	if err != nil {
		return err
	}
	var logs *query.Logs
	if eps.Loki != nil {
		logs = query.NewLogs(loki.New(eps.Loki))
		logs.Log = component(logging.Query)
		logs.Observe = load.observe
		signals = append(signals, detect.ScopeSignals(cfg.Scopes)...)
	}
	var tq *query.Traces
	if cfg.Detect.Traces.On(cfg.Sources.Tempo != nil) && eps.Tempo != nil {
		tq = query.NewTraces(tempo.New(eps.Tempo))
		tq.Log = component(logging.Query)
		tq.Observe = load.observe
	}
	if err := rf.apply(eps, src, logs, tq); err != nil {
		return err
	}
	if *only != "" {
		names := strings.Split(*only, ",")
		signals = slices.DeleteFunc(signals, func(s config.Signal) bool { return !slices.Contains(names, s.Name) })
		if len(signals) == 0 {
			return fmt.Errorf("-signals: none of %s is a known signal", *only)
		}
	}
	scrape := detect.ScrapeInterval(ctx, src, to)
	if *interval > 0 {
		cfg.Detect.Interval = modelDuration(*interval)
	}
	set := detect.NewSettings(cfg.Detect, cfg.Location, scrape)
	mapping := inventory.NewMapping(cfg.Entities)
	sources := detect.Sources{Metrics: src}
	if logs != nil {
		sources.Logs = logs
	}
	engine := detect.New(set, sources, mapping, signals, component(logging.Detect))
	skipped := engine.Prune(ctx, to)
	var intake *detect.Intake
	if logs != nil && len(cfg.Scopes) > 0 {
		intake = detect.NewIntake(set, logs, cfg.Scopes, mapping)
		intake.Log = component(logging.Intake)
		if classes := storedClasses(ctx, cfg); len(classes) > 0 {
			intake.SetClasses(classes)
			fmt.Fprintf(os.Stderr, "using %d template classes from the store\n", len(classes))
		}
		if *seed > 0 {
			fmt.Fprintf(os.Stderr, "learning log templates from the %s before -from\n", *seed)
			if err := intake.Seed(ctx, from.Add(-*seed), from); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "  %d lines, %d templates\n", intake.Lines, intake.Templates())
		}
	}

	// The trace detector, as detective run has it, after learning the days before -from that Tempo still holds.
	var tr *traces.Detector
	if tq != nil {
		tc := cfg.Detect.Traces
		tr, err = traces.New(traces.Options{
			Source: tq, Mapping: mapping, Step: set.Interval, KnownDays: tc.KnownDays, CloseAfter: time.Duration(tc.CloseAfter),
			Ignore: tc.IgnoreServices, Masks: redact.Patterns(cfg), Open: tc.Open, Log: component(logging.Detect),
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "learning trace error patterns from the %d days before -from\n", tc.KnownDays)
		if err := tr.Learn(ctx, from.Add(-time.Duration(tc.KnownDays)*24*time.Hour), from); err != nil {
			fmt.Fprintf(os.Stderr, "  warning: traces left out, as their history can't be read: %v\n", err)
			tr = nil
		} else {
			_, known := tr.Stats()
			fmt.Fprintf(os.Stderr, "  %d patterns\n", known)
		}
	}

	bt := backtest{From: from, To: to, Interval: set.Interval, BaselineDays: set.BaselineDays, Skipped: skipped, Signals: engine.Names(), Queries: load}
	progress := os.Stderr
	var replay *alerts.Replay
	if *withAlerts {
		series, err := src.Range(ctx, alerts.FiringQuery, from, to, set.Interval)
		if err != nil {
			return fmt.Errorf("-alerts: reading %s from the metrics store: %w", alerts.FiringQuery, err)
		}
		episodes := alerts.Episodes(series, to, set.Interval)
		// ALERTS has labels only; the rules give the annotations Alertmanager would have sent with them.
		if rs, err := pc.Rules(ctx, nil); err != nil {
			fmt.Fprintf(progress, "  warning: the rules API didn't answer, so the alerts go without annotations: %v\n", err)
		} else {
			var rules []alerts.Rule
			for _, g := range rs.Groups {
				for _, r := range g.Rules {
					if ar, ok := r.(v1.AlertingRule); ok {
						rules = append(rules, alerts.Rule{Name: ar.Name, Labels: labelMap(ar.Labels), Annotations: labelMap(ar.Annotations)})
					}
				}
			}
			alerts.Annotate(episodes, rules)
			fmt.Fprintf(progress, "  %d alerting rules read for the alerts' annotations\n", len(rules))
		}
		replay = alerts.NewReplay(cfg.Alerts, mapping, episodes)
		fmt.Fprintf(progress, "replaying %d alerts from %s\n", replay.Len(), alerts.FiringQuery)
	}
	fmt.Fprintf(progress, "backtest %s → %s over %d signals, every %s, with %d days of history for baselines\n",
		from.In(cfg.Location).Format(time.DateTime), to.In(cfg.Location).Format(time.DateTime), len(bt.Signals), set.Interval, set.BaselineDays)
	open := map[string]detect.Signal{}
	corr := correlate.New(cfg.Location)
	for cur := from; cur.Before(to); {
		next := cur.In(cfg.Location).AddDate(0, 0, 1)
		if next.After(to) {
			next = to
		}
		started := time.Now()
		res := engine.Evaluate(ctx, cur, next)
		if eps.Grafana != nil {
			as, err := grafana.New(eps.Grafana).Annotations(ctx, cur, next, 1000)
			if err != nil {
				res.Errors = append(res.Errors, fmt.Errorf("grafana annotations: %w", err))
			}
			res.Changes = append(res.Changes, detect.AnnotationChanges(as, cfg.Notify.GrafanaAnnotations.Tags)...)
		}
		if intake != nil {
			lr := intake.Evaluate(ctx, cur, next)
			res.Opened = append(res.Opened, lr.Opened...)
			res.Closed = append(res.Closed, lr.Closed...)
			res.Errors = append(res.Errors, lr.Errors...)
		}
		if replay != nil {
			opened, closed := replay.Evaluate(cur, next)
			res.Opened = append(res.Opened, opened...)
			res.Closed = append(res.Closed, closed...)
		}
		if tr != nil {
			r := tr.Evaluate(ctx, cur, next)
			res.Opened = append(res.Opened, r.Opened...)
			res.Closed = append(res.Closed, r.Closed...)
			res.Errors = append(res.Errors, r.Errors...)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, err := range res.Errors {
			fmt.Fprintf(progress, "  warning: %v\n", err)
			bt.Errors = append(bt.Errors, err.Error())
		}
		for _, s := range res.Opened {
			open[s.ID+s.Start.String()] = s
		}
		for _, s := range res.Closed {
			delete(open, s.ID+s.Start.String())
			bt.Found = append(bt.Found, s)
		}
		bt.Changes = append(bt.Changes, res.Changes...)
		opened, closed, _ := corr.Update(res, next)
		active := engine.Active()
		if intake != nil {
			active = append(active, intake.Active()...)
		}
		if replay != nil {
			active = append(active, replay.Active(next)...)
		}
		if tr != nil {
			active = append(active, tr.Active()...)
		}
		corr.Refresh(active)
		bt.Candidates = append(bt.Candidates, closed...)
		fmt.Fprintf(progress, "  %s: %d signals and %d candidates started, %d changes (%s)\n", cur.In(cfg.Location).Format(time.DateOnly),
			len(res.Opened), len(opened), len(res.Changes), time.Since(started).Round(time.Second))
		cur = next
	}
	for _, s := range open {
		bt.Found = append(bt.Found, s)
	}
	if intake != nil {
		bt.LogLines, bt.Templates, bt.TruncatedReads = intake.Lines, intake.Templates(), intake.Truncated
	}
	sort.Slice(bt.Found, func(i, j int) bool { return bt.Found[i].Start.Before(bt.Found[j].Start) })
	bt.Candidates = append(bt.Candidates, corr.Open()...)
	sort.Slice(bt.Candidates, func(i, j int) bool { return bt.Candidates[i].Start.Before(bt.Candidates[j].Start) })
	judge := bt.Candidates
	if replay != nil {
		bt.Alerts = alertsIn(bt.Found, bt.Candidates)
		judge = slices.DeleteFunc(slices.Clone(bt.Candidates), func(c correlate.Candidate) bool {
			return !slices.ContainsFunc(c.Signals, func(s detect.Signal) bool { return s.Detector == alerts.DetectorName })
		})
	}

	if *triage > 0 {
		fmt.Fprintf(os.Stderr, "triaging %d of %d candidates\n", min(*triage, len(judge)), len(judge))
		var lineSrc detect.LineSource
		if logs != nil {
			lineSrc = logs
		}
		var when func(correlate.Candidate) (time.Time, *agent.Again)
		if replay != nil {
			when = afterAlerts // the judgement their enrichment comes from
		}
		rs, err := replayTriage(ctx, cfg, eps, sources, lineSrc, engine, judge, *triage, *parallel, os.Stderr, when)
		if err != nil {
			return err
		}
		bt.Triage = rs
	}
	if line := paceSummary(load, src, logs, tq); line != "" {
		fmt.Fprintln(os.Stderr, line)
	}

	if *output == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(bt)
	}
	if err := bt.writeText(stdout, cfg.Location); err != nil {
		return err
	}
	if len(bt.Triage) > 0 {
		return writeReplay(stdout, bt.Triage, cfg.Location)
	}
	return nil
}

// storedClasses returns the template classes a live Detective stored, when the config has a store. Backtests don't
// call the LLM; without stored classes, keywords decide what's an error, so a store that can't be read is only
// worth a line.
func storedClasses(ctx context.Context, cfg *config.Config) map[string]string {
	if cfg.Store.URL == "" {
		return nil
	}
	st, err := store.Open(ctx, cfg.Store, "backtest")
	if err == nil {
		defer st.Close()
		var classes map[string]string
		if classes, err = st.Classes(ctx); err == nil {
			return classes
		}
	}
	fmt.Fprintf(os.Stderr, "not using the template classes in the store: %v\n", err)
	return nil
}

type backtest struct {
	From         time.Time             `json:"from"`
	To           time.Time             `json:"to"`
	Interval     time.Duration         `json:"interval"`
	BaselineDays int                   `json:"baseline_days"`
	Signals      []string              `json:"signals"`
	Skipped      []detect.Skipped      `json:"skipped"`
	Candidates   []correlate.Candidate `json:"candidates"`
	Found        []detect.Signal       `json:"signals_found"`
	Changes      []detect.Change       `json:"changes"`
	Errors       []string              `json:"errors,omitempty"`
	// LogLines counts the lines read, including seeding.
	LogLines       int        `json:"log_lines,omitempty"`
	Templates      int        `json:"templates,omitempty"`
	TruncatedReads int        `json:"truncated_reads,omitempty"`
	Queries        *queryLoad `json:"queries"`
	Triage         []replayed `json:"triage,omitempty"`
	// Alerts are the alerts -alerts replayed, each with the candidate it took part in.
	Alerts []backtestAlert `json:"alerts,omitempty"`
}

// labelMap is a label set as a map.
func labelMap(ls model.LabelSet) map[string]string {
	out := make(map[string]string, len(ls))
	for k, v := range ls {
		out[string(k)] = string(v)
	}
	return out
}

// backtestAlert is a replayed alert's signal, with the candidate it opened or joined and the other detectors' signals
// in it; none when it only joins and nothing was open on its entity.
type backtestAlert struct {
	Signal    detect.Signal `json:"signal"`
	Candidate string        `json:"candidate,omitempty"`
	Title     string        `json:"title,omitempty"`
	With      []string      `json:"with,omitempty"`
}

// alertsIn returns the alerts' signals among found, each with the candidate it's in.
func alertsIn(found []detect.Signal, cands []correlate.Candidate) []backtestAlert {
	var out []backtestAlert
	for _, s := range found {
		if s.Detector != alerts.DetectorName {
			continue
		}
		a := backtestAlert{Signal: s}
		for _, c := range cands {
			if !slices.ContainsFunc(c.Signals, func(o detect.Signal) bool { return o.Key() == s.Key() }) {
				continue
			}
			a.Candidate, a.Title = c.ID, c.Title
			for _, o := range c.Signals {
				if o.Detector != alerts.DetectorName {
					if w := o.Detector + " " + o.Name; !slices.Contains(a.With, w) {
						a.With = append(a.With, w)
					}
				}
			}
			break
		}
		out = append(out, a)
	}
	return out
}

// queryLoad is what a backtest asked of each backend, including seeding and baselines.
type queryLoad struct {
	mu       sync.Mutex
	Backends map[string]*backendLoad `json:"backends"`
}

type backendLoad struct {
	Requests int           `json:"requests"`
	Errors   int           `json:"errors"`
	Time     time.Duration `json:"time"` // summed over requests, some of which ran at once
	// Paused is how long -pace had requests wait, summed, and Cached how many requests -cache answered instead.
	Paused time.Duration `json:"paused,omitempty"`
	Cached int64         `json:"cached,omitempty"`
}

func (q *queryLoad) observe(_ context.Context, r query.Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	b := q.backendLocked(r.Backend)
	b.Requests++
	b.Time += r.Took
	if r.Err != nil {
		b.Errors++
	}
}

// backend returns the load on backend, making it if need be.
func (q *queryLoad) backend(name string) *backendLoad {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.backendLocked(name)
}

func (q *queryLoad) backendLocked(name string) *backendLoad {
	if q.Backends == nil {
		q.Backends = map[string]*backendLoad{}
	}
	b := q.Backends[name]
	if b == nil {
		b = &backendLoad{}
		q.Backends[name] = b
	}
	return b
}

func (bt *backtest) writeText(w io.Writer, loc *time.Location) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if len(bt.Skipped) > 0 {
		fmt.Fprintln(tw, "Skipped signals:")
		for _, s := range bt.Skipped {
			fmt.Fprintf(tw, "  %s\t%s\n", s.Name, s.Reason)
		}
		fmt.Fprintln(tw)
	}

	type dayCount struct {
		total int
		by    map[string]int
	}
	days := map[string]*dayCount{}
	var order []string
	for d := bt.From.In(loc); d.Before(bt.To); d = d.AddDate(0, 0, 1) {
		k := d.Format(time.DateOnly)
		days[k] = &dayCount{by: map[string]int{}}
		order = append(order, k)
	}
	for _, s := range bt.Found {
		if dc := days[s.Start.In(loc).Format(time.DateOnly)]; dc != nil {
			dc.total++
			dc.by[s.Detector]++
		}
	}
	cands := map[string]*[3]int{} // total, recurring, critical
	for _, k := range order {
		cands[k] = &[3]int{}
	}
	for _, c := range bt.Candidates {
		if n := cands[c.Start.In(loc).Format(time.DateOnly)]; n != nil {
			n[0]++
			if len(c.Recurrence) > 0 {
				n[1]++
			}
			if c.Critical {
				n[2]++
			}
		}
	}
	fmt.Fprintln(tw, "Per day:\tcandidates\trecurring\tcritical\tsignals")
	for _, k := range order {
		dc, n := days[k], cands[k]
		var parts []string
		for _, det := range append(slices.Clone(config.Detectors), detect.DetectorSignature, detect.DetectorTemplate, traces.DetectorName, alerts.DetectorName) {
			if c := dc.by[det]; c > 0 {
				parts = append(parts, fmt.Sprintf("%s %d", det, c))
			}
		}
		fmt.Fprintf(tw, "  %s\t%d\t%d\t%d\t%d: %s\n", k, n[0], n[1], n[2], dc.total, strings.Join(parts, ", "))
	}
	span := bt.To.Sub(bt.From).Hours() / 24
	fmt.Fprintf(tw, "  average\t%.1f\t\t\t%.1f; %d changes in total\n", float64(len(bt.Candidates))/span, float64(len(bt.Found))/span, len(bt.Changes))
	if bt.LogLines > 0 {
		fmt.Fprintf(tw, "  logs\t%d lines read, %d templates", bt.LogLines, bt.Templates)
		if bt.TruncatedReads > 0 {
			fmt.Fprintf(tw, "; %d reads hit the line cap and skipped the rest of their range", bt.TruncatedReads)
		}
		fmt.Fprintln(tw)
	}
	if bt.Queries != nil && len(bt.Queries.Backends) > 0 {
		var parts []string
		for _, name := range []string{query.BackendPrometheus, query.BackendLoki} {
			if b := bt.Queries.Backends[name]; b != nil {
				part := fmt.Sprintf("%d to %s (%s of requests", b.Requests, name, b.Time.Round(time.Second))
				if b.Errors > 0 {
					part += fmt.Sprintf(", %d failed", b.Errors)
				}
				if b.Paused > 0 {
					part += fmt.Sprintf(", %s paused", b.Paused.Round(time.Second))
				}
				if b.Cached > 0 {
					part += fmt.Sprintf("; %d more from the cache", b.Cached)
				}
				parts = append(parts, part+")")
			}
		}
		fmt.Fprintf(tw, "  queries\t%s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintln(tw)

	fmt.Fprintln(tw, "Candidates:")
	for _, c := range bt.Candidates {
		dur := "ongoing"
		if !c.End.IsZero() {
			dur = strings.TrimSuffix(c.End.Sub(c.Start).Round(time.Minute).String(), "0s")
		}
		var tags []string
		if c.Critical {
			tags = append(tags, "critical")
		}
		if n := len(c.Recurrence); n > 0 {
			tags = append(tags, fmt.Sprintf("seen at this time on %d of the last %d days", n, correlate.RecurrenceDays))
		}
		if n := len(c.Changes); n > 0 {
			tags = append(tags, fmt.Sprintf("%d changes before", n))
		}
		tag := ""
		if len(tags) > 0 {
			tag = " [" + strings.Join(tags, "; ") + "]"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s%s\n", c.Start.In(loc).Format("01-02 15:04"), dur, c.Title, tag)
	}
	if len(bt.Alerts) > 0 {
		alone, with, none := 0, 0, 0
		for _, a := range bt.Alerts {
			switch {
			case a.Candidate == "":
				none++
			case len(a.With) == 0:
				alone++
			default:
				with++
			}
		}
		fmt.Fprintf(tw, "\nAlerts: %d replayed; %d with Detective's own signals, %d in candidates of their own, %d only joining and with nothing to join\n",
			len(bt.Alerts), with, alone, none)
		for _, a := range bt.Alerts {
			where := "only joining, beyond alerts.max_per_day, and nothing open on its entity"
			switch {
			case a.Candidate != "" && len(a.With) == 0:
				where = "alone: " + a.Title
			case a.Candidate != "":
				where = "with " + strings.Join(a.With, ", ") + ": " + a.Title
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", a.Signal.Start.In(loc).Format("01-02 15:04"), a.Signal.Name, a.Signal.Entity, where)
		}
	}
	return tw.Flush()
}

func parseTime(s string, loc *time.Location) (time.Time, error) {
	if t, err := time.ParseInLocation(time.DateOnly, s, loc); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}
