package agent

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.opentelemetry.io/otel/attribute"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/promql"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/stats"
	"github.com/Scrin/detective/internal/traces"
	"github.com/Scrin/detective/internal/tracing"
)

// Evidence is one item of a pack. Causes cite it by ID.
type Evidence struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Text  string `json:"text"`
	// Untrusted means outsiders may control the text, such as request lines in an access log.
	Untrusted bool `json:"untrusted,omitempty"`
}

// Pack is what the model gets to judge a candidate: evidence that code gathered and redacted.
type Pack struct {
	Candidate string     `json:"candidate"`
	Items     []Evidence `json:"items"`
}

// Add appends an item, redacted, and returns its ID.
func (p *Pack) Add(r *redact.Redactor, kind, title, text string, untrusted bool) string {
	id := fmt.Sprintf("E%d", len(p.Items)+1)
	p.Items = append(p.Items, Evidence{ID: id, Kind: kind, Title: r.String(title), Text: r.String(text), Untrusted: untrusted})
	return id
}

// Item returns the item with id.
func (p *Pack) Item(id string) (Evidence, bool) {
	i := slices.IndexFunc(p.Items, func(e Evidence) bool { return e.ID == id })
	if i < 0 {
		return Evidence{}, false
	}
	return p.Items[i], true
}

// String renders the pack for the model.
func (p *Pack) String() string {
	var b strings.Builder
	for _, e := range p.Items {
		fmt.Fprintf(&b, "%s [%s] %s\n%s\n\n", e.ID, e.Kind, e.Title, strings.TrimSpace(e.Text))
	}
	return b.String()
}

// Past is an earlier finding for the same problem, with the detector that found it, and the feedback and note a person
// gave it.
type Past struct {
	Start    time.Time
	Detector string
	Verdict  string
	Severity string
	Title    string
	Feedback string
	Note     string
}

// PastFindings returns earlier findings for the same problem as a candidate, newest first: the latest `judged` of those
// a person gave feedback on, however old, and the latest `others` of the rest. The candidate's own isn't one of them:
// when it's judged again, its earlier verdict would read as another finding that says the same (see Again).
type PastFindings func(ctx context.Context, c correlate.Candidate, judged, others int) ([]Past, error)

const (
	// maxPastJudged and maxPastOthers cap the earlier findings shown, with a person's feedback and without.
	maxPastJudged = 3
	maxPastOthers = 5
)

// Builder gathers evidence packs.
type Builder struct {
	Sources       detect.Sources
	Alertmanagers []*alertmanager.Client
	Past          PastFindings
	Redact        *redact.Redactor
	Location      *time.Location
	// Log, when set, gets evidence that couldn't be gathered at DEBUG.
	Log *slog.Logger
	// Self, when set, is Detective's record of its own requests, shown when they were out of the ordinary around a
	// candidate. SelfBackends describes each backend it names, such as "the metrics store at metrics.example.com".
	Self         SelfLoad
	SelfBackends map[string]string
	// Missing, when set, is told about each evidence item the builder wanted and couldn't get: series, context,
	// fields, breakdown, counts, operations, trace, restarts, alerts, silences or past.
	Missing func(item string)
	// KnownNoise, when set, says why a suppression rule matches a signal, if one does: the pack marks the signal as
	// known noise, so a candidate it's part of weighs it accordingly.
	KnownNoise func(s detect.Signal) (reason string, ok bool)
	// Split, when set, rebuilds a metric signal's query with one more label to group by, for the breakdown of what
	// its total is made of. detect.Engine.Split is the real one.
	Split func(name, label string) (string, bool)
	// Boots, when set, returns the queries for when hosts started, for the hosts that booted together.
	// detect.Engine.Boots is the real one.
	Boots func() []detect.Boots
	// Lines and Scopes, when set, read a log signal's lines for its context and fields, through the scopes only.
	Lines  detect.LineSource
	Scopes []config.Scope
	// Traces, when set, reads a trace signal's example trace.
	Traces TraceReader
	// Spans, when set, counts the failed spans behind a signal over span metrics by what they were.
	Spans SpanCounter
}

// TraceReader reads a trace's spans by its ID; tempo.Client is the real one.
type TraceReader interface {
	Trace(ctx context.Context, id string) ([]tempo.Span, error)
}

