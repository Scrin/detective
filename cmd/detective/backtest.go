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

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/source/grafana"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/store"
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
	if err := fs.Parse(args); err != nil {
		return err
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

	bt := backtest{From: from, To: to, Interval: set.Interval, BaselineDays: set.BaselineDays, Skipped: skipped, Signals: engine.Names(), Queries: load}
	progress := os.Stderr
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

	if *triage > 0 {
		fmt.Fprintf(os.Stderr, "triaging %d of %d candidates\n", min(*triage, len(bt.Candidates)), len(bt.Candidates))
		var lineSrc detect.LineSource
		if logs != nil {
			lineSrc = logs
		}
		rs, err := replayTriage(ctx, cfg, eps, sources, lineSrc, engine.Split, bt.Candidates, *triage, os.Stderr)
		if err != nil {
			return err
		}
		bt.Triage = rs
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
}

func (q *queryLoad) observe(_ context.Context, r query.Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.Backends == nil {
		q.Backends = map[string]*backendLoad{}
	}
	b := q.Backends[r.Backend]
	if b == nil {
		b = &backendLoad{}
		q.Backends[r.Backend] = b
	}
	b.Requests++
	b.Time += r.Took
	if r.Err != nil {
		b.Errors++
	}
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
		for _, det := range append(slices.Clone(config.Detectors), detect.DetectorSignature, detect.DetectorTemplate) {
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
	return tw.Flush()
}

func parseTime(s string, loc *time.Location) (time.Time, error) {
	if t, err := time.ParseInLocation(time.DateOnly, s, loc); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}
