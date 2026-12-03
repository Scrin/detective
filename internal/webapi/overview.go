package webapi

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/store"
)

// Overview is what Detective found over a period, and how well it judged it, for the web UI's Overview: all of it
// from the store.
type Overview struct {
	// From and To are the period: from its start, but not before the day of the first candidate, to now. Days is its
	// length in days, at least one, for averages.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Days float64   `json:"days"`
	// Prompt is the triage prompt version the overview is narrowed to, if any; Prompts are every version the store's
	// findings were judged with, oldest first, to choose from.
	Prompt  string        `json:"prompt,omitempty"`
	Prompts []PromptCount `json:"prompts"`

	Totals   Totals        `json:"totals"`
	Daily    []Day         `json:"daily"`
	Feedback FeedbackStats `json:"feedback"`
	ByPrompt []PromptStats `json:"by_prompt"`
	Noise    NoiseStats    `json:"noise"`
	Triage   TriageStats   `json:"triage"`
	// MetricML is what the learned models added, with metricml on or their signals in the period's candidates.
	MetricML *MetricMLValue `json:"metricml,omitempty"`
	// Spend is what triage cost this month, whatever the period, when any judgement has a cost.
	Spend *Spend `json:"spend,omitempty"`
}

// Spend is what the LLM's judgements cost, in Currency: this calendar month so far, in the configured time zone, and
// the whole month at the last 7 days' rate. Classification's requests aren't in it: a few percent at most.
type Spend struct {
	Currency   string  `json:"currency,omitempty"`
	MonthSoFar float64 `json:"month_so_far"`
	Month      float64 `json:"month"`
	// Unpriced counts the month's judgements whose requests had no cost: no price in llm.prices, and none reported.
	Unpriced int `json:"unpriced"`
}

// MetricMLValue is what the learned models added over the period: the candidates that started in it, by the part
// their signals played (alone, the only signals; led, one of theirs opened it and others joined; joined, they joined
// another detector's), and those without them to compare, each with its findings; and their signals in those
// candidates, with the promoted among them.
type MetricMLValue struct {
	Alone    Involvement `json:"alone"`
	Led      Involvement `json:"led"`
	Joined   Involvement `json:"joined"`
	Without  Involvement `json:"without"`
	Signals  int         `json:"signals"`
	Promoted int         `json:"promoted"`
}

// Involvement counts candidates, their findings, the anomalies and those that would notify among them, and the
// findings' feedback.
type Involvement struct {
	Candidates  int            `json:"candidates"`
	Findings    int            `json:"findings"`
	Anomalies   int            `json:"anomalies"`
	WouldNotify int            `json:"would_notify"`
	Feedback    FeedbackCounts `json:"feedback"`
}

func (v *Involvement) add(f finding.Finding, judged bool, min config.Severity) {
	v.Candidates++
	if !judged {
		return
	}
	v.Findings++
	if f.Verdict.Verdict == "anomaly" {
		v.Anomalies++
	}
	if f.Notifiable(min) {
		v.WouldNotify++
	}
	v.Feedback.add(f.Feedback)
}

// metricmlValue is what the learned models added to cands, the candidates that started in the period.
func metricmlValue(cands []correlate.Candidate, findings map[string]finding.Finding, min config.Severity) *MetricMLValue {
	v := &MetricMLValue{}
	for _, c := range cands {
		f, judged := findings[c.ID]
		switch c.Role(metricml.DetectorName) {
		case correlate.RoleAlone:
			v.Alone.add(f, judged, min)
		case correlate.RoleLed:
			v.Led.add(f, judged, min)
		case correlate.RoleJoined:
			v.Joined.add(f, judged, min)
		default:
			v.Without.add(f, judged, min)
		}
		for _, s := range c.Signals {
			if s.Detector == metricml.DetectorName {
				v.Signals++
				if !s.JoinOnly {
					v.Promoted++
				}
			}
		}
	}
	return v
}