const (
	maxPackSignals = 12
	maxPackSeries  = 6
	// maxPackLearned is the most learned models' signals of one candidate that get their values over time, beside the
	// other signals' maxPackSeries: most only joined, and a busy hour brings many.
	maxPackLearned = 2
	// maxPackChanges is the most lines of what changed, and maxChangeNames the most workloads one of them names.
	maxPackChanges = 30
	maxChangeNames = 12
	// maxPackTraces is the most trace signals of one candidate that get their example trace summarised.
	maxPackTraces = 2
	seriesBefore  = 2 * time.Hour
	seriesRows    = 24
)

// untrustedRE spots text an outsider writes: request lines and user agents.
var untrustedRE = regexp.MustCompile(`(?i)\b(GET|POST|PUT|DELETE|HEAD|PATCH|OPTIONS) /|\bHTTP/\d|user[- ]?agent|Mozilla/\d`)

// Again is what a candidate judged before brings to its next judgement: when that was, the IDs of the signals that
// joined it since, and the feedback a person gave that judgement, if any. The earlier verdict itself stays out, so
// the new judgement stands on the evidence rather than on what the model said before. Recheck is set when it's
// judged again because its alert has fired a long time since that judgement, rather than because signals joined.
type Again struct {
	Since    time.Time
	Added    []string
	Feedback string
	Note     string
	Recheck  bool
}

// feedbackMeaning says what each feedback means, for a judgement that follows one.
var feedbackMeaning = map[string]string{
	"useful":      "useful: it was worth someone's attention",
	"noise":       "noise: it wasn't worth anyone's attention",
	"wrong-cause": "wrong-cause: the explanation it gave was wrong",
}

// Build gathers the evidence for candidate c at now. others are the other open candidates, for neighbours.
func (b *Builder) Build(ctx context.Context, c correlate.Candidate, others []correlate.Candidate, now time.Time) *Pack {
	return b.build(ctx, c, others, now, nil)
}

// BuildAgain gathers the evidence for judging candidate c again, after signals joined it: an item first says what
// joined since the earlier judgement, and the signals that joined come right after the primary one.
func (b *Builder) BuildAgain(ctx context.Context, c correlate.Candidate, others []correlate.Candidate, now time.Time, again Again) *Pack {
	return b.build(ctx, c, others, now, &again)
}

func (b *Builder) build(ctx context.Context, c correlate.Candidate, others []correlate.Candidate, now time.Time, again *Again) *Pack {
	p := &Pack{Candidate: c.ID}
	ctx, span := tracing.Start(ctx, "build evidence")
	defer func() {
		if span.IsRecording() {
			kinds := map[string]int{}
			for _, it := range p.Items {
				kinds[it.Kind]++
			}
			for k, n := range kinds {
				span.SetAttributes(attribute.Int("detective.evidence."+k, n))
			}
			span.SetAttributes(tracing.Evidence.Int(len(p.Items)), attribute.Int("detective.evidence.bytes", len(p.String())))
		}
		span.End()
	}()
	sigs := slices.Clone(c.Signals)
	primary := c.Primary()
	// The alerts from the people's own rules first, as a judgement is what goes back with them, so none is left out
	// of a big candidate's pack; then the primary signal, then those that joined since an earlier judgement, then the
	// rest, each by start.
	rank := func(s detect.Signal) int {
		switch {
		case s.Detector == alerts.DetectorName:
			return -1
		case s.ID == primary.ID:
			return 0
		case again != nil && slices.Contains(again.Added, s.ID):
			return 1
		}
		return 2
	}
	sort.SliceStable(sigs, func(i, j int) bool {
		if ri, rj := rank(sigs[i]), rank(sigs[j]); ri != rj {
			return ri < rj
		}
		return sigs[i].Start.Before(sigs[j].Start)
	})
	if again != nil {
		b.addAgain(p, c, *again)
	}
	var alertNames, several []string
	firing := map[string]int{}
	for _, s := range sigs {
		if s.Detector != alerts.DetectorName {
			continue
		}
		if firing[s.Name]++; firing[s.Name] == 1 {
			alertNames = append(alertNames, s.Name)
		}
	}
	for _, name := range alertNames {
		if n := firing[name]; n > 1 {
			several = append(several, fmt.Sprintf("%s has %d", name, n))
		}
	}
	if len(alertNames) > 0 {
		text := "Among these signals are alerts from the people's own rules: " + strings.Join(alertNames, ", ") +
			". Give each its entry in alerts, by that name: what's behind it."
		if len(several) > 0 {
			// People get one message a rule, so one entry has to answer all of its alerts.
			text += " A rule gets one entry however many alerts it has here (" + strings.Join(several, ", ") +
				"): name everything they're about in it, and say what's behind them all, or behind each when that differs."
		}
		p.Add(b.Redact, "note", "alerts to answer", text, false)
	}
	if len(sigs) > maxPackSignals {
		p.Add(b.Redact, "note", "signals left out", fmt.Sprintf("The candidate has %d signals; the first %d are here.", len(sigs), maxPackSignals), false)
		sigs = sigs[:maxPackSignals]
	}
	if slices.ContainsFunc(sigs, unscraped) {
		p.Add(b.Redact, "note", "what the end of a scrape target's series means", unscrapedMeans, false)
	}
	series, learned, breakdowns, failed, contexts, examples := 0, 0, 0, 0, 0, 0
	for _, s := range sigs {
		b.addSignal(ctx, p, s, now, &series, &learned)
		b.addBreakdown(ctx, p, s, now, &breakdowns)
		b.addOperations(ctx, p, s, now, &failed)
		b.addLogContext(ctx, p, s, now, &contexts)
		b.addTrace(ctx, p, s, &examples)
	}
	b.addChanges(p, c, sigs)
	b.addBoots(ctx, p, c, now)
	b.addSelf(p, c, now)
	if len(c.Recurrence) > 0 {
		var days []string
		for _, t := range c.Recurrence {
			days = append(days, t.In(b.Location).Format("Mon 2006-01-02 15:04"))
		}
		p.Add(b.Redact, "recurrence", "the same problem at about this time on earlier days", strings.Join(days, "\n"), false)
	}
	b.addAlerts(ctx, p, c)
	b.addNeighbours(p, c, others)
	b.addPast(ctx, p, c)
	return p
}

