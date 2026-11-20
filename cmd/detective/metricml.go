package main

import (
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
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

// rollupFlags collects repeated -rollup flags: each a rollup's settings that differ from the defaults.
type rollupFlags struct {
	labels []string
	cfgs   []metricml.RollupConfig
}

func (r *rollupFlags) String() string { return strings.Join(r.labels, "; ") }

func (r *rollupFlags) Set(v string) error {
	c := metricml.DefaultRollup()
	bad := func(kv string) error {
		return fmt.Errorf("%q in %q: want settings such as share=0.3 min=2 hold=5m after=10m ratio=4; the keys are share, min, hold, after, ratio, established and close", kv, v)
	}
	for _, kv := range strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' }) {
		k, val, ok := strings.Cut(kv, "=")
		if !ok {
			return bad(kv)
		}
		var err error
		switch k {
		case "share":
			c.Share, err = strconv.ParseFloat(val, 64)
			if err == nil && (c.Share <= 0 || c.Share > 1) {
				err = errors.New("a share is between 0 and 1")
			}
		case "min":
			c.MinAnomalous, err = strconv.Atoi(val)
		case "ratio":
			c.EscapeRatio, err = strconv.ParseFloat(val, 64)
		case "hold":
			c.Hold, err = time.ParseDuration(val)
		case "after":
			c.EscapeAfter, err = time.ParseDuration(val)
		case "established":
			c.Established, err = time.ParseDuration(val)
		case "close":
			c.CloseAfter, err = time.ParseDuration(val)
		default:
			return bad(kv)
		}
		if err != nil {
			return fmt.Errorf("%w (%w)", bad(kv), err)
		}
	}
	r.labels = append(r.labels, cmp.Or(strings.TrimSpace(v), "default"))
	r.cfgs = append(r.cfgs, c)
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
	var rollups rollupFlags
	fs.Var(&rollups, "rollup", "when anomalous series open a signal, as settings that differ from the defaults, such as 'share=0.5 min=3 hold=10m after=30m ratio=8'; "+
		"repeat it to compare several in one run, the first listed and matched against the events. The keys: share and min, the share and least number of a family's "+
		"series anomalous at once; after, ratio and established, how long, how far and since how long one series must be; hold, how long the family must meet "+
		"either before its signal opens; close, how long it must be calm before its signal ends")
	window := fs.Duration("window", 30*time.Minute, "how near a signal must be to a labelled finding or an alert on its scope to count as catching it")
	events := fs.Bool("events", true, "match the signals against the store's labelled findings and the metrics store's alerts")
	output := fs.String("output", "text", "text or json")
	jsonPath := fs.String("json", "", "also write the report as JSON to this file, so one run gives both")
	findingsPath := fs.String("findings", "", "read the labelled findings to match from this file, one finding's JSON a line as exported from a store, instead of from store.url")
	cacheDir := fs.String("cache", "", "keep the series read in this directory, so a replay with the same -from, -to, -step and -chunk reads them from disk instead of the metrics store")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(selectors) == 0 {
		return errors.New(metricmlUsage)
	}
	if len(rollups.cfgs) == 0 {
		_ = rollups.Set("")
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
	src.KeepName = true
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
	fmt.Fprintf(os.Stderr, "replaying %s → %s at %s for %s, counting from %s\n", from.In(cfg.Location).Format(time.DateTime),
		to.In(cfg.Location).Format(time.DateTime), *step, selectors.String(), from.Add(*warmup).In(cfg.Location).Format(time.DateTime))
	var ranger metricml.Ranger = src
	var cache *replayCache
	if *cacheDir != "" {
		if err := os.MkdirAll(*cacheDir, 0o700); err != nil {
			return fmt.Errorf("-cache: %w", err)
		}
		cache = &replayCache{src: src, dir: *cacheDir}
		ranger = cache
	}
	rep, err := metricml.Replay(ctx, ranger, metricml.ReplayOptions{
		Selectors: selectors, From: from, To: to, Step: *step, Chunk: *chunk, Warmup: *warmup,
		Config: metricml.DefaultConfig(), Rollups: rollups.cfgs, Mapping: mapping, Types: types,
		Progress: func(done time.Time, t metricml.Totals) {
			fmt.Fprintf(os.Stderr, "  %s: %d series, %d models, %d raw series skipped\n", done.In(cfg.Location).Format(time.DateTime), t.Series, t.Models, t.Skipped)
		},
	})
	if err != nil {
		return err
	}
	if cache != nil {
		fmt.Fprintf(os.Stderr, "cache: %d queries read from %s, %d from the metrics store\n", cache.hits, cache.dir, cache.misses)
	}
	if rep.Totals.Series == 0 {
		return fmt.Errorf("no series modelled (%d raw series skipped): check that the selectors match series in the metrics store over the period", rep.Totals.Skipped)
	}
	var matches, trimmedMatches []metricml.Match
	if *events {
		evs, err := replayEvents(ctx, cfg, ranger, mapping, rep.CountFrom, to, *findingsPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "events left out: %v\n", err)
		}
		matches = metricml.MatchEvents(evs, rep.Signals[0], *window)
		trimmedMatches = metricml.MatchEvents(evs, rep.TrimmedSignals[0], *window)
	}
	out := replayOutput{Report: rep, Rollups: rollups.labels, Window: *window, Matches: matches, TrimmedMatches: trimmedMatches, Queries: load}
	if *jsonPath != "" {
		b, err := json.MarshalIndent(out, "", "  ")
		if err == nil {
			err = os.WriteFile(*jsonPath, append(b, '\n'), 0o600)
		}
		if err != nil {
			return fmt.Errorf("-json: %w", err)
		}
	}
	if *output == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	return out.writeText(stdout, cfg.Location)
}