// PromptCount is a triage prompt version and how many findings it judged.
type PromptCount struct {
	Prompt   string `json:"prompt"`
	Findings int    `json:"findings"`
}

// Totals counts the period, from signals to notifications.
type Totals struct {
	// Signals that started in the period, and candidates.
	Signals    int `json:"signals"`
	Candidates int `json:"candidates"`
	// Findings, those the LLM judged (the others are untriaged), anomalies among them, those that would notify (shadow
	// mode and the daily cap aside), and those that did.
	Findings    int `json:"findings"`
	Judged      int `json:"judged"`
	Anomalies   int `json:"anomalies"`
	WouldNotify int `json:"would_notify"`
	Notified    int `json:"notified"`
	// Reviewed findings have feedback. Of those that would notify: reviewed, marked useful, and still to review.
	Reviewed            int `json:"reviewed"`
	WouldNotifyReviewed int `json:"would_notify_reviewed"`
	WouldNotifyUseful   int `json:"would_notify_useful"`
	ToReview            int `json:"to_review"`
}

// Day is one day of the period, in the configured time zone.
type Day struct {
	// Day is YYYY-MM-DD.
	Day string `json:"day"`
	// Verdicts counts findings by verdict: anomaly, expected, and inconclusive, which includes untriaged.
	Verdicts    map[string]int `json:"verdicts"`
	WouldNotify int            `json:"would_notify"`
	Notified    int            `json:"notified"`
	// Signals counts the signals that started, by detector.
	Signals map[string]int `json:"signals"`
	// Candidates that started, and those among them that had happened before at about the same time of day.
	Candidates int `json:"candidates"`
	Recurring  int `json:"recurring"`
	// Tokens the LLM used on the judgements made that day, and what they cost.
	Tokens int     `json:"tokens"`
	Cost   float64 `json:"cost"`
}

// FeedbackCounts counts findings by the feedback people gave; None counts those without.
type FeedbackCounts struct {
	Useful     int `json:"useful"`
	Noise      int `json:"noise"`
	WrongCause int `json:"wrong-cause"`
	None       int `json:"none"`
}

func (c *FeedbackCounts) add(feedback string) {
	switch feedback {
	case finding.Useful:
		c.Useful++
	case finding.Noise:
		c.Noise++
	case finding.WrongCause:
		c.WrongCause++
	default:
		c.None++
	}
}

// FeedbackStats is the feedback on the period's findings: all of them, those that would notify, and by verdict and
// severity, which shows where the model is wrong.
type FeedbackStats struct {
	All         FeedbackCounts            `json:"all"`
	WouldNotify FeedbackCounts            `json:"would_notify"`
	ByVerdict   map[string]FeedbackCounts `json:"by_verdict"`
	BySeverity  map[string]FeedbackCounts `json:"by_severity"`
}

// Spread is a median and a 90th percentile, of Count values.
type Spread struct {
	Median float64 `json:"median"`
	P90    float64 `json:"p90"`
	Count  int     `json:"count"`
}

func spread(vs []float64) Spread {
	if len(vs) == 0 {
		return Spread{}
	}
	s := slices.Sorted(slices.Values(vs))
	// The nearest rank: the value at or above the share asked for.
	at := func(q float64) float64 { return s[max(0, int(math.Ceil(q*float64(len(s))))-1)] }
	return Spread{Median: at(0.5), P90: at(0.9), Count: len(s)}
}

// PromptStats is how one triage prompt version did on the period's findings it judged last.
type PromptStats struct {
	Prompt   string `json:"prompt"`
	Findings int    `json:"findings"`
	// WouldNotify, and a day while the version was the one in use: from its first finding to the next version's.
	WouldNotify       int            `json:"would_notify"`
	WouldNotifyPerDay float64        `json:"would_notify_per_day"`
	Feedback          FeedbackCounts `json:"feedback"`
	// Per triage: tokens, cost, tool calls, and seconds from the candidate opening to its first verdict.
	Tokens        Spread `json:"tokens"`
	Cost          Spread `json:"cost"`
	ToolCalls     Spread `json:"tool_calls"`
	TimeToVerdict Spread `json:"time_to_verdict"`
	// Causes the verifier kept and dropped.
	CausesKept    int `json:"causes_kept"`
	CausesDropped int `json:"causes_dropped"`
}