// unscrapedMeans explains an absence of a scrape target. It's easily taken for a target that's down, which reads 0; but
// what ran there may have stopped all the same, so it mustn't read as harmless either.
const unscrapedMeans = "A scrape target has a value in the metric up at every scrape: 1, or 0 when it's down or doesn't " +
	"answer. So a target whose series ended isn't failing its scrapes: nobody scrapes it any more. One of these is why:\n" +
	"- the scrape configuration changed: the target was removed, or renamed, and then the same address is there under " +
	"another job or other labels;\n" +
	"- service discovery doesn't find it any more: then what ran there may have stopped, so check that;\n" +
	"- what scrapes it stopped, or can't send its data: then its other targets' series end too."

// unscraped tells whether s is the absence of a scrape target: its query's series end only when up's do. One that
// filters, such as up == 1, also ends when the target is down.
func unscraped(s detect.Signal) bool {
	return s.Detector == config.DetectorAbsence && s.Source == inventory.SourceMetrics && promql.Follows(s.Query, "up")
}

// addSignal adds s, a learned model's signal's series against their usual range, and the values behind s over time,
// for the first of the signals: series counts those that got them, and learned those of the learned models.
func (b *Builder) addSignal(ctx context.Context, p *Pack, s detect.Signal, now time.Time, series, learned *int) {
	end := "still active"
	if !s.End.IsZero() {
		end = "ended " + s.End.In(b.Location).Format("15:04")
	}
	text := fmt.Sprintf("%s\ndetector %s, signal %s, entity %s\nstarted %s, %s", s.Summary, s.Detector, s.Name, s.Entity,
		s.Start.In(b.Location).Format("2006-01-02 15:04 MST"), end)
	if s.Critical {
		text += "\ncritical on its own evidence"
	}
	if s.JoinOnly {
		text += "\ncontext only: it joined this candidate, and isn't enough on its own to open one"
	}
	if b.KnownNoise != nil {
		if reason, ok := b.KnownNoise(s); ok {
			text += "\nknown noise: people judged this signal not worth attention before; their reason: " + reason
		}
	}
	untrusted := false
	if len(s.Examples) > 0 && s.Detector == traces.DetectorName {
		text += "\nexample traces: " + strings.Join(s.Examples, ", ")
	} else if len(s.Examples) > 0 {
		text += "\nlines like:\n" + strings.Join(s.Examples, "\n")
		untrusted = untrustedRE.MatchString(strings.Join(s.Examples, "\n"))
	}
	p.Add(b.Redact, "signal", s.Summary, text, untrusted)
	if len(s.Series) > 0 {
		// The series' labels come from the stack, so the item is untrusted.
		p.Add(b.Redact, "learned", "the series the learned models find unusual: "+s.Summary, b.learned(s), true)
	}
	// A trace signal's query is TraceQL, which no store of series answers: its counts are in its summary.
	if s.Query == "" || s.Source == inventory.SourceTraces {
		return
	}
	done, most, which := series, maxPackSeries, ""
	if len(s.Series) > 0 {
		done, most = learned, maxPackLearned
		which = "of the series that was furthest from usual when the signal opened, " + s.Query + "\n"
	}
	if *done >= most {
		return
	}
	if t := b.seriesTable(ctx, s, now); t != "" {
		*done++
		// The query's label values come from the stack.
		p.Add(b.Redact, "series", "the values behind: "+s.Summary, which+t, untrustedRE.MatchString(which))
	}
}

