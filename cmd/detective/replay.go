package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/tracing"
)

// replaySettle is when a replayed candidate is triaged: as long after it opened as the live loop waits.
const replaySettle = 3 * time.Minute

// replayFinding is a replayed candidate's finding and whether it would have been notified.
type replayFinding struct {
	finding.Finding
	Notify bool `json:"notify"`
}

// replayed is one candidate triaged in a backtest.
type replayed struct {
	Candidate string         `json:"candidate"`
	At        time.Time      `json:"at"`
	Finding   *replayFinding `json:"finding,omitempty"`
	Case      *agent.Case    `json:"case"`
	Took      time.Duration  `json:"took"`
	Error     string         `json:"error,omitempty"`
}

// replayTriage triages up to n of the backtest's candidates as each looked when the live loop would have triaged it.
// when, if set, gives a candidate's judgement time and the again item, as for one judged again after alerts joined it;
// a zero time is the first triage's. Up to parallel are triaged at once; they're returned in the candidates' order.
func replayTriage(ctx context.Context, cfg *config.Config, eps *conn.Endpoints, sources detect.Sources, lines detect.LineSource,
	engine *detect.Engine, cands []correlate.Candidate, n, parallel int, progress io.Writer,
	when func(correlate.Candidate) (time.Time, *agent.Again),
) ([]replayed, error) {
	if cfg.LLM == nil {
		return nil, fmt.Errorf("-triage needs an llm section in the config")
	}
	picked := pick(cands, n)
	rps, err := newReplayers(cfg, cfg.LLM, eps, sources, lines, engine, min(parallel, len(picked)))
	if err != nil {
		return nil, err
	}
	free := make(chan *replayer, len(rps)) // a replayer replays one candidate's time at a time
	for _, rp := range rps {
		free <- rp
	}
	out := make([]replayed, len(picked))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex // of done and progress
		done int
	)
	for i, c := range picked {
		rp := <-free
		wg.Go(func() {
			defer func() { free <- rp }()
			var r replayed
			if when != nil {
				at, again := when(c)
				r = rp.triageAt(ctx, c, cands, at, again)
			} else {
				r = rp.triage(ctx, c, cands)
			}
			out[i] = r
			verdict := r.Error
			if r.Finding != nil {
				verdict = r.Finding.Verdict.Verdict + " " + r.Finding.Verdict.Severity + ": " + r.Finding.Verdict.Title
			}
			calls := 0
			if r.Case != nil {
				calls = r.Case.ToolCalls
			}
			mu.Lock()
			defer mu.Unlock()
			done++
			fmt.Fprintf(progress, "  triaged %d of %d (%s, %d tool calls): %s\n", done, len(picked), r.Took.Round(time.Second), calls, verdict)
		})
	}
	wg.Wait()
	return out, nil
}

// afterAlerts is when the live loop would have made the judgement that saw all of c's alerts, which is where their
// enrichment comes from: its first triage when they were in it by then; otherwise the settle after the last of them
// started, judged again with the signals that joined since the first triage.
func afterAlerts(c correlate.Candidate) (time.Time, *agent.Again) {
	first := c.Start.Add(replaySettle)
	if !c.End.IsZero() && c.End.Before(first) {
		first = c.End
	}
	var last time.Time
	for _, s := range c.Signals {
		if s.Detector == alerts.DetectorName && s.Start.After(last) {
			last = s.Start
		}
	}
	at := last.Add(replaySettle)
	if !c.End.IsZero() && c.End.Before(at) {
		at = c.End
	}
	if !at.After(first) || last.Before(first) {
		return time.Time{}, nil
	}
	again := &agent.Again{Since: first}
	for _, s := range c.Signals {
		if s.Start.After(first) && !s.Start.After(at) {
			again.Added = append(again.Added, s.ID)
		}
	}
	return at, again
}

// replayer triages candidates of the past as each looked when the live loop would have triaged it: only the signals
// and changes known by then, evidence gathered as of then, and tools that see nothing later. Alerts are left out,
// because those Alertmanager has now aren't those it had then. It replays one time at a time.
type replayer struct {
	cfg     *config.Config
	triager *agent.Triager
	builder *agent.Builder
	// at is the time being replayed, which the tools take as now.
	at   time.Time
	self *selfLoads
}

// selfLoads rebuilds Detective's own load as the live loop knew it, for the self item, from the metrics it exports
// about itself in the metrics store. The replayers of a model share it.
type selfLoads struct {
	from detect.Source
	mu   sync.Mutex
	// window is the metrics' rate window, found at the first replay, and views the loads rebuilt so far.
	window time.Duration
	views  map[int64]agent.SelfLoad
	warned bool
}