// NoiseStats is what produces the most candidates, with the feedback their findings got: by signal, by entity, and
// the problems that come back most.
type NoiseStats struct {
	Signals  []Source  `json:"signals"`
	Entities []Source  `json:"entities"`
	Problems []Problem `json:"problems"`
}

// Source is a signal, or an entity, and the period's candidates it took part in.
type Source struct {
	// Name is the signal's name, or the entity's labels as name=value pairs.
	Name string `json:"name"`
	// Entity holds an entity's labels; empty for a signal.
	Entity      map[string]string `json:"entity,omitempty"`
	Candidates  int               `json:"candidates"`
	Findings    int               `json:"findings"`
	WouldNotify int               `json:"would_notify"`
	Feedback    FeedbackCounts    `json:"feedback"`
}

// Problem is the same problem found again and again: the same signal on the same thing, whichever detector found
// it. Fingerprint, Title and ShortID are its latest finding's.
type Problem struct {
	Fingerprint string         `json:"fingerprint"`
	Title       string         `json:"title"`
	ShortID     string         `json:"short_id"`
	Last        time.Time      `json:"last"`
	Findings    int            `json:"findings"`
	WouldNotify int            `json:"would_notify"`
	Feedback    FeedbackCounts `json:"feedback"`
}

// TriageStats is how triage went over the period.
type TriageStats struct {
	// Seconds from a candidate opening to its first verdict; per triage, tokens, cost and tool calls.
	TimeToVerdict Spread `json:"time_to_verdict"`
	Tokens        Spread `json:"tokens"`
	Cost          Spread `json:"cost"`
	ToolCalls     Spread `json:"tool_calls"`
	// Requests to the LLM, tokens and cost, over every triage.
	Requests    int     `json:"requests"`
	TotalTokens int     `json:"total_tokens"`
	TotalCost   float64 `json:"total_cost"`
	// Again counts judgements made again after signals joined a candidate; ToNotify and ToQuiet those that switched
	// whether the finding notifies.
	Again    int `json:"again"`
	ToNotify int `json:"to_notify"`
	ToQuiet  int `json:"to_quiet"`
	// What the verifier did to the model's answers.
	Verifier VerifierStats `json:"verifier"`
}

// VerifierStats counts what the verifier did: causes kept and dropped, citations it added, severities it lowered.
type VerifierStats struct {
	CausesKept      int `json:"causes_kept"`
	CausesDropped   int `json:"causes_dropped"`
	CitationsAdded  int `json:"citations_added"`
	SeverityLowered int `json:"severity_lowered"`
}

// How many sources and problems the overview lists, the most frequent first.
const topSources = 10

// earlierSignals is how far before the period candidates are read, for signals that joined them in it.
const earlierSignals = 7 * 24 * time.Hour

// overviewCache keeps overviews until the store changes, or a minute passes, whichever comes first: the page asks
// again each minute, and reading the period's cases takes a moment.
type overviewCache struct {
	mu      sync.Mutex
	entries map[server.OverviewQuery]cachedOverview
}

type cachedOverview struct {
	version string
	at      time.Time
	o       Overview
}