// addTrace adds a summary of a trace signal's example trace: where in a request the error is, what else failed there,
// and what it waited for.
func (b *Builder) addTrace(ctx context.Context, p *Pack, s detect.Signal, done *int) {
	if s.Detector != traces.DetectorName || b.Traces == nil || len(s.Examples) == 0 || *done >= maxPackTraces {
		return
	}
	*done++
	id := s.Examples[0]
	spans, err := b.Traces.Trace(ctx, id)
	if err != nil || len(spans) == 0 {
		b.missed("trace")
		logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "trace", "trace", id, "err", err)
		return
	}
	text := "trace " + id + ": " + summariseTrace(spans)
	p.Add(b.Redact, "trace", "an example trace of: "+s.Summary, text, untrustedRE.MatchString(text))
}

// seriesTable renders the signal's series from before it started until it ended or now, and says when its values begin
// or end within that.
func (b *Builder) seriesTable(ctx context.Context, s detect.Signal, now time.Time) string {
	src := b.Sources.Metrics
	if s.Source == inventory.SourceLoki {
		src = b.Sources.Logs
	}
	if src == nil {
		return ""
	}
	from, to := s.Start.Add(-seriesBefore), now
	if !s.End.IsZero() && s.End.Add(30*time.Minute).Before(now) {
		to = s.End.Add(30 * time.Minute)
	}
	step := max(time.Minute, (to.Sub(from) / seriesRows).Truncate(time.Minute))
	ss, err := src.Range(ctx, s.Query, from, to, step)
	if err != nil {
		b.missed("series")
		logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "series", "err", err)
		return "couldn't read the series: " + err.Error()
	}
	dropRepeats(ctx, src, ss, s.Query, from, to, step)
	// The series are the signal's when they carry all its labels. Log series split by a volatile label are added.
	sum := map[time.Time]float64{}
	for _, q := range ss {
		if !hasLabels(q.Labels, s.Labels) {
			continue
		}
		for _, pt := range q.Points {
			// A mean or a percentile of nothing is NaN: no value then.
			if !math.IsNaN(pt.V) {
				sum[pt.T] += pt.V
			}
		}
	}
	if len(sum) == 0 {
		return ""
	}
	times := make([]time.Time, 0, len(sum))
	vals := make([]float64, 0, len(sum))
	for t := range sum {
		times = append(times, t)
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	var rows strings.Builder
	text := valueText(s.Query, now, b.Location)
	for _, t := range times {
		vals = append(vals, sum[t])
		mark := ""
		if !t.Before(s.Start) && (s.End.IsZero() || !t.After(s.End)) {
			mark = "  <- during the signal"
		}
		fmt.Fprintf(&rows, "%s  %s%s\n", t.In(b.Location).Format("15:04"), text(sum[t]), mark)
	}
	slices.Sort(vals)
	last := from.Add(to.Sub(from) / step * step)
	clock := clockOver(from, last, b.Location)
	counts := ""
	if s.Source == inventory.SourceMetrics {
		counts = requestsText(s.Query) + b.countsText(ctx, s, now)
	}
	return fmt.Sprintf("every %s from %s to %s%s; min %s, median %s, max %s\n%s%s", step, clock(from), clock(last),
		cover(times[0], times[len(times)-1], from, last, step, b.Location), text(vals[0]), text(stats.Median(vals)),
		text(vals[len(vals)-1]), counts, rows.String())
}

