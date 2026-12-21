package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/store"
)

// evalCase is a stored finding to judge again: the case behind it and its candidate.
type evalCase struct {
	// name is the finding's short ID, with #n for its n-th judgement when it was judged again since.
	name    string
	finding finding.Finding
	stored  *agent.Case
	cand    correlate.Candidate
	// at and again are, for a judgement made after the first, when it was made and what the live loop's evidence said
	// of the judgement before, so a live triage replays it as it was made; zero and nil for a first triage.
	at    time.Time
	again *agent.Again
}

// evalAnswer is one variant's judgement of one case in one run.
type evalAnswer struct {
	Variant   string         `json:"variant"`
	Run       int            `json:"run"`
	Finding   string         `json:"finding"`
	Label     string         `json:"label,omitempty"`
	Verdict   *agent.Verdict `json:"verdict,omitempty"`
	Notify    bool           `json:"notify"`
	Problems  []string       `json:"problems,omitempty"`
	ToolCalls int            `json:"tool_calls"`
	Usage     agent.Usage    `json:"usage"`
	Took      string         `json:"took"`
	Error     string         `json:"error,omitempty"`
	took      time.Duration
}

// evalVariant is a variant set up to judge: by asking again from stored evidence, or by triaging live.
type evalVariant struct {
	config.EvalVariant
	judge func(ctx context.Context, c evalCase, all []correlate.Candidate) (*agent.Case, time.Duration, error)
}