// replayEvents are the known events of the period: the findings people labelled, and the alerts that fired, each
// on its entity's scope, such as the host.
func replayEvents(ctx context.Context, cfg *config.Config, src metricml.Ranger, mapping inventory.Mapping, from, to time.Time, findingsPath string) ([]metricml.Event, error) {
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
	var found []finding.Finding
	switch {
	case findingsPath != "":
		fs, err := readFindings(findingsPath)
		errs = append(errs, err)
		for _, f := range fs {
			if !f.Start.Before(from) && f.Start.Before(to) {
				found = append(found, f)
			}
		}
	case cfg.Store.URL != "":
		st, err := openStore(ctx, cfg, "metricml replay")
		if err != nil {
			errs = append(errs, err)
			break
		}
		defer st.Close()
		fs, err := st.Findings(ctx, from, to, 100000)
		errs = append(errs, err)
		found = fs
	}
	for _, f := range found {
		if scopeOf(f.Entity) != "" {
			evs = append(evs, metricml.Event{
				At: f.Start, Scope: scopeOf(f.Entity), Kind: "finding", Name: f.Short(), Label: cmp.Or(f.Feedback, unlabelled), Detail: f.Verdict.Title,
			})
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

// unlabelled is the label of a finding nobody gave feedback on.
const unlabelled = "unlabelled"

// readFindings reads findings from a file with one finding's JSON a line, such as a store's findings table exported
// with psql.
func readFindings(path string) ([]finding.Finding, error) {
	b, err := os.ReadFile(path) //nolint:gosec // a file the person running the replay names
	if err != nil {
		return nil, fmt.Errorf("-findings: %w", err)
	}
	var out []finding.Finding
	for i, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var f finding.Finding
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			return nil, fmt.Errorf("-findings: %s line %d isn't a finding's JSON: %w", path, i+1, err)
		}
		out = append(out, f)
	}
	return out, nil
}

// replayOutput is a replay's report with what it was matched against, as text or JSON.
type replayOutput struct {
	Report *metricml.ReplayReport `json:"report"`
	// Rollups are the -rollup settings, in the order of the report's signal lists.
	Rollups []string         `json:"rollups"`
	Window  time.Duration    `json:"match_window"`
	Matches []metricml.Match `json:"matches"`
	// TrimmedMatches are the same events against the trimmed rule's signals at the first share.
	TrimmedMatches []metricml.Match `json:"trimmed_matches"`
	Queries        *queryLoad       `json:"queries"`
}

// bitCounts sums series' samples by what they scored, under Netdata's rule and the trimmed rule.
type bitCounts struct {
	series, constant            int
	scored, kmeans, level, anom int
	trimKMeans, trimLevel, trim int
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
	b.trimKMeans += s.TrimmedKMeans
	b.trimLevel += s.TrimmedLevel
	b.trim += s.TrimmedAnomalous
}

// rules writes the k-means bits, level bits and anomalous samples as Netdata's rule / the trimmed rule.
func (b bitCounts) rules() string {
	return b.pct(b.kmeans) + " / " + b.pct(b.trimKMeans) + "\t" + b.pct(b.level) + " / " + b.pct(b.trimLevel) + "\t" + b.pct(b.anom) + " / " + b.pct(b.trim)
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
	fmt.Fprintf(tw, "%d series modelled (%d raw series skipped: buckets and the like; %d gauges modelled as counters' rates, since they only rose), "+
		"%d models; %d trainings, %d kept the old models (the window was mostly anomalous), %d had too few values, %d learned a new normal.\n",
		t.Series, t.Skipped, t.Retyped, t.Models, t.Trained, t.KeptOld, t.TooFew, t.Absorbed)
	fmt.Fprintln(tw, "Each sample is scored under two rules, shown as netdata / trimmed. Netdata's rule sets a model's bar at nearly "+
		"the farthest vector and the widest values it was trained on, so one spike left in training mutes the model; the "+
		"trimmed rule leaves out the farthest 1% of the vectors, and at least the 9 one sample's spike shows in, and the "+
		"lowest and highest 0.5% of the values, and at least one at each end. Training follows Netdata's rule only.")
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
		return cmp.Or(cmp.Compare(absInt(y.trim-y.anom), absInt(x.trim-x.anom)), cmp.Compare(a.family, b.family))
	})
	fmt.Fprintln(tw, "Families where the rules differ most:\tjob\tkind\tseries\tk-means bits\tlevel bits\tanomalous")
	for _, k := range fams[:min(len(fams), 20)] {
		if b := byFamily[k]; b.trim != b.anom {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%s\n", k.family, k.job, k.kind, b.series, b.rules())
		}
	}
	fmt.Fprintln(tw)

	series := slices.Clone(rep.Series)
	slices.SortFunc(series, func(a, b metricml.SeriesReport) int { return cmp.Compare(b.KMeans+b.Level, a.KMeans+a.Level) })
	fmt.Fprintln(tw, "Series with the most bits:\tkind\tk-means\tlevel\tanomalous samples")
	for _, s := range series[:min(len(series), 10)] {
		fmt.Fprintf(tw, "  %s\t%s\t%d / %d\t%d / %d\t%d / %d\n", seriesName(s.Labels), s.Kind, s.KMeans, s.TrimmedKMeans, s.Level, s.TrimmedLevel, s.Anomalous, s.TrimmedAnomalous)
	}
	fmt.Fprintln(tw)

	fmt.Fprintln(tw, "Signals for each rollup:\tsignals\ta day\tmedian minutes\tan hour or longer\tby one series")
	for i, label := range o.Rollups {
		a, b := signalStats(rep.Signals[i], rep.To), signalStats(rep.TrimmedSignals[i], rep.To)
		fmt.Fprintf(tw, "  %s\t%d / %d\t%.1f / %.1f\t%.0f / %.0f\t%d / %d\t%d / %d\n", label, a.n, b.n, float64(a.n)/days, float64(b.n)/days,
			a.median, b.median, a.hourLong, b.hourLong, a.lone, b.lone)
	}
	fmt.Fprintln(tw)

	for _, r := range []struct {
		name string
		sigs []detect.Signal
	}{{"Netdata's rule", rep.Signals[0]}, {"the trimmed rule", rep.TrimmedSignals[0]}} {
		fmt.Fprintf(tw, "Signals under %s for %s (%d; the first 50):\tminutes\tentity\tfamily\tpeak ratio\n", r.name, o.Rollups[0], len(r.sigs))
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
		pfn, _ := caught(o.TrimmedMatches, "finding")
		pan, _ := caught(o.TrimmedMatches, "alert")
		fmt.Fprintf(tw, "Known events with a signal on their scope within %s (netdata / trimmed), for %s: %d / %d of %d findings, %d / %d of %d alert episodes.\n",
			o.Window, o.Rollups[0], fn, pfn, fof, an, pan, aof)
		labels := append(slices.Clone(finding.Feedbacks), unlabelled)
		events := make([]metricml.Event, len(o.Matches))
		for i, m := range o.Matches {
			events[i] = m.Event
		}
		fmt.Fprint(tw, "  with a signal, by rollup")
		for _, label := range labels {
			fmt.Fprintf(tw, "\tfindings %s", label)
		}
		fmt.Fprintln(tw, "\talert episodes")
		for i, label := range o.Rollups {
			nd := metricml.MatchEvents(events, rep.Signals[i], o.Window)
			tr := metricml.MatchEvents(events, rep.TrimmedSignals[i], o.Window)
			fmt.Fprintf(tw, "  %s", label)
			for _, l := range labels {
				n, of := caught(byLabel(nd, l), "finding")
				tn, _ := caught(byLabel(tr, l), "finding")
				fmt.Fprintf(tw, "\t%d / %d of %d", n, tn, of)
			}
			n, of := caught(nd, "alert")
			tn, _ := caught(tr, "alert")
			fmt.Fprintf(tw, "\t%d / %d of %d\n", n, tn, of)
		}
		fmt.Fprintln(tw, "  when\tkind\tscope\twhat\tnetdata\ttrimmed")
		for i, m := range o.Matches {
			if m.Event.Label == unlabelled {
				continue // counted above; listing them all would drown the labelled ones
			}
			what := m.Event.Name
			if m.Event.Label != "" {
				what += " " + m.Event.Label
			}
			if m.Event.Detail != "" {
				what += " (" + truncate(m.Event.Detail, 60) + ")"
			}
			var trim []detect.Signal
			if i < len(o.TrimmedMatches) {
				trim = o.TrimmedMatches[i].Signals
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", m.Event.At.In(loc).Format(time.DateTime), m.Event.Kind, m.Event.Scope, what,
				families(m.Signals), families(trim))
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

// replayCache reads range queries through src and keeps each answer in dir, by its query, range and step, so a
// replay of the same period reads them from disk instead of the metrics store.
type replayCache struct {
	src          metricml.Ranger
	dir          string
	hits, misses int
}

// cachedSeries is a series as the cache keeps it: times in Unix milliseconds, each but the first as the difference
// from the one before, which compresses well.
type cachedSeries struct {
	Labels map[string]string
	Times  []int64
	Values []float64
}

func (c *replayCache) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%d\x00%d", q, start.UnixMilli(), end.UnixMilli(), step.Milliseconds()))
	path := filepath.Join(c.dir, hex.EncodeToString(sum[:16])+".gob.gz")
	if ss, err := readCachedSeries(path); err == nil {
		c.hits++
		return ss, nil
	}
	ss, err := c.src.Range(ctx, q, start, end, step)
	if err != nil {
		return nil, err
	}
	c.misses++
	if err := writeCachedSeries(path, ss); err != nil {
		return nil, fmt.Errorf("-cache: %w", err)
	}
	return ss, nil
}

func readCachedSeries(path string) ([]query.Series, error) {
	f, err := os.Open(path) //nolint:gosec // the cache's own file, named by a hash
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	var cs []cachedSeries
	if err := gob.NewDecoder(zr).Decode(&cs); err != nil {
		return nil, err
	}
	out := make([]query.Series, len(cs))
	for i, c := range cs {
		if len(c.Times) != len(c.Values) {
			return nil, fmt.Errorf("%s: a series with %d times and %d values", path, len(c.Times), len(c.Values))
		}
		s := query.Series{Labels: c.Labels, Points: make([]query.Point, len(c.Times))}
		var ms int64
		for j, d := range c.Times {
			ms += d
			s.Points[j] = query.Point{T: time.UnixMilli(ms), V: c.Values[j]}
		}
		out[i] = s
	}
	return out, nil
}

func writeCachedSeries(path string, ss []query.Series) error {
	cs := make([]cachedSeries, len(ss))
	for i, s := range ss {
		c := cachedSeries{Labels: s.Labels, Times: make([]int64, len(s.Points)), Values: make([]float64, len(s.Points))}
		var prev int64
		for j, p := range s.Points {
			ms := p.T.UnixMilli()
			c.Times[j], c.Values[j], prev = ms-prev, p.V, ms
		}
		cs[i] = c
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	zw, _ := gzip.NewWriterLevel(tmp, gzip.BestSpeed)
	err = gob.NewEncoder(zw).Encode(cs)
	err = errors.Join(err, zw.Close(), tmp.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// byLabel keeps the matches of findings labelled label.
func byLabel(ms []metricml.Match, label string) []metricml.Match {
	var out []metricml.Match
	for _, m := range ms {
		if m.Event.Label == label {
			out = append(out, m)
		}
	}
	return out
}

// signalCounts are a rollup's signals: how many, their median minutes, how many lasted an hour or more, and how
// many one series opened on its own.
type signalCounts struct {
	n, hourLong, lone int
	median            float64
}

// signalStats counts signals, an open one's minutes up to end.
func signalStats(sigs []detect.Signal, end time.Time) signalCounts {
	c := signalCounts{n: len(sigs)}
	mins := make([]float64, 0, len(sigs))
	for _, s := range sigs {
		e := s.End
		if e.IsZero() {
			e = end
		}
		m := e.Sub(s.Start).Minutes()
		mins = append(mins, m)
		if m >= 60 {
			c.hourLong++
		}
		if strings.HasPrefix(s.Summary, "one series") {
			c.lone++
		}
	}
	slices.Sort(mins)
	if len(mins) > 0 {
		c.median = mins[len(mins)/2]
	}
	return c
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