// learned describes a learned model's signal's series, each against the range its models saw.
func (b *Builder) learned(s detect.Signal) string {
	var t strings.Builder
	if s.HabitualDays > 0 {
		fmt.Fprintf(&t, "This family was anomalous on %d of the 7 days before on this entity: that's usual for it here, "+
			"so it only joins other signals' candidates, as context.\n", s.HabitualDays)
	}
	t.WriteString("Each series as modelled, against the range its models saw over the last two days:\n")
	for _, n := range s.Series {
		text := valueText(n.Query, n.Since, b.Location)
		how := "moving unlike it has"
		switch {
		case n.Shape && n.Level:
			how = "moving unlike it has, and outside its usual range"
		case n.Level:
			how = "outside its usual range"
		}
		fmt.Fprintf(&t, "- %s (%s): now %s, usually %s to %s; %s since %s\n", n.Query, n.Kind, text(n.Value), text(n.Lo),
			text(n.Hi), how, n.Since.In(b.Location).Format("15:04"))
	}
	return t.String()
}

// hasLabels tells whether a queried series' labels, have, include want, a signal's. The metric's name doesn't count: a
// learned model's signal has it, and the query layer leaves it out of a series' labels, as rate() does.
func hasLabels(have, want map[string]string) bool {
	for k, v := range want {
		if k != "__name__" && have[k] != v {
			return false
		}
	}
	return true
}