// Overview returns the overview of q's period, narrowed to its prompt version when it names one.
func (a *API) Overview(ctx context.Context, q server.OverviewQuery) (any, error) {
	version, err := a.Store.Version(ctx)
	if err != nil {
		return nil, err
	}
	now := a.Clock.Now()
	a.overviews.mu.Lock()
	c, ok := a.overviews.entries[q]
	a.overviews.mu.Unlock()
	if ok && c.version == version && now.Sub(c.at) < time.Minute {
		return c.o, nil
	}
	o, err := a.overview(ctx, q, now)
	if err != nil {
		return nil, err
	}
	a.overviews.mu.Lock()
	defer a.overviews.mu.Unlock()
	if a.overviews.entries == nil || len(a.overviews.entries) > 16 {
		a.overviews.entries = map[server.OverviewQuery]cachedOverview{}
	}
	a.overviews.entries[q] = cachedOverview{version: version, at: now, o: o}
	return o, nil
}

func (a *API) overview(ctx context.Context, q server.OverviewQuery, now time.Time) (Overview, error) {
	loc := a.Config.Location
	from := now.Add(-q.Since)
	if q.From != "" {
		day, err := time.ParseInLocation(time.DateOnly, q.From, loc)
		if err != nil {
			return Overview{}, fmt.Errorf("%w: from: want a date such as 2026-11-01", server.ErrInvalid)
		}
		from = day
	}
	// The period starts no earlier than the day of the first candidate: before it there's nothing to count, and
	// empty days would only water the averages down. All time is from then.
	first, ok, err := a.Store.Earliest(ctx)
	if err != nil {
		return Overview{}, err
	}
	switch {
	case ok && (q.Since <= 0 && q.From == "" || from.Before(startOfDay(first, loc))):
		from = startOfDay(first, loc)
	case !ok && q.Since <= 0 && q.From == "":
		from = startOfDay(now, loc)
	}
	to := now.Add(time.Minute)
	cands, err := a.Store.Candidates(ctx, from.Add(-earlierSignals), to, math.MaxInt32)
	if err != nil {
		return Overview{}, err
	}
	judged, err := a.Store.JudgedBetween(ctx, from, to)
	if err != nil {
		return Overview{}, err
	}
	all, err := a.Store.Findings(ctx, time.Time{}, to, math.MaxInt32)
	if err != nil {
		return Overview{}, err
	}
	// The month's spend whatever the period: the judgements since the month began, and of the last 7 days, read
	// again when the period starts later; a day earlier, for findings judged the day after they started.
	spendFrom := startOfMonth(now, loc)
	if week := now.Add(-spendRate); week.Before(spendFrom) {
		spendFrom = week
	}
	spendFrom = spendFrom.Add(-24 * time.Hour)
	spent := judged
	if spendFrom.Before(from) {
		if spent, err = a.Store.JudgedBetween(ctx, spendFrom, to); err != nil {
			return Overview{}, err
		}
	}
	in := overviewInput{
		from: from, now: now, loc: loc, prompt: q.Prompt, min: a.Config.Notify.Alertmanager.MinSeverity,
		metricml: a.Config.MetricML.Enabled, judged: judged, all: all, spent: spent,
	}
	if a.Config.LLM != nil {
		in.currency = a.Config.LLM.Currency
	}
	for _, c := range cands {
		in.candidates = append(in.candidates, c.Candidate)
	}
	return in.compute(), nil
}

// overviewInput is what an overview is computed from: the candidates from before the period on, the period's
// findings with their earlier judgements, and every finding, for the prompt versions.
type overviewInput struct {
	from, now time.Time
	loc       *time.Location
	prompt    string
	min       config.Severity
	// metricml is whether the learned models are on, so the overview says what they added even when it's nothing.
	metricml   bool
	candidates []correlate.Candidate
	judged     []store.Judged
	all        []finding.Finding
	// spent are the judgements the month's spend is counted from, in currency.
	spent    []store.Judged
	currency string
}

