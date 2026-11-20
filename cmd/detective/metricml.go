package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/tracing"
)

const metricmlUsage = "usage: detective metricml replay -select <selector> [-select …] [-from time] [-to time]: runs learned models " +
	"of the selected series over history and reports what they would have flagged"

// runMetricML runs a metricml subcommand. There's one so far: replay.
func runMetricML(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "replay" {
		return errors.New(metricmlUsage)
	}
	return runMetricMLReplay(ctx, args[1:], stdout)
}

// selectorFlags collects repeated -select flags.
type selectorFlags []string

func (s *selectorFlags) String() string { return strings.Join(*s, " ") }

func (s *selectorFlags) Set(v string) error {
	if strings.TrimSpace(v) == "" || !plainSelector(v) {
		return fmt.Errorf("%q isn't a series selector such as {job=\"node\"}: the models take raw samples, so no functions or ranges", v)
	}
	*s = append(*s, v)
	return nil
}

// plainSelector reports whether v has no brackets outside its quoted values, so no function calls or ranges; a
// regular expression's brackets inside quotes are fine. An unterminated quote isn't.
func plainSelector(v string) bool {
	var quote rune
	escaped := false
	for _, r := range v {
		switch {
		case quote == 0 && strings.ContainsRune(`"'`+"`", r):
			quote = r
		case quote == 0 && strings.ContainsRune("()[]", r):
			return false
		case quote != 0 && escaped:
			escaped = false
		case quote != 0 && quote != '`' && r == '\\':
			escaped = true
		case r == quote:
			quote = 0
		}
	}
	return quote == 0
}