// newReplayers sets up n replayers with the model in llmCfg, to replay n times at once. They share its client, so
// its requests_per_minute holds for them together.
func newReplayers(cfg *config.Config, llmCfg *config.LLM, eps *conn.Endpoints, sources detect.Sources, lines detect.LineSource,
	engine *detect.Engine, n int,
) ([]*replayer, error) {
	client, err := llm.New(llmCfg, clock.Real{})
	if err != nil {
		return nil, err
	}
	client.Log = component(logging.LLM)
	red, err := redact.ForConfig(cfg)
	if err != nil {
		return nil, err
	}
	card, err := systemCard(cfg)
	if err != nil {
		return nil, err
	}
	var (
		traces *tempo.Client
		spans  *query.Traces
	)
	if eps.Tempo != nil {
		traces = tempo.New(eps.Tempo)
		spans = query.NewTraces(traces)
		spans.Log = component(logging.Query)
	}
	self := &selfLoads{from: sources.Metrics, views: map[int64]agent.SelfLoad{}}
	rps := make([]*replayer, n)
	for i := range rps {
		r := &replayer{cfg: cfg, self: self}
		tools := &agent.Tools{Sources: sources, Lines: lines, Scopes: cfg.Scopes, Now: func() time.Time { return r.at }, Location: cfg.Location, Redact: red}
		r.builder = &agent.Builder{
			Sources: sources, Redact: red, Location: cfg.Location, Log: component(logging.Triage), Lines: lines, Scopes: cfg.Scopes,
			SelfBackends: agent.SelfBackends(cfg),
		}
		if engine != nil {
			r.builder.Split, r.builder.Boots = engine.Split, engine.Boots
		}
		if traces != nil {
			tools.Tempo, r.builder.Traces, r.builder.Spans = traces, traces, spans
		}
		r.triager = agent.NewTriager(client, llmCfg, tools, red, card)
		r.triager.Log = component(logging.Triage)
		rps[i] = r
	}
	return rps, nil
}

// triage triages c as it looked when the live loop would have triaged it first. Of all, those open then are its
// neighbours.
func (rp *replayer) triage(ctx context.Context, c correlate.Candidate, all []correlate.Candidate) replayed {
	return rp.triageAt(ctx, c, all, time.Time{}, nil)
}

// triageAt triages c as it looked at `at`: a judgement made later than the first triage, after signals joined it,
// with again saying what the live loop's evidence said of the judgement before. A zero at is the first triage's time.
func (rp *replayer) triageAt(ctx context.Context, c correlate.Candidate, all []correlate.Candidate, at time.Time, again *agent.Again) replayed {
	if at.IsZero() {
		at = c.Start.Add(replaySettle)
		if !c.End.IsZero() && c.End.Before(at) {
			at = c.End
		}
	}
	rp.at = at
	c = asOf(c, at)
	var others []correlate.Candidate
	for _, o := range all {
		if o.ID != c.ID && !o.Start.After(at) && (o.End.IsZero() || o.End.After(at)) {
			others = append(others, asOf(o, at))
		}
	}
	started := time.Now()
	tctx, span := rp.triager.StartTriage(ctx, c)
	rp.builder.Self = rp.self.at(tctx, at)
	var pack *agent.Pack
	if again != nil {
		pack = rp.builder.BuildAgain(tctx, c, others, at, *again)
	} else {
		pack = rp.builder.Build(tctx, c, others, at)
	}
	cs, err := rp.triager.Triage(tctx, c, pack, rp.cfg.Notify.Alertmanager.LLMMaxSeverity)
	agent.EndTriage(span, cs, err)
	r := replayed{Candidate: c.ID, At: at, Case: cs, Took: time.Since(started)}
	if err != nil {
		r.Error = err.Error()
		return r
	}
	f := finding.New(c, cs)
	f.TraceID = tracing.TraceID(tctx)
	r.Finding = &replayFinding{Finding: f, Notify: f.Notifiable(rp.cfg.Notify.Alertmanager.MinSeverity)}
	return r
}