// compute is the overview, as a pure function of its input.
func (in overviewInput) compute() Overview {
	o := Overview{
		From: in.from, To: in.now, Days: max(1, in.now.Sub(in.from).Hours()/24), Prompt: in.prompt,
		Prompts: prompts(in.all),
		Feedback: FeedbackStats{
			ByVerdict:  map[string]FeedbackCounts{},
			BySeverity: map[string]FeedbackCounts{},
		},
		ByPrompt: []PromptStats{},
		Noise:    NoiseStats{Signals: []Source{}, Entities: []Source{}, Problems: []Problem{}},
	}
	for d := startOfDay(in.from, in.loc); !d.After(in.now); d = d.AddDate(0, 0, 1) {
		o.Daily = append(o.Daily, Day{Day: dayOf(d, in.loc), Verdicts: map[string]int{"anomaly": 0, "expected": 0, "inconclusive": 0}, Signals: map[string]int{}})
	}
	days := map[string]*Day{}
	for i := range o.Daily {
		days[o.Daily[i].Day] = &o.Daily[i]
	}
	inPeriod := func(t time.Time) bool { return !t.Before(in.from) && !t.After(in.now) }

	// The findings as they stand, by candidate, and each one's judgements, oldest first, the current last.
	findings := map[string]finding.Finding{}
	history := map[string][]store.Judged{}
	for _, j := range in.judged {
		if in.prompt != "" && j.Seq == 0 && j.Prompt != in.prompt {
			continue
		}
		history[j.ID] = append(history[j.ID], j)
		if j.Seq == 0 {
			findings[j.ID] = j.Finding
		}
	}
	for id := range history {
		if _, ok := findings[id]; !ok {
			delete(history, id) // an earlier judgement of a finding the prompt filter left out
		}
	}

	// Candidates and signals. With a prompt version chosen, only the candidates it judged count.
	byCandidate := map[string]correlate.Candidate{}
	var started []correlate.Candidate
	for _, c := range in.candidates {
		if _, judged := findings[c.ID]; in.prompt != "" && !judged {
			continue
		}
		byCandidate[c.ID] = c
		for _, s := range c.Signals {
			if inPeriod(s.Start) {
				o.Totals.Signals++
				if d := days[dayOf(s.Start, in.loc)]; d != nil {
					d.Signals[s.Detector]++
				}
			}
		}
		if !inPeriod(c.Start) {
			continue
		}
		o.Totals.Candidates++
		if d := days[dayOf(c.Start, in.loc)]; d != nil {
			d.Candidates++
			if len(c.Recurrence) > 0 {
				d.Recurring++
			}
		}
		started = append(started, c)
	}
	signals, entities := sources(started, findings, in.min)
	o.Noise.Signals, o.Noise.Entities = top(signals, topSources), top(entities, topSources)
	if v := metricmlValue(started, findings, in.min); in.metricml || v.Signals > 0 {
		o.MetricML = v
	}
	// A candidate folded into another is gone from the store, but its finding stays: count it, so the funnel's
	// candidates are never fewer than its findings.
	for id, f := range findings {
		if _, ok := byCandidate[id]; !ok && inPeriod(f.Start) {
			o.Totals.Candidates++
			if d := days[dayOf(f.Start, in.loc)]; d != nil {
				d.Candidates++
			}
		}
	}

	// Findings: totals, days, feedback, and the recurring problems.
	problems := map[string]*Problem{}
	for _, f := range findings {
		notifies := f.Notifiable(in.min)
		o.Totals.Findings++
		group := verdictGroup(f)
		if f.Verdict.Verdict != finding.VerdictUntriaged {
			o.Totals.Judged++
		}
		if f.Verdict.Verdict == "anomaly" {
			o.Totals.Anomalies++
		}
		if d := days[dayOf(f.Start, in.loc)]; d != nil {
			d.Verdicts[group]++
			if notifies {
				d.WouldNotify++
			}
			if f.Notified {
				d.Notified++
			}
		}
		if f.Notified {
			o.Totals.Notified++
		}
		if f.Feedback != "" {
			o.Totals.Reviewed++
		}
		o.Feedback.All.add(f.Feedback)
		addTo(o.Feedback.ByVerdict, group, f.Feedback)
		addTo(o.Feedback.BySeverity, f.Verdict.Severity, f.Feedback)
		if notifies {
			o.Totals.WouldNotify++
			o.Feedback.WouldNotify.add(f.Feedback)
			switch f.Feedback {
			case "":
				o.Totals.ToReview++
			case finding.Useful:
				o.Totals.WouldNotifyUseful++
				o.Totals.WouldNotifyReviewed++
			default:
				o.Totals.WouldNotifyReviewed++
			}
		}
		// The same problem, whichever detector found it: the related fingerprints share their smallest.
		key := slices.Min(correlate.Related(f.Fingerprint))
		p := problems[key]
		if p == nil {
			p = &Problem{}
			problems[key] = p
		}
		p.Findings++
		p.Feedback.add(f.Feedback)
		if notifies {
			p.WouldNotify++
		}
		if f.Start.After(p.Last) || p.ShortID == "" {
			p.Fingerprint, p.Title, p.ShortID, p.Last = f.Fingerprint, f.Verdict.Title, f.Short(), f.Start
		}
	}
	for _, p := range problems {
		if p.Findings > 1 {
			o.Noise.Problems = append(o.Noise.Problems, *p)
		}
	}
	slices.SortFunc(o.Noise.Problems, func(a, b Problem) int {
		return cmp.Or(b.Findings-a.Findings, b.Last.Compare(a.Last), strings.Compare(a.Fingerprint, b.Fingerprint))
	})
	o.Noise.Problems = o.Noise.Problems[:min(len(o.Noise.Problems), topSources)]

	// Triage: every judgement, the earlier ones too.
	var toVerdict, tokens, costs, tools []float64
	byPrompt := map[string]*promptAcc{}
	for id, h := range history {
		f := findings[id]
		first := h[0]
		var since float64 = -1
		if !first.JudgedAt.IsZero() {
			since = first.JudgedAt.Sub(f.Start).Seconds()
			toVerdict = append(toVerdict, since)
		}
		acc := byPrompt[f.Prompt]
		if acc == nil {
			acc = &promptAcc{stats: PromptStats{Prompt: f.Prompt}}
			byPrompt[f.Prompt] = acc
		}
		acc.stats.Findings++
		acc.stats.Feedback.add(f.Feedback)
		if f.Notifiable(in.min) {
			acc.stats.WouldNotify++
		}
		if since >= 0 {
			acc.toVerdict = append(acc.toVerdict, since)
		}
		if acc.first.IsZero() || f.Start.Before(acc.first) {
			acc.first = f.Start
		}
		for i, j := range h {
			if j.Verdict.Verdict == finding.VerdictUntriaged && j.Prompt == "" {
				continue // made without the LLM
			}
			used, cost := j.Case.Usage.PromptTokens+j.Case.Usage.CompletionTokens, j.Case.Usage.Cost
			tokens = append(tokens, float64(used))
			if j.Case.Usage.CostFrom != "" {
				costs = append(costs, cost)
			}
			tools = append(tools, float64(j.Case.ToolCalls))
			o.Triage.Requests += j.Case.Usage.Requests
			o.Triage.TotalTokens += used
			o.Triage.TotalCost += cost
			at := j.JudgedAt
			if at.IsZero() {
				at = j.Start
			}
			if d := days[dayOf(at, in.loc)]; d != nil {
				d.Tokens += used
				d.Cost += cost
			}
			v := verifierStats(j.Case)
			o.Triage.Verifier.CausesKept += v.CausesKept
			o.Triage.Verifier.CausesDropped += v.CausesDropped
			o.Triage.Verifier.CitationsAdded += v.CitationsAdded
			o.Triage.Verifier.SeverityLowered += v.SeverityLowered
			if j.Seq == 0 {
				acc.tokens = append(acc.tokens, float64(used))
				if j.Case.Usage.CostFrom != "" {
					acc.costs = append(acc.costs, cost)
				}
				acc.tools = append(acc.tools, float64(j.Case.ToolCalls))
				acc.stats.CausesKept += v.CausesKept
				acc.stats.CausesDropped += v.CausesDropped
			}
			if i > 0 {
				o.Triage.Again++
				was, is := h[i-1].Notifiable(in.min), j.Notifiable(in.min)
				switch {
				case !was && is:
					o.Triage.ToNotify++
				case was && !is:
					o.Triage.ToQuiet++
				}
			}
		}
	}
	o.Triage.TimeToVerdict, o.Triage.Tokens, o.Triage.Cost, o.Triage.ToolCalls = spread(toVerdict), spread(tokens), spread(costs), spread(tools)
	o.Spend = spendOf(in.spent, in.now, in.loc, in.currency)

	// Each prompt version's rate is over the time it was in use: from its first finding to the next version's.
	accs := slices.Collect(maps.Values(byPrompt))
	slices.SortFunc(accs, func(a, b *promptAcc) int {
		return cmp.Or(a.first.Compare(b.first), comparePrompts(a.stats.Prompt, b.stats.Prompt))
	})
	for i, acc := range accs {
		if acc.stats.Prompt == "" {
			continue // findings made without the LLM
		}
		end := in.now
		for _, next := range accs[i+1:] {
			if next.stats.Prompt != "" {
				end = next.first
				break
			}
		}
		acc.stats.WouldNotifyPerDay = float64(acc.stats.WouldNotify) / max(1, end.Sub(acc.first).Hours()/24)
		acc.stats.Tokens, acc.stats.Cost, acc.stats.ToolCalls, acc.stats.TimeToVerdict = spread(acc.tokens), spread(acc.costs), spread(acc.tools),
			spread(acc.toVerdict)
		o.ByPrompt = append(o.ByPrompt, acc.stats)
	}
	return o
}