func runMetricMLReplay(ctx context.Context, args []string, stdout io.Writer) (err error) {
	fs := newFlagSet("metricml replay")
	configPath := configFlag(fs)
	var selectors selectorFlags
	fs.Var(&selectors, "select", `a series selector to model, such as '{job="docker-stats"}'; repeatable. Add __name__!~".+_bucket" to leave out histogram buckets, which aren't modelled`)
	fromFlag := fs.String("from", "", "start, as 2006-01-02 or RFC 3339 (default: 7 days before -to)")
	toFlag := fs.String("to", "", "end, as 2006-01-02 or RFC 3339 (default: now)")
	step := fs.Duration("step", 0, "the step history is read at (default: the detected scrape interval)")
	chunk := fs.Duration("chunk", 2*time.Hour, "how much history one query reads")
	warmup := fs.Duration("warmup", 48*time.Hour, "the start left out of the counts and signals, while the models fill their rings")
	sharesFlag := fs.String("shares", "0.3,0.1,0.2,0.5", "shares of a family's series anomalous at once that open a signal, to compare; the first one's signals are listed and matched")
	window := fs.Duration("window", 30*time.Minute, "how near a signal must be to a labelled finding or an alert on its scope to count as catching it")
	events := fs.Bool("events", true, "match the signals against the store's labelled findings and the metrics store's alerts")
	output := fs.String("output", "text", "text or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(selectors) == 0 {
		return errors.New(metricmlUsage)
	}
	var shares []float64
	for _, f := range strings.Split(*sharesFlag, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
		if err != nil || v <= 0 || v > 1 {
			return fmt.Errorf("-shares: %q isn't a share between 0 and 1", f)
		}
		shares = append(shares, v)
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, end := traceCommand(ctx, cfg, "metricml replay")
	defer func() { end(err) }()
	ctx = tracing.Bulk(ctx)
	if cfg.Sources.Prometheus == nil {
		return errors.New("the config has no sources.prometheus, which the models read")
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
	if !from.Add(*warmup).Before(to) {
		return errors.New("-from plus -warmup must be before -to: the models need about two days before they count")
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
	if *step == 0 {
		if *step = detect.ScrapeInterval(ctx, src, to); *step == 0 {
			*step = time.Minute
		}
	}
	types := map[string]string{}
	if md, err := pc.Metadata(ctx, "", ""); err != nil {
		fmt.Fprintf(os.Stderr, "no metric metadata (%v): series are typed by their names alone\n", err)
	} else {
		for name, ms := range md {
			if len(ms) > 0 {
				types[name] = string(ms[0].Type)
			}
		}
	}
	mapping := inventory.NewMapping(cfg.Entities)
	rollups := make([]metricml.RollupConfig, len(shares))
	for i, s := range shares {
		rollups[i] = metricml.DefaultRollup()
		rollups[i].Share = s
	}
	fmt.Fprintf(os.Stderr, "replaying %s → %s at %s for %s, counting from %s\n", from.In(cfg.Location).Format(time.DateTime),
		to.In(cfg.Location).Format(time.DateTime), *step, selectors.String(), from.Add(*warmup).In(cfg.Location).Format(time.DateTime))
	rep, err := metricml.Replay(ctx, src, metricml.ReplayOptions{
		Selectors: selectors, From: from, To: to, Step: *step, Chunk: *chunk, Warmup: *warmup,
		Config: metricml.DefaultConfig(), Rollups: rollups, Mapping: mapping, Types: types,
		Progress: func(done time.Time, t metricml.Totals) {
			fmt.Fprintf(os.Stderr, "  %s: %d series, %d models\n", done.In(cfg.Location).Format(time.DateTime), t.Series, t.Models)
		},
	})
	if err != nil {
		return err
	}
	var matches, p99Matches []metricml.Match
	if *events {
		evs, err := replayEvents(ctx, cfg, src, mapping, rep.CountFrom, to)
		if err != nil {
			fmt.Fprintf(os.Stderr, "events left out: %v\n", err)
		}
		matches = metricml.MatchEvents(evs, rep.Signals[0], *window)
		p99Matches = metricml.MatchEvents(evs, rep.P99Signals[0], *window)
	}
	out := replayOutput{Report: rep, Shares: shares, Window: *window, Matches: matches, P99Matches: p99Matches, Queries: load}
	if *output == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	return out.writeText(stdout, cfg.Location)
}

// replayEvents are the known events of the period: the findings people labelled, and the alerts that fired, each
// on its entity's scope, such as the host.
func replayEvents(ctx context.Context, cfg *config.Config, src *query.Metrics, mapping inventory.Mapping, from, to time.Time) ([]metricml.Event, error) {
	scopes := mapping.Levels[inventory.SourceMetrics].Scope
	scopeOf := func(labels map[string]string) string {
		for _, l := range scopes {
			if v := labels[l]; v != "" {
				return v
			}
		}
		return ""
	}
	var evs []metricml.Event
	var errs []error
	if cfg.Store.URL != "" {
		st, err := openStore(ctx, cfg, "metricml replay")
		if err != nil {
			errs = append(errs, err)
		} else {
			defer st.Close()
			fs, err := st.Findings(ctx, from, to, 100000)
			errs = append(errs, err)
			for _, f := range fs {
				if f.Feedback != "" && scopeOf(f.Entity) != "" {
					evs = append(evs, metricml.Event{At: f.Start, Scope: scopeOf(f.Entity), Kind: "finding", Name: f.Short(), Detail: f.Feedback + ": " + f.Verdict.Title})
				}
			}
		}
	}
	if len(scopes) > 0 {
		q := fmt.Sprintf(`max by (alertname, %s) (ALERTS{alertstate="firing"})`, strings.Join(scopes, ", "))
		ss, err := src.Range(ctx, q, from, to, 5*time.Minute)
		errs = append(errs, err)
		for _, s := range ss {
			var start, last time.Time
			for _, p := range s.Points {
				if start.IsZero() || p.T.Sub(last) > 10*time.Minute {
					start = p.T
					if scope := scopeOf(s.Labels); scope != "" {
						evs = append(evs, metricml.Event{At: start, Scope: scope, Kind: "alert", Name: s.Labels["alertname"]})
					}
				}
				last = p.T
			}
		}
	}
	return evs, errors.Join(errs...)
}

type replayOutput struct {
	Report  *metricml.ReplayReport `json:"report"`
	Shares  []float64              `json:"shares"`
	Window  time.Duration          `json:"match_window"`
	Matches []metricml.Match       `json:"matches"`
	// P99Matches are the same events against the percentile rule's signals at the first share.
	P99Matches []metricml.Match `json:"p99_matches"`
	Queries    *queryLoad       `json:"queries"`
}

// bitCounts sums series' samples by what they scored, under Netdata's rule and the percentile rule.
type bitCounts struct {
	series, constant            int
	scored, kmeans, level, anom int
	p99KMeans, p99Level, p99    int
}

func (b *bitCounts) add(s metricml.SeriesReport) {
	b.series++
	if s.Constant {
		b.constant++
	}
	b.scored += s.Scored
	b.kmeans += s.KMeans
	b.level += s.Level
	b.anom += s.Anomalous
	b.p99KMeans += s.P99KMeans
	b.p99Level += s.P99Level
	b.p99 += s.P99Anomalous
}

// rules writes the k-means bits, level bits and anomalous samples as Netdata's rule / the percentile rule.
func (b bitCounts) rules() string {
	return b.pct(b.kmeans) + " / " + b.pct(b.p99KMeans) + "\t" + b.pct(b.level) + " / " + b.pct(b.p99Level) + "\t" + b.pct(b.anom) + " / " + b.pct(b.p99)
}

func (b bitCounts) pct(n int) string {
	if b.scored == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(n)/float64(b.scored))
}

func (o replayOutput) writeText(w io.Writer, loc *time.Location) error {
	rep := o.Report
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	days := rep.To.Sub(rep.CountFrom).Hours() / 24
	t := rep.Totals
	fmt.Fprintf(tw, "Replayed %s → %s at %s; counted from %s (%.1f days).\n", rep.From.In(loc).Format(time.DateTime),
		rep.To.In(loc).Format(time.DateTime), rep.Step, rep.CountFrom.In(loc).Format(time.DateTime), days)
	fmt.Fprintf(tw, "%d series modelled (%d raw series skipped: buckets and the like), %d models; %d trainings, %d kept the old models "+
		"(the window was mostly anomalous), %d had too few values, %d learned a new normal.\n",
		t.Series, t.Skipped, t.Models, t.Trained, t.KeptOld, t.TooFew, t.Absorbed)
	fmt.Fprintln(tw, "Each sample is scored under two rules, shown as netdata / p99. Netdata's rule sets a model's bar at nearly the "+
		"farthest vector and the widest values it was trained on, so one extreme left in training mutes the model; the "+
		"percentile rule sets it at the 99th percentile of the distances and the 0.5th to 99.5th of the values. Training "+
		"follows Netdata's rule only. The percentiles need a fine step to trim a spike: one sample's spike touches about 9 "+
		"vectors, under 1% of a 6-hour window at 15 s (1,440 vectors) but not at 1 m (360).")
	fmt.Fprintln(tw)

	byJob := map[string]*bitCounts{}
	type famKey struct{ job, family, kind string }
	byFamily := map[famKey]*bitCounts{}
	for _, s := range rep.Series {
		job := cmp.Or(s.Labels["job"], "(no job)")
		if byJob[job] == nil {
			byJob[job] = &bitCounts{}
		}
		byJob[job].add(s)
		k := famKey{job, s.Family, s.Kind}
		if byFamily[k] == nil {
			byFamily[k] = &bitCounts{}
		}
		byFamily[k].add(s)
	}
	fmt.Fprintln(tw, "By job:\tseries\tconstant\tscored samples\tk-means bits\tlevel bits\tanomalous")
	jobs := make([]string, 0, len(byJob))
	for j := range byJob {
		jobs = append(jobs, j)
	}
	slices.Sort(jobs)
	for _, j := range jobs {
		b := byJob[j]
		fmt.Fprintf(tw, "  %s\t%d\t%d\t%d\t%s\n", j, b.series, b.constant, b.scored, b.rules())
	}
	fmt.Fprintln(tw)

	fams := make([]famKey, 0, len(byFamily))
	for k := range byFamily {
		fams = append(fams, k)
	}
	slices.SortFunc(fams, func(a, b famKey) int {
		x, y := byFamily[a], byFamily[b]
		return cmp.Or(cmp.Compare(y.kmeans+y.level, x.kmeans+x.level), cmp.Compare(a.family, b.family))
	})
	fmt.Fprintln(tw, "Families with the most bits:\tjob\tkind\tseries\tk-means bits\tlevel bits\tanomalous")
	for _, k := range fams[:min(len(fams), 20)] {
		b := byFamily[k]
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%s\n", k.family, k.job, k.kind, b.series, b.rules())
	}
	fmt.Fprintln(tw)

	// The families where the rules differ most: anomalous samples under one and not the other.
	slices.SortFunc(fams, func(a, b famKey) int {
		x, y := byFamily[a], byFamily[b]
		return cmp.Or(cmp.Compare(absInt(y.p99-y.anom), absInt(x.p99-x.anom)), cmp.Compare(a.family, b.family))
	})
	fmt.Fprintln(tw, "Families where the rules differ most:\tjob\tkind\tseries\tk-means bits\tlevel bits\tanomalous")
	for _, k := range fams[:min(len(fams), 20)] {
		if b := byFamily[k]; b.p99 != b.anom {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%s\n", k.family, k.job, k.kind, b.series, b.rules())
		}
	}
	fmt.Fprintln(tw)

	series := slices.Clone(rep.Series)
	slices.SortFunc(series, func(a, b metricml.SeriesReport) int { return cmp.Compare(b.KMeans+b.Level, a.KMeans+a.Level) })
	fmt.Fprintln(tw, "Series with the most bits:\tkind\tk-means\tlevel\tanomalous samples")
	for _, s := range series[:min(len(series), 10)] {
		fmt.Fprintf(tw, "  %s\t%s\t%d / %d\t%d / %d\t%d / %d\n", seriesName(s.Labels), s.Kind, s.KMeans, s.P99KMeans, s.Level, s.P99Level, s.Anomalous, s.P99Anomalous)
	}
	fmt.Fprintln(tw)

	fmt.Fprintln(tw, "Signals at each share:\tsignals\ta day\tmedian minutes")
	for i, share := range o.Shares {
		n, median := signalStats(rep.Signals[i], rep.To)
		pn, pmedian := signalStats(rep.P99Signals[i], rep.To)
		fmt.Fprintf(tw, "  %.2f\t%d / %d\t%.1f / %.1f\t%.0f / %.0f\n", share, n, pn, float64(n)/days, float64(pn)/days, median, pmedian)
	}
	fmt.Fprintln(tw)

	for _, r := range []struct {
		name string
		sigs []detect.Signal
	}{{"Netdata's rule", rep.Signals[0]}, {"the percentile rule", rep.P99Signals[0]}} {
		fmt.Fprintf(tw, "Signals under %s at a share of %.2f (%d; the first 50):\tminutes\tentity\tfamily\tpeak ratio\n", r.name, o.Shares[0], len(r.sigs))
		for _, s := range r.sigs[:min(len(r.sigs), 50)] {
			end := s.End
			if end.IsZero() {
				end = rep.To
			}
			fmt.Fprintf(tw, "  %s\t%.0f\t%s\t%s\t%.1f\n", s.Start.In(loc).Format(time.DateTime), end.Sub(s.Start).Minutes(), s.Entity, s.Name, s.Score)
		}
		fmt.Fprintln(tw)
	}

	if o.Matches != nil {
		caught := func(ms []metricml.Match, kind string) (n, of int) {
			for _, m := range ms {
				if m.Event.Kind == kind {
					of++
					if len(m.Signals) > 0 {
						n++
					}
				}
			}
			return n, of
		}
		fn, fof := caught(o.Matches, "finding")
		an, aof := caught(o.Matches, "alert")
		pfn, _ := caught(o.P99Matches, "finding")
		pan, _ := caught(o.P99Matches, "alert")
		fmt.Fprintf(tw, "Known events with a signal on their scope within %s (netdata / p99): %d / %d of %d labelled findings, %d / %d of %d alert episodes.\n",
			o.Window, fn, pfn, fof, an, pan, aof)
		fmt.Fprintln(tw, "  when\tkind\tscope\twhat\tnetdata\tp99")
		for i, m := range o.Matches {
			what := m.Event.Name
			if m.Event.Detail != "" {
				what += " (" + truncate(m.Event.Detail, 60) + ")"
			}
			var p99 []detect.Signal
			if i < len(o.P99Matches) {
				p99 = o.P99Matches[i].Signals
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", m.Event.At.In(loc).Format(time.DateTime), m.Event.Kind, m.Event.Scope, what,
				families(m.Signals), families(p99))
		}
		fmt.Fprintln(tw)
	}
	if o.Queries != nil {
		for name, b := range o.Queries.Backends {
			fmt.Fprintf(tw, "Queries to %s: %d (%d failed), %s in all.\n", name, b.Requests, b.Errors, b.Time.Round(time.Second))
		}
	}
	return tw.Flush()
}

// signalStats counts signals and their median minutes, an open one's up to end.
func signalStats(sigs []detect.Signal, end time.Time) (n int, median float64) {
	mins := make([]float64, 0, len(sigs))
	for _, s := range sigs {
		e := s.End
		if e.IsZero() {
			e = end
		}
		mins = append(mins, e.Sub(s.Start).Minutes())
	}
	slices.Sort(mins)
	if len(mins) > 0 {
		median = mins[len(mins)/2]
	}
	return len(sigs), median
}

// families lists signals' families once each, or - for none.
func families(sigs []detect.Signal) string {
	var fams []string
	for _, s := range sigs {
		if !slices.Contains(fams, s.Name) {
			fams = append(fams, s.Name)
		}
	}
	return cmp.Or(strings.Join(fams, ", "), "-")
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// seriesName writes labels as name{label="value", …}.
func seriesName(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "__name__" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.Quote(labels[k]))
	}
	return labels["__name__"] + "{" + strings.Join(parts, ", ") + "}"
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