// number writes v with four significant digits, or in full when it's a whole number under a billion, in plain digits:
// the verifier finds a model's 23.48 GB in 23480000000, not in 2.348e+10. Only the huge and the tiny get an exponent.
func number(v float64) string {
	size := math.Abs(v)
	if v == math.Trunc(v) && size < 1e9 {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	short := strconv.FormatFloat(v, 'g', 4, 64)
	if size >= 1e15 || size < 1e-6 {
		return short
	}
	rounded, err := strconv.ParseFloat(short, 64)
	if err != nil {
		return short
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

// addChanges lists what changed around the candidate, in time order. When there's too much, as on a day of deploys, it
// keeps what's nearest to when one of sigs, the signals shown, started: the cause is likelier among those than among
// the oldest.
func (b *Builder) addChanges(p *Pack, c correlate.Candidate, sigs []detect.Signal) {
	if len(c.Changes) == 0 {
		return
	}
	var starts []time.Time
	for _, s := range sigs {
		if !s.JoinOnly {
			starts = append(starts, s.Start)
		}
	}
	if len(starts) == 0 {
		starts = append(starts, c.Start)
	}
	away := func(l changeLine) time.Duration {
		nearest := l.at.Sub(starts[0]).Abs()
		for _, t := range starts[1:] {
			nearest = min(nearest, l.at.Sub(t).Abs())
		}
		return nearest
	}
	lines := changeLines(c.Changes)
	left := 0
	if len(lines) > maxPackChanges {
		slices.SortStableFunc(lines, func(x, y changeLine) int { return cmp.Compare(away(x), away(y)) })
		for _, l := range lines[maxPackChanges:] {
			left += l.changes
		}
		lines = lines[:maxPackChanges]
		slices.SortStableFunc(lines, func(x, y changeLine) int { return x.at.Compare(y.at) })
	}
	var text strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&text, "%s %s\n", l.at.In(b.Location).Format("15:04"), l)
	}
	if left > 0 {
		fmt.Fprintf(&text, "and %d more changes, all further from when the signals started than these\n", left)
	}
	p.Add(b.Redact, "changes", "what changed, from 2 hours before it started", strings.TrimSuffix(text.String(), "\n"), false)
}

// changeLine is one line of what changed: a change, or the same one on several workloads of a group in the same minute,
// as when a deploy restarts a stack's containers.
type changeLine struct {
	at time.Time
	// before and after are the text around the workloads' names. A change that can't share a line has all its text in
	// before.
	before, after string
	names         []string
	changes       int
}

func (l changeLine) String() string {
	names := strings.Join(l.names[:min(len(l.names), maxChangeNames)], ", ")
	if more := len(l.names) - maxChangeNames; more > 0 {
		names += fmt.Sprintf(" and %d more", more)
	}
	return l.before + names + l.after
}

// changeLines returns the lines for changes, by time.
func changeLines(changes []detect.Change) []changeLine {
	changes = slices.Clone(changes) // the candidate's own
	slices.SortStableFunc(changes, func(x, y detect.Change) int { return x.At.Compare(y.At) })
	var lines []changeLine
	for _, ch := range changes {
		// An annotation's text begins with its kind already. Said twice, the model quotes it once, and the verifier
		// doesn't find the quote.
		l := changeLine{at: ch.At, before: ch.Kind + ": " + strings.TrimPrefix(ch.Detail, ch.Kind+": "), changes: 1}
		if w := ch.Entity.Workload; w.Label != "" {
			// The text names the entity in brackets, the workload last.
			if before, after, ok := strings.Cut(l.before, "("+ch.Entity.String()+")"); ok {
				l.before = before + "(" + strings.TrimSuffix(ch.Entity.String(), w.Value)
				l.after, l.names = ")"+after, []string{w.Value}
			}
		}
		i := slices.IndexFunc(lines, func(x changeLine) bool {
			return len(l.names) > 0 && len(x.names) > 0 && x.before == l.before && x.after == l.after &&
				x.at.Truncate(time.Minute).Equal(l.at.Truncate(time.Minute))
		})
		if i < 0 {
			lines = append(lines, l)
			continue
		}
		lines[i].changes++
		if !slices.Contains(lines[i].names, l.names[0]) {
			lines[i].names = append(lines[i].names, l.names[0])
		}
	}
	return lines
}

// addAlerts lists the alerts and silences that mention the candidate's entities, from the first Alertmanager that
// answers.
func (b *Builder) addAlerts(ctx context.Context, p *Pack, c correlate.Candidate) {
	values := entityValues(c)
	log := logging.Or(b.Log)
	var lastErr error
	for _, am := range b.Alertmanagers {
		alerts, err := am.Alerts(ctx)
		if err != nil {
			b.missed("alerts")
			log.DebugContext(ctx, "evidence missing", "candidate", c.ID, "item", "alerts", "alertmanager", am.Name(), "err", err)
			lastErr = err
			continue
		}
		silences, serr := am.Silences(ctx)
		var lines []string
		for _, a := range alerts {
			if mentions(a.Labels, values) {
				state := ""
				if a.Status != nil {
					state = a.Status.State
				}
				lines = append(lines, fmt.Sprintf("alert %s (%s, since %s): %s", a.Labels["alertname"], state,
					a.StartsAt.In(b.Location).Format("01-02 15:04"), labelText(a.Labels)))
			}
		}
		for _, s := range silences {
			if s.Status.State != "active" {
				continue
			}
			for _, m := range s.Matchers {
				if slices.Contains(values, m.Value) {
					lines = append(lines, fmt.Sprintf("silence until %s on %s=%s: %s", s.EndsAt.In(b.Location).Format("01-02 15:04"), m.Name, m.Value, s.Comment))
					break
				}
			}
		}
		text := "none"
		if len(lines) > 0 {
			text = strings.Join(lines[:min(len(lines), 20)], "\n")
		}
		// Unread silences aren't "none": say so, or the model takes a silenced problem for an unwatched one.
		if serr != nil {
			b.missed("silences")
			log.DebugContext(ctx, "evidence missing", "candidate", c.ID, "item", "silences", "alertmanager", am.Name(), "err", serr)
			if len(lines) == 0 {
				text = "no alerts"
			}
			text += "\nsilences couldn't be read: " + serr.Error()
		}
		p.Add(b.Redact, "alerts", "alerts and silences on these entities now", text, false)
		return
	}
	// No Alertmanager answered: say so, rather than leave out the item, which reads as no alerts at all.
	if lastErr != nil {
		p.Add(b.Redact, "alerts", "alerts and silences on these entities now", "couldn't be read from any Alertmanager: "+lastErr.Error(), false)
	}
}

func entityValues(c correlate.Candidate) []string {
	var out []string
	for _, s := range c.Signals {
		for _, r := range []inventory.Ref{s.Entity.Scope, s.Entity.Group, s.Entity.Workload} {
			if r.Value != "" && !slices.Contains(out, r.Value) {
				out = append(out, r.Value)
			}
		}
	}
	return out
}

func mentions(labels map[string]string, values []string) bool {
	for _, v := range labels {
		if slices.Contains(values, v) {
			return true
		}
	}
	return false
}

func labelText(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "alertname" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labelValue(labels[k]))
	}
	return strings.Join(parts, " ")
}

// labelValue writes v as a label's value for the LLM: bare when it's a plain word, quoted otherwise, so that where a
// value ends is never in doubt, for the model nor for redact's masks of labels.
func labelValue(v string) string {
	plain := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_.:-", r) }
	if v != "" && strings.IndexFunc(v, func(r rune) bool { return !plain(r) }) < 0 {
		return v
	}
	return strconv.Quote(v)
}