type promptAcc struct {
	stats                           PromptStats
	first                           time.Time
	tokens, costs, tools, toVerdict []float64
}

// spendRate is how far back the month's projection takes its daily rate from.
const spendRate = 7 * 24 * time.Hour

// spendOf is what judgements cost this month in loc, up to now, and the month at the last spendRate's daily rate,
// over the span since the first judgement with a cost when that's shorter, and a day at least; nil when none has a
// cost.
func spendOf(judged []store.Judged, now time.Time, loc *time.Location, currency string) *Spend {
	month, next := startOfMonth(now, loc), startOfMonth(now, loc).AddDate(0, 1, 0)
	s := &Spend{Currency: currency}
	var recent float64
	first, costed := now, false
	for _, j := range judged {
		if j.Verdict.Verdict == finding.VerdictUntriaged && j.Prompt == "" {
			continue // made without the LLM
		}
		at := j.JudgedAt
		if at.IsZero() {
			at = j.Start
		}
		u := j.Case.Usage
		if u.CostFrom != "" {
			costed = true
			if at.Before(first) {
				first = at
			}
			if !at.Before(now.Add(-spendRate)) {
				recent += u.Cost
			}
		}
		if at.Before(month) || at.After(now) {
			continue
		}
		s.MonthSoFar += u.Cost
		if u.Unpriced > 0 {
			s.Unpriced++
		}
	}
	if !costed {
		return nil
	}
	days := min(max(now.Sub(first).Hours()/24, 1), spendRate.Hours()/24)
	s.Month = s.MonthSoFar + recent/days*next.Sub(now).Hours()/24
	return s
}