// at is Detective's own load as the live loop knew it at `at`, rebuilt from the metrics it exports about itself,
// for the self item; nil, so no item, when the metrics store has none. A live triage knows only its own process, and
// so does this: the Detective process running at `at`.
func (sl *selfLoads) at(ctx context.Context, at time.Time) agent.SelfLoad {
	if sl.from == nil {
		return nil
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if v, ok := sl.views[at.Unix()]; ok {
		return v
	}
	if sl.window == 0 {
		sl.window = max(2*time.Minute, 2*detect.ScrapeInterval(ctx, sl.from, at))
	}
	var self agent.SelfLoad
	v, ok, err := query.LoadFromMetrics(ctx, sl.from, at.Add(-agent.SelfSpan), at, sl.window)
	switch {
	case err != nil:
		component(logging.Triage).WarnContext(ctx, "own load unread", "at", at.UTC(), "err", err,
			"hint", "this replay has no evidence of Detective's own load")
		return nil // not kept: the next replay of this time tries again
	case !ok && !sl.warned:
		sl.warned = true
		component(logging.Triage).WarnContext(ctx, "own load unknown", "at", at.UTC(),
			"reason", "the metrics store has no metrics of Detective's own by then",
			"hint", "scrape Detective's /metrics into the metrics store, so replays get the evidence of its own load that live triage has")
	case ok:
		self = v
	}
	sl.views[at.Unix()] = self
	return self
}

// systemCard is the configured system card's text, if there is one.
func systemCard(cfg *config.Config) (string, error) {
	if cfg.SystemCard == "" {
		return "", nil
	}
	b, err := os.ReadFile(cfg.SystemCard)
	if err != nil {
		return "", fmt.Errorf("system_card: %w", err)
	}
	return string(b), nil
}

// pick chooses up to n candidates spread evenly over the list, which is in time order.
func pick(cands []correlate.Candidate, n int) []correlate.Candidate {
	if n >= len(cands) {
		return cands
	}
	out := make([]correlate.Candidate, 0, n)
	for i := range n {
		out = append(out, cands[i*len(cands)/n])
	}
	return out
}

// asOf returns c as it looked at t: the signals that had started, open if they hadn't ended, and the changes
// before t.
func asOf(c correlate.Candidate, t time.Time) correlate.Candidate {
	out := c
	out.Signals = nil
	for _, s := range c.Signals {
		if s.Start.After(t) {
			continue
		}
		if s.End.After(t) {
			s.End = time.Time{}
		}
		out.Signals = append(out.Signals, s)
	}
	if len(out.Signals) == 0 {
		out.Signals = c.Signals[:1]
	}
	out.Changes = slices.DeleteFunc(slices.Clone(c.Changes), func(ch detect.Change) bool { return ch.At.After(t) })
	if c.End.After(t) {
		out.End = time.Time{}
	}
	p := out.Primary()
	out.Title = p.Summary
	if n := len(out.Signals) - 1; n > 0 {
		out.Title += fmt.Sprintf(" (+%d related)", n)
	}
	return out
}

// writeReplay reports what triage made of the candidates.
func writeReplay(w io.Writer, rs []replayed, loc *time.Location) error {
	verdicts := map[string]int{}
	notify, failed, calls := 0, 0, 0
	var usage agent.Usage
	var took []time.Duration
	for _, r := range rs {
		if r.Case != nil {
			calls += r.Case.ToolCalls
			usage.Add(r.Case.Usage)
		}
		took = append(took, r.Took)
		if r.Finding == nil {
			failed++
			continue
		}
		verdicts[r.Finding.Verdict.Verdict+" "+r.Finding.Verdict.Severity]++
		if r.Finding.Notify {
			notify++
		}
	}
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	fmt.Fprintf(w, "\nTriage of %d candidates (%d failed):\n", len(rs), failed)
	keys := make([]string, 0, len(verdicts))
	for k := range verdicts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "  %-22s %d\n", k, verdicts[k])
	}
	if len(rs) > 0 {
		fmt.Fprintf(w, "  would notify          %d of %d (%.0f%%)\n", notify, len(rs), 100*float64(notify)/float64(len(rs)))
		fmt.Fprintf(w, "  cost                  %d requests, %d tool calls, %d prompt and %d completion tokens%s; median %s a candidate\n",
			usage.Requests, calls, usage.PromptTokens, usage.CompletionTokens, costText(usage), took[len(took)/2].Round(time.Second))
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\n  STARTED\tVERDICT\tSEVERITY\tCONF\tNOTIFY\tTITLE AND FIRST CAUSE")
	for _, r := range rs {
		if r.Finding == nil {
			fmt.Fprintf(tw, "  %s\tfailed\t\t\t\t%s\n", r.At.In(loc).Format("01-02 15:04"), r.Error)
			continue
		}
		v := r.Finding.Verdict
		line := v.Title
		if len(v.Causes) > 0 {
			line += " — " + v.Causes[0].Text
		}
		mark := ""
		if r.Finding.Notify {
			mark = "yes"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", r.Finding.Start.In(loc).Format("01-02 15:04"), v.Verdict, v.Severity, v.Confidence, mark,
			strings.ReplaceAll(line, "\n", " "))
		for _, n := range v.Alerts {
			fmt.Fprintf(tw, "  \t\t\t\t\t↳ %s: %s\n", n.Alert, strings.ReplaceAll(n.Text, "\n", " "))
		}
	}
	return tw.Flush()
}