// addNeighbours lists the other open candidates on the same scopes.
func (b *Builder) addNeighbours(p *Pack, c correlate.Candidate, others []correlate.Candidate) {
	scopes := map[string]bool{}
	for _, s := range c.Signals {
		scopes[s.Entity.Scope.Value] = true
	}
	var lines []string
	for _, o := range others {
		if o.ID == c.ID {
			continue
		}
		if slices.ContainsFunc(o.Signals, func(s detect.Signal) bool { return scopes[s.Entity.Scope.Value] }) {
			lines = append(lines, fmt.Sprintf("since %s: %s", o.Start.In(b.Location).Format("15:04"), o.Title))
		}
	}
	if len(lines) > 0 {
		p.Add(b.Redact, "neighbours", "other open candidates on the same hosts", strings.Join(lines[:min(len(lines), 10)], "\n"), false)
	}
}

// addAgain says what joined the candidate since its earlier judgement, or that its alert has fired since, and the
// feedback that judgement got.
func (b *Builder) addAgain(p *Pack, c correlate.Candidate, again Again) {
	var lines []string
	seen := map[string]bool{}
	for _, s := range c.Signals {
		if seen[s.ID] || !slices.Contains(again.Added, s.ID) {
			continue
		}
		seen[s.ID] = true
		lines = append(lines, fmt.Sprintf("- %s (%s, from %s)", s.Summary, s.Detector, s.Start.In(b.Location).Format("15:04")))
	}
	since := again.Since.In(b.Location).Format("2006-01-02 15:04 MST")
	title := "judged before; signals joined since"
	text := fmt.Sprintf("This candidate was judged at %s. These signals joined it after that:\n%s", since, strings.Join(lines, "\n"))
	if again.Recheck {
		title = "judged before; still open since"
		text = fmt.Sprintf("This candidate was judged at %s, worth someone's attention, and has stayed open since. It's judged again "+
			"to check that it still is, as it is now.", since)
		if len(lines) > 0 {
			text += " These signals joined it after that judgement:\n" + strings.Join(lines, "\n")
		} else {
			text += " No signal joined it after that judgement."
		}
	}
	if m, ok := feedbackMeaning[again.Feedback]; ok {
		text += "\nA person marked that judgement " + m + "."
		if again.Note != "" {
			text += " Their note: " + again.Note
		}
	}
	p.Add(b.Redact, "again", title, text, false)
}

func (b *Builder) addPast(ctx context.Context, p *Pack, c correlate.Candidate) {
	if b.Past == nil {
		return
	}
	past, err := b.Past(ctx, c, maxPastJudged, maxPastOthers)
	if err != nil {
		b.missed("past")
		logging.Or(b.Log).DebugContext(ctx, "evidence missing", "candidate", c.ID, "item", "past findings", "err", err)
	}
	if err != nil || len(past) == 0 {
		return
	}
	var judged, others []string
	for _, f := range past {
		line := fmt.Sprintf("%s, %s: %s, %s", f.Start.In(b.Location).Format("2006-01-02 15:04"), f.Detector, f.Verdict, f.Severity)
		if f.Feedback == "" {
			others = append(others, line)
			continue
		}
		line += ": " + f.Title + " (feedback: " + f.Feedback
		if f.Note != "" {
			line += "; their note: " + strings.Join(strings.Fields(f.Note), " ")
		}
		judged = append(judged, line+")")
	}
	var lines []string
	if len(judged) > 0 {
		lines = append(append(lines, "Judged by a person:"), judged...)
	}
	if len(others) > 0 {
		lines = append(append(lines, unconfirmed), others...)
	}
	p.Add(b.Redact, "past", "earlier findings for the same signal on the same thing, by any detector", strings.Join(lines, "\n"), false)
}

// unconfirmed comes before the earlier findings nobody gave feedback on. A finding's title holds its explanation, and
// each later one was made knowing those before it, so one wrong guess came back as five findings that agreed. Saying
// that they were unchecked didn't keep triage from repeating them; leaving them out did.
const unconfirmed = "Detective's own judgements: no person has confirmed or corrected them, so their explanations, which nobody checked, are left out."

// missed tells Missing about an evidence item the builder wanted and couldn't get.
func (b *Builder) missed(item string) {
	if b.Missing != nil {
		b.Missing(item)
	}
}