// startOfMonth is the start of t's month in loc.
func startOfMonth(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc)
}

// verifierStats reads what the verifier did from its notes on a case.
func verifierStats(cs store.CaseSummary) VerifierStats {
	v := VerifierStats{CausesKept: cs.Kept}
	for _, p := range cs.Problems {
		switch {
		case droppedRE(p):
			v.CausesDropped++
		case strings.HasSuffix(p, "which it didn't cite; added"):
			v.CitationsAdded++
		case strings.HasPrefix(p, "severity ") && strings.Contains(p, " lowered to "):
			v.SeverityLowered++
		}
	}
	return v
}

// droppedRE matches the verifier's note on a cause it dropped: "cause N dropped: why".
func droppedRE(p string) bool {
	rest, ok := strings.CutPrefix(p, "cause ")
	if !ok {
		return false
	}
	n, rest, ok := strings.Cut(rest, " ")
	_, err := strconv.Atoi(n)
	return ok && err == nil && strings.HasPrefix(rest, "dropped: ")
}

// verdictGroup is a finding's verdict for the charts: untriaged has no verdict, so it goes with inconclusive.
func verdictGroup(f finding.Finding) string {
	if v := f.Verdict.Verdict; v == "anomaly" || v == "expected" {
		return v
	}
	return "inconclusive"
}