func runEval(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("eval")
	configPath := configFlag(fs)
	storeURL := fs.String("store", "", "the store's connection string, such as a copy's (default: store.url from the config)")
	variantsPath := fs.String("variants", "", "a file of variants to compare: models, endpoints and prompts (default: the config's llm)")
	runs := fs.Int("runs", 1, "how many times each variant judges each case; more show how much its answers vary")
	since := fs.Duration("since", 0, "only cases that started within this, such as 720h (default: all)")
	only := fs.String("cases", "", "comma-separated finding IDs to judge, labelled or not, with #n for a finding's n-th judgement when it was judged again (default: every labelled judgement)")
	live := fs.Bool("live", false, "triage again with today's evidence and tools as of each case's time, which reads the stack as backtest does (default: judge the stored evidence again)")
	outPath := fs.String("out", "", "also write every answer to this file, as JSON lines")
	parallel := fs.Int("parallel", 1, "how many variants judge at once; each still takes its cases one at a time, at its own requests_per_minute, so more than the variants gains nothing")
	rf := addReplayFlags(fs, true) // for -live
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rf.check(); err != nil {
		return err
	}
	if *runs < 1 {
		return errors.New("-runs must be 1 or more")
	}
	if *parallel < 1 {
		return errors.New("-parallel must be 1 or more")
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if *storeURL != "" {
		cfg.Store.URL = *storeURL
	}
	var variants []config.EvalVariant
	switch {
	case *variantsPath != "":
		if variants, err = config.LoadVariants(*variantsPath, cfg.LLM); err != nil {
			return err
		}
	case cfg.LLM != nil:
		variants = []config.EvalVariant{{Name: cfg.LLM.Model, LLM: cfg.LLM}}
	default:
		return errors.New("the config has no llm section: add one, or give -variants")
	}
	st, err := openStore(ctx, cfg, "eval")
	if err != nil {
		return err
	}
	defer st.Close()
	cases, all, err := evalCases(ctx, st, *since, *only)
	if err != nil {
		return err
	}
	if len(cases) == 0 {
		if *only != "" {
			return fmt.Errorf("none of %s is a stored finding with its case", *only)
		}
		return errors.New("no labelled findings to judge: give findings feedback with `detective feedback` or the web UI first")
	}
	var liveFlags *replayFlags
	if *live {
		liveFlags = &rf
	}
	set, stack, err := setUpVariants(ctx, cfg, variants, liveFlags)
	if err != nil {
		return err
	}

	var out io.Writer
	if *outPath != "" {
		f, err := os.Create(*outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	mode := "the stored evidence, judged again"
	if *live {
		mode = "a new triage with today's evidence and tools, as of each case's time"
	}
	fmt.Fprintf(os.Stderr, "eval: %d %s × %d %s × %d %s, from %s\n", len(cases), plural(len(cases), "case", "cases"), len(set),
		plural(len(set), "variant", "variants"), *runs, plural(*runs, "run", "runs"), mode)
	answers, err := judgeAll(ctx, set, cases, all, *runs, *parallel, cfg.Notify.Alertmanager.MinSeverity, out)
	if err != nil {
		return err
	}
	if stack != nil {
		if line := paceSummary(nil, stack.metrics, stack.logs, nil); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
	}
	return writeEval(stdout, cases, set, answers, *runs, mode, cfg.Notify.Alertmanager.MinSeverity)
}

// judgeAll has every variant judge every case, runs times, and returns the answers in order: run by run, case by
// case, variant by variant. Up to parallel variants judge at once, each one case at a time, as a variant's triage
// replays one case's time at a time. Each answer is reported, and written to out, as it comes.
func judgeAll(ctx context.Context, set []evalVariant, cases []evalCase, all []correlate.Candidate, runs, parallel int,
	minSeverity config.Severity, out io.Writer,
) ([]evalAnswer, error) {
	answers := make([]evalAnswer, runs*len(cases)*len(set))
	var mu sync.Mutex
	one := func(run, i, j int) {
		v, c := set[j], cases[i]
		a := judge(ctx, v, c, all, run, minSeverity)
		mu.Lock()
		defer mu.Unlock()
		answers[((run-1)*len(cases)+i)*len(set)+j] = a
		if out != nil {
			line, _ := json.Marshal(a)
			fmt.Fprintln(out, string(line))
		}
		result := a.Error
		if a.Verdict != nil {
			result = a.Verdict.Verdict + " " + a.Verdict.Severity
			if a.Notify {
				result += ", would notify"
			}
		}
		fmt.Fprintf(os.Stderr, "  run %d, case %d of %d (%s), %s: %s\n", run, i+1, len(cases), a.Finding, v.Name, result)
	}
	if parallel == 1 || len(set) == 1 {
		for run := 1; run <= runs; run++ {
			for i := range cases {
				for j := range set {
					if one(run, i, j); ctx.Err() != nil {
						return nil, ctx.Err()
					}
				}
			}
		}
		return answers, nil
	}
	// A slot for each variant judging now: each variant's cases in turn, taking a slot for each.
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for j := range set {
		wg.Go(func() {
			for run := 1; run <= runs; run++ {
				for i := range cases {
					select {
					case slots <- struct{}{}:
					case <-ctx.Done():
						return
					}
					one(run, i, j)
					<-slots
				}
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return answers, nil
}

// evalCases are the findings to judge, oldest first: the labelled ones that started within since, or those named in
// only. all are every stored candidate, for a live triage's neighbours.
func evalCases(ctx context.Context, st *store.Store, since time.Duration, only string) ([]evalCase, []correlate.Candidate, error) {
	now := clock.Real{}.Now()
	from := time.Unix(0, 0)
	if since > 0 {
		from = now.Add(-since)
	}
	found, err := st.Findings(ctx, from, now.Add(time.Minute), 100000)
	if err != nil {
		return nil, nil, err
	}
	var names []string
	if only != "" {
		names = strings.Split(only, ",")
	}
	want := func(name string, f finding.Finding) bool {
		if names != nil {
			return slices.Contains(names, name) || name == f.Short() && slices.Contains(names, f.ID)
		}
		return f.Feedback != ""
	}
	var cases []evalCase
	// add adds judgement f, made after prev when it isn't the first.
	add := func(name string, f finding.Finding, cs *agent.Case, prev *finding.Finding) error {
		c, err := st.Candidate(ctx, f.ID)
		if errors.Is(err, store.ErrNotFound) || cs == nil || cs.Pack == nil {
			fmt.Fprintf(os.Stderr, "eval: skipping %s: its candidate or evidence isn't stored\n", name)
			return nil
		}
		if err != nil {
			return err
		}
		cand := c.Candidate
		if len(f.Signals) > 0 {
			// The candidate as this judgement saw it, without the signals that joined later.
			cand.Signals = slices.DeleteFunc(slices.Clone(cand.Signals), func(s detect.Signal) bool { return !slices.Contains(f.Signals, s.ID) })
		}
		ec := evalCase{name: name, finding: f, stored: cs, cand: cand}
		if prev != nil && !f.JudgedAt.IsZero() {
			ec.at, ec.again = f.JudgedAt, againAfter(*prev, f, cand)
		}
		cases = append(cases, ec)
		return nil
	}
	for _, f := range found {
		var prev *finding.Finding
		if f.Judgements() > 1 {
			earlier, err := st.Judgements(ctx, f.ID)
			if err != nil {
				return nil, nil, err
			}
			for i, j := range earlier {
				if name := fmt.Sprintf("%s#%d", f.Short(), i+1); want(name, j.Finding) {
					if err := add(name, j.Finding, j.Case, prev); err != nil {
						return nil, nil, err
					}
				}
				prev = &earlier[i].Finding
			}
		}
		if !want(f.Short(), f) {
			continue
		}
		_, cs, err := st.Finding(ctx, f.ID)
		if err != nil {
			return nil, nil, err
		}
		if err := add(f.Short(), f, cs, prev); err != nil {
			return nil, nil, err
		}
	}
	sort.SliceStable(cases, func(i, j int) bool { return cases[i].finding.Start.Before(cases[j].finding.Start) })
	stored, err := st.Candidates(ctx, from.Add(-24*time.Hour), now.Add(time.Minute), 100000)
	if err != nil {
		return nil, nil, err
	}
	all := make([]correlate.Candidate, 0, len(stored))
	for _, c := range stored {
		all = append(all, c.Candidate)
	}
	return cases, all, nil
}

// againAfter is what the live loop's evidence said, when it made judgement f, of prev, the judgement before: when that
// was made, the signals that joined since, and the feedback given on it by then.
func againAfter(prev, f finding.Finding, cand correlate.Candidate) *agent.Again {
	since := prev.JudgedAt
	if since.IsZero() {
		since = prev.Start
	}
	added := f.Added
	if len(added) == 0 {
		for _, id := range finding.SignalIDs(cand) {
			if !slices.Contains(prev.Signals, id) && !slices.Contains(added, id) {
				added = append(added, id)
			}
		}
	}
	a := &agent.Again{Since: since, Added: added}
	if prev.Feedback != "" && !prev.FeedbackAt.IsZero() && prev.FeedbackAt.Before(f.JudgedAt) {
		a.Feedback, a.Note = prev.Feedback, prev.FeedbackNote
	}
	return a
}

// setUpVariants makes each variant's judge. Asking again needs only the model; a live triage, with live set,
// connects to the stack, paced and cached as live says.
func setUpVariants(ctx context.Context, cfg *config.Config, variants []config.EvalVariant, live *replayFlags) ([]evalVariant, *liveStack, error) {
	red, err := redact.ForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	card, err := systemCard(cfg)
	if err != nil {
		return nil, nil, err
	}
	var src *liveStack
	if live != nil {
		if src, err = connectLive(ctx, cfg, *live); err != nil {
			return nil, nil, err
		}
	}
	maxLLM := cfg.Notify.Alertmanager.LLMMaxSeverity
	set := make([]evalVariant, 0, len(variants))
	for _, v := range variants {
		var prompt, promptName string
		if v.Prompt != "" {
			b, err := os.ReadFile(v.Prompt)
			if err != nil {
				return nil, nil, fmt.Errorf("variant %s: %w", v.Name, err)
			}
			prompt, promptName = string(b), "file/"+filepath.Base(v.Prompt)
		}
		ev := evalVariant{EvalVariant: v}
		if src != nil {
			rp, err := newReplayer(cfg, v.LLM, src.eps, src.sources, src.lines, src.split)
			if err != nil {
				return nil, nil, fmt.Errorf("variant %s: %w", v.Name, err)
			}
			if prompt != "" {
				rp.triager.UsePrompt(prompt, promptName)
			}
			ev.judge = func(ctx context.Context, c evalCase, all []correlate.Candidate) (*agent.Case, time.Duration, error) {
				r := rp.triageAt(ctx, c.cand, all, c.at, c.again)
				if r.Error != "" {
					return r.Case, r.Took, errors.New(r.Error)
				}
				return r.Case, r.Took, nil
			}
		} else {
			client, err := llm.New(v.LLM, clock.Real{})
			if err != nil {
				return nil, nil, fmt.Errorf("variant %s: %w", v.Name, err)
			}
			client.Log = component(logging.LLM)
			tr := agent.NewTriager(client, v.LLM, nil, red, card)
			tr.Log = component(logging.Triage)
			if prompt != "" {
				tr.UsePrompt(prompt, promptName)
			}
			ev.judge = func(ctx context.Context, c evalCase, _ []correlate.Candidate) (*agent.Case, time.Duration, error) {
				started := time.Now()
				cs, err := tr.Rejudge(ctx, c.stored, c.cand, maxLLM)
				return cs, time.Since(started), err
			}
		}
		set = append(set, ev)
	}
	return set, src, nil
}

// liveStack is what a live triage reads: the sources, as backtest connects to them.
type liveStack struct {
	eps     *conn.Endpoints
	sources detect.Sources
	lines   detect.LineSource
	split   func(name, label string) (string, bool)
	// metrics and logs are the query layers behind sources, for what their pacing and cache did.
	metrics *query.Metrics
	logs    *query.Logs
}

func connectLive(ctx context.Context, cfg *config.Config, rf replayFlags) (*liveStack, error) {
	eps, err := conn.Build(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w (run `detective check` for details)", err)
	}
	if eps.Prometheus == nil {
		return nil, errors.New("-live needs sources.prometheus, which triage's tools read")
	}
	pc, err := prom.New(eps.Prometheus)
	if err != nil {
		return nil, err
	}
	metrics := query.NewMetrics(pc, 4)
	metrics.Log = component(logging.Query)
	s := &liveStack{eps: eps, sources: detect.Sources{Metrics: metrics}}
	signals, err := detect.Signals(cfg.CustomSignals, cfg.Detect.Disable)
	if err != nil {
		return nil, err
	}
	var logs *query.Logs
	if eps.Loki != nil {
		logs = query.NewLogs(loki.New(eps.Loki))
		logs.Log = component(logging.Query)
		s.sources.Logs, s.lines = logs, logs
		signals = append(signals, detect.ScopeSignals(cfg.Scopes)...)
	}
	if err := rf.apply(eps, metrics, logs, nil); err != nil {
		return nil, err
	}
	s.metrics, s.logs = metrics, logs
	set := detect.NewSettings(cfg.Detect, cfg.Location, detect.ScrapeInterval(ctx, metrics, clock.Real{}.Now()))
	s.split = detect.New(set, s.sources, inventory.NewMapping(cfg.Entities), signals, component(logging.Detect)).Split
	return s, nil
}

// judge asks a variant about one case once.
func judge(ctx context.Context, v evalVariant, c evalCase, all []correlate.Candidate, run int, minSeverity config.Severity) evalAnswer {
	a := evalAnswer{Variant: v.Name, Run: run, Finding: c.name, Label: c.finding.Feedback}
	cs, took, err := v.judge(ctx, c, all)
	a.took, a.Took = took, took.Round(time.Millisecond).String()
	if cs != nil {
		a.ToolCalls, a.Usage, a.Problems = cs.ToolCalls, cs.Usage, cs.Problems
	}
	if err != nil {
		a.Error = err.Error()
		return a
	}
	a.Verdict = cs.Verdict
	a.Notify = finding.New(c.cand, cs).Notifiable(minSeverity)
	return a
}

// labelNames are the feedback labels as the report writes them.
var labelNames = map[string]string{finding.Useful: "useful", finding.Noise: "noise", finding.WrongCause: "wrong cause"}

// writeEval reports how each variant did against the labels, and every case's answers.
func writeEval(w io.Writer, cases []evalCase, set []evalVariant, answers []evalAnswer, runs int, mode string, minSeverity config.Severity) error {
	labels := map[string]int{}
	for _, c := range cases {
		labels[c.finding.Feedback]++
	}
	fmt.Fprintf(w, "Judged %d cases (%d useful, %d noise, %d wrong cause, %d without feedback) from %s, %d %s each.\n",
		len(cases), labels[finding.Useful], labels[finding.Noise], labels[finding.WrongCause], labels[""], mode, runs, plural(runs, "run", "runs"))
	fmt.Fprintln(w, "Useful findings should notify; noise ones shouldn't. A wrong-cause label judged the explanation given then, so a "+
		"wrong-cause case that notifies may have the right one now: those answers are listed at the end, to read.")
	fmt.Fprintln(w, "The useful share: of the answers that would notify, how many are on useful findings, counting wrong-cause ones against it.")

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\nVARIANT\tUSEFUL NOTIFIED\tNOISE NOTIFIED\tWRONG CAUSE NOTIFIED\tUSEFUL SHARE\tUNSTEADY CASES\tFAILED\tTOKENS\tCOST\tMEDIAN TIME")
	unpriced := false
	for _, v := range set {
		var useful, usefulN, noise, noiseN, wrong, wrongN, failed, tokens int
		var usage agent.Usage
		costed := 0
		var took []time.Duration
		notifies := map[string][]bool{}
		for _, a := range answers {
			if a.Variant != v.Name {
				continue
			}
			tokens += a.Usage.PromptTokens + a.Usage.CompletionTokens
			usage.Add(a.Usage)
			if a.Usage.CostFrom != "" {
				costed++
			}
			took = append(took, a.took)
			if a.Error != "" {
				failed++
				continue
			}
			notifies[a.Finding] = append(notifies[a.Finding], a.Notify)
			switch a.Label {
			case finding.Useful:
				useful++
				if a.Notify {
					usefulN++
				}
			case finding.Noise:
				noise++
				if a.Notify {
					noiseN++
				}
			case finding.WrongCause:
				wrong++
				if a.Notify {
					wrongN++
				}
			}
		}
		share := "-"
		if n := usefulN + noiseN + wrongN; n > 0 {
			share = fmt.Sprintf("%.0f%%", 100*float64(usefulN)/float64(n))
		}
		unsteady := "-"
		if runs > 1 {
			n := 0
			for _, ns := range notifies {
				if slices.Contains(ns, true) && slices.Contains(ns, false) {
					n++
				}
			}
			unsteady = fmt.Sprintf("%d of %d", n, len(notifies))
		}
		slices.Sort(took)
		median := "-"
		if len(took) > 0 {
			median = took[len(took)/2].Round(time.Second).String()
		}
		cost := "-"
		if costed > 0 {
			cost = fmt.Sprintf("%s (%s a triage)", formatCost(usage.Cost, usage.Currency), formatCost(usage.Cost/float64(costed), ""))
			if usage.Unpriced > 0 {
				cost += "*"
				unpriced = true
			}
		}
		fmt.Fprintf(tw, "%s\t%d of %d\t%d of %d\t%d of %d\t%s\t%s\t%d\t%s\t%s\t%s\n", v.Name, usefulN, useful, noiseN, noise, wrongN, wrong,
			share, unsteady, failed, formatTokens(tokens), cost, median)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if unpriced {
		fmt.Fprintln(w, "* Some answers have no cost: their model has no price in llm.prices, and the provider reported none.")
	}

	fmt.Fprintln(w, "\nEach case's answers, one per run; ! means it would notify:")
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header := "CASE\tLABEL\tSTORED"
	for _, v := range set {
		header += "\t" + strings.ToUpper(v.Name)
	}
	fmt.Fprintln(tw, header+"\tTITLE")
	for _, c := range cases {
		f := c.finding
		label := labelNames[f.Feedback]
		if label == "" {
			label = "-"
		}
		stored := short(f.Verdict.Verdict, f.Verdict.Severity, f.Notified || f.Notifiable(minSeverity))
		row := fmt.Sprintf("%s\t%s\t%s", c.name, label, stored)
		for _, v := range set {
			var cells []string
			for _, a := range answers {
				if a.Variant != v.Name || a.Finding != c.name {
					continue
				}
				if a.Verdict == nil {
					cells = append(cells, "failed")
					continue
				}
				cells = append(cells, short(a.Verdict.Verdict, a.Verdict.Severity, a.Notify))
			}
			row += "\t" + strings.Join(cells, " ")
		}
		fmt.Fprintln(tw, row+"\t"+clip(f.Verdict.Title, 60))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	return writeWrongCause(w, cases, set, answers)
}

// writeWrongCause lists the answers that would notify on wrong-cause cases, each with its explanation beside the one
// labelled wrong and the person's note, so a person can tell a corrected explanation from the old one again.
func writeWrongCause(w io.Writer, cases []evalCase, set []evalVariant, answers []evalAnswer) error {
	header := false
	for _, c := range cases {
		f := c.finding
		if f.Feedback != finding.WrongCause {
			continue
		}
		var lines []string
		for _, v := range set {
			for _, a := range answers {
				if a.Variant != v.Name || a.Finding != c.name || !a.Notify || a.Verdict == nil {
					continue
				}
				line := fmt.Sprintf("  %s, run %d: %s", v.Name, a.Run, clip(a.Verdict.Title, 120))
				if len(a.Verdict.Causes) > 0 {
					line += " — " + clip(a.Verdict.Causes[0].Text, 200)
				}
				lines = append(lines, line)
			}
		}
		if len(lines) == 0 {
			continue
		}
		if !header {
			fmt.Fprintln(w, "\nWrong-cause cases that would notify: is the explanation right now? Each answer's title and first cause:")
			header = true
		}
		fmt.Fprintf(w, "\n%s, labelled wrong: %s\n", c.name, clip(f.Verdict.Title, 120))
		if f.FeedbackNote != "" {
			fmt.Fprintf(w, "  the note: %s\n", clip(f.FeedbackNote, 200))
		}
		for _, line := range lines {
			fmt.Fprintln(w, line)
		}
	}
	return nil
}

// clip cuts s to at most n characters, marking the cut.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// short writes a verdict for the grid, such as anomaly/warning!, with ! when it would notify.
func short(verdict, severity string, notify bool) string {
	s := verdict + "/" + severity
	if notify {
		s += "!"
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// formatCost writes an LLM cost to the cent, or to two digits under a cent, with its currency when it has one.
func formatCost(v float64, currency string) string {
	s := fmt.Sprintf("%.2f", v)
	if v != 0 && math.Abs(v) < 0.01 {
		s = strconv.FormatFloat(v, 'g', 2, 64)
	}
	if currency != "" {
		s += " " + currency
	}
	return s
}

// costText is what usage cost, for a report's line, or nothing when none of it has a cost.
func costText(u agent.Usage) string {
	if u.CostFrom == "" {
		return ""
	}
	s := ", costing " + formatCost(u.Cost, u.Currency)
	if u.Unpriced > 0 {
		s += fmt.Sprintf(" (%d requests without a cost)", u.Unpriced)
	}
	return s
}

// formatTokens writes a token count briefly, such as 312k.
func formatTokens(n int) string {
	if n >= 10_000 {
		return fmt.Sprintf("%dk", (n+500)/1000)
	}
	return fmt.Sprint(n)
}