func addTo(m map[string]FeedbackCounts, key, feedback string) {
	c := m[key]
	c.add(feedback)
	m[key] = c
}

// sources counts the candidates each signal took part in, and those of each main entity, with their findings'
// feedback.
func sources(cands []correlate.Candidate, findings map[string]finding.Finding, min config.Severity) (signals, entities map[string]*Source) {
	signals, entities = map[string]*Source{}, map[string]*Source{}
	for _, c := range cands {
		f, judged := findings[c.ID]
		count := func(src *Source) {
			src.Candidates++
			if judged {
				src.Findings++
				src.Feedback.add(f.Feedback)
				if f.Notifiable(min) {
					src.WouldNotify++
				}
			}
		}
		names := map[string]bool{}
		for _, s := range c.Signals {
			if names[s.Name] {
				continue
			}
			names[s.Name] = true
			if signals[s.Name] == nil {
				signals[s.Name] = &Source{Name: s.Name}
			}
			count(signals[s.Name])
		}
		if len(c.Signals) > 0 {
			ent := c.Primary().Entity
			key := ent.String()
			if entities[key] == nil {
				entities[key] = &Source{Name: strings.Join(pairs(ent.Labels()), " "), Entity: ent.Labels()}
			}
			count(entities[key])
		}
	}
	return signals, entities
}

// top returns the sources with the most candidates, at most n of them; all of them when n is 0.
func top(m map[string]*Source, n int) []Source {
	out := make([]Source, 0, len(m))
	for _, s := range m {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b Source) int { return cmp.Or(b.Candidates-a.Candidates, strings.Compare(a.Name, b.Name)) })
	if n > 0 {
		out = out[:min(len(out), n)]
	}
	return out
}

// prompts lists the prompt versions findings were judged with, oldest version first, with how many each judged.
func prompts(all []finding.Finding) []PromptCount {
	counts := map[string]int{}
	for _, f := range all {
		if f.Prompt != "" {
			counts[f.Prompt]++
		}
	}
	out := make([]PromptCount, 0, len(counts))
	for p, n := range counts {
		out = append(out, PromptCount{Prompt: p, Findings: n})
	}
	slices.SortFunc(out, func(a, b PromptCount) int { return comparePrompts(a.Prompt, b.Prompt) })
	return out
}

// comparePrompts orders prompt versions such as triage/9 and triage/10 by their number.
func comparePrompts(a, b string) int {
	an, ai, _ := strings.Cut(a, "/")
	bn, bi, _ := strings.Cut(b, "/")
	x, errA := strconv.Atoi(ai)
	y, errB := strconv.Atoi(bi)
	if an != bn || errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	return cmp.Compare(x, y)
}

func pairs(labels map[string]string) []string {
	out := make([]string, 0, len(labels))
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		out = append(out, k+"="+labels[k])
	}
	return out
}

// dayOf is t's calendar day in loc, as YYYY-MM-DD.
func dayOf(t time.Time, loc *time.Location) string { return t.In(loc).Format(time.DateOnly) }

// startOfDay is midnight in loc on t's day there.
func startOfDay(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}
