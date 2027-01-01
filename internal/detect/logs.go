package detect

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/logmine"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/stats"
	"github.com/Scrin/detective/internal/tracing"
)

// Detectors that work on log lines rather than series.
const (
	DetectorSignature = "signature"
	DetectorTemplate  = "template"
	// TemplateNew and TemplateRate start a template signal's name: an error message never seen before, and one far
	// above its usual rate. The template's ID follows, as in new/42.
	TemplateNew  = "new"
	TemplateRate = "rate"
)

// Log intake tuning.
const (
	// logQuiet ends a log signal after this long without a matching line.
	logQuiet = 15 * time.Minute
	// readChunk is how much of a scope's log is read at once.
	readChunk = time.Hour
	// maxLinesPerMinute caps the lines read per scope, so a flood can't make Detective read without end. Above it,
	// the rest of the range is skipped and the read says so.
	maxLinesPerMinute = 2000
	// rateWindow, rateFactor and rateMinCount: an error template counts as spiking when it appears rateMinCount
	// times within rateWindow, rateFactor times as often as its usual rate over the last rateDays days, and more
	// often than in its usual busiest hour.
	rateWindow   = 15 * time.Minute
	rateFactor   = 10
	rateMinCount = 20
	rateDays     = 7
	maxExamples  = 3
	maxExample   = 300
)

// Template classes, from the classifier or a line's own level.
const (
	ClassError   = "error"
	ClassWarning = "warning"
	ClassInfo    = "info"
	ClassDebug   = "debug"
)

// Classes lists the template classes, most serious first.
var Classes = []string{ClassError, ClassWarning, ClassInfo, ClassDebug}

// Unclassified is a template waiting for the classifier: where it was first seen, the level its lines claim, if
// any, and a few of them.
type Unclassified struct {
	Template string
	Group    string
	Workload string
	Level    string
	Examples []string
	// Since is the time of the line that queued it.
	Since time.Time
}

// IntakeStats is what the intake did since the last call to Stats, for metrics: by scope, the lines read, the reads
// that worked and failed, those cut at the line limit, and the templates new to an entity group; the signature
// matches by signature; and the templates keywords classified after waiting for the classifier.
type IntakeStats struct {
	Lines, ReadsOK, ReadsFailed, Truncated, NewTemplates map[string]int
	Signatures                                           map[string]int
	FellBack                                             int
}

func newIntakeStats() IntakeStats {
	return IntakeStats{
		Lines: map[string]int{}, ReadsOK: map[string]int{}, ReadsFailed: map[string]int{}, Truncated: map[string]int{},
		NewTemplates: map[string]int{}, Signatures: map[string]int{},
	}
}

// EventKey counts log lines by entity and class, for detective_log_events_total. Class is empty while unknown.
type EventKey struct{ Group, Workload, Class string }

const (
	// maxPending caps the templates waiting for the classifier; past it, new ones wait for room.
	maxPending      = 5000
	pendingExamples = 2
)

// errorWords stand in for template classification until a template is classified: one with no level, or only
// warn, that uses one of these words is treated as an error.
var errorWords = regexp.MustCompile(`(?i)\b(error|errors|err|fail|failed|failure|fatal|panic|exception|critical|denied|refused|unable|cannot|can't|timed? ?out|timeout|unreachable|corrupt(ed)?)\b`)

// levelLabels are stream labels that carry a line's level.
var levelLabels = []string{"level", "detected_level", "severity", "lvl"}

// LineSource reads log lines.
type LineSource interface {
	Lines(ctx context.Context, selector string, start, end time.Time, limit int) ([]query.LogLine, bool, error)
}

// Intake reads the scopes' log lines and turns them into signals: signature hits, templates never seen before, and
// error templates far above their usual rate.
type Intake struct {
	set Settings
	src LineSource
	// History, when set, is where Seed and SeedScopes read instead, such as one that rests between its requests.
	History LineSource
	scopes  []config.Scope
	mapping inventory.Mapping
	miner   *logmine.Miner
	// known holds the templates seen per entity group, so a template is new only where it hasn't appeared before.
	known map[string]bool
	// counts holds hourly counts of error templates per group, for their usual rate.
	counts map[string]map[int64]int
	recent map[string][]time.Time
	active map[string]*logSignal
	// warm is when templates start counting as new: before it, the miner is still learning what's usual.
	warm time.Time
	// readTo is how far the lines have been read.
	readTo time.Time
	// Wait is how long a template first seen live waits for its class before keywords decide whether it's a new
	// error. 0 decides at once, as backtests do without an LLM.
	Wait time.Duration
	// deferred holds the templates first seen live that wait for their class, by group and template.
	deferred map[string]*deferredNew
	// classes holds template classes by template text; pending, the templates waiting for one, in arrival order.
	classes map[string]string
	pending map[string]*Unclassified
	order   []string
	events  map[EventKey]int
	// Lines and Truncated count what was read, for reports.
	Lines     int
	Truncated int
	// stats is what Stats returns; scope, the scope being read; lastRead, the end of each scope's last good read.
	stats    IntakeStats
	scope    string
	lastRead map[string]time.Time
	// Log, when set, gets each scope's read, new templates and keyword decisions at DEBUG, signals at INFO, and
	// signature matches with their lines at TRACE.
	Log *slog.Logger
}

type logSignal struct {
	sig  *Signal
	last time.Time
}

// NewIntake returns an intake for scopes. Templates count as new once the intake has seen warmUp of history.
func NewIntake(set Settings, src LineSource, scopes []config.Scope, mapping inventory.Mapping) *Intake {
	return &Intake{
		Log: logging.Discard(),
		set: set, src: src, scopes: scopes, mapping: mapping, miner: logmine.New(),
		known: map[string]bool{}, counts: map[string]map[int64]int{}, recent: map[string][]time.Time{}, active: map[string]*logSignal{},
		classes: map[string]string{}, pending: map[string]*Unclassified{}, events: map[EventKey]int{}, deferred: map[string]*deferredNew{},
		stats: newIntakeStats(), lastRead: map[string]time.Time{},
	}
}

// deferredNew is a template first seen live, waiting for its class to tell whether it's a new error.
type deferredNew struct {
	id       int
	template string
	ent      inventory.Entity
	keywords bool // what the keyword rule says, for when no class comes
	lines    []query.LogLine
	n        int
}

// newError opens or extends the signal for an error template seen for the first time in its group.
func (in *Intake) newError(res *Result, id int, template string, ent inventory.Entity, l query.LogLine) {
	in.hit(res, DetectorTemplate, fmt.Sprintf("%s/%d", TemplateNew, id), ent, l, logFlags{}, func(n int) string {
		return fmt.Sprintf("new error message from %s: %q (%d %s)", ent, template, n, plural(n, "line"))
	})
}

// resolve decides the templates that waited for their class: an error opens "new error message" from its first
// line, and one that waited Wait without a class is decided by keywords.
func (in *Intake) resolve(now time.Time, res *Result) {
	keys := make([]string, 0, len(in.deferred))
	for k := range in.deferred {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fellBack := 0
	defer func() {
		if fellBack > 0 {
			in.stats.FellBack += fellBack
			in.Log.Info("classification fell back to keywords", "templates", fellBack, "waited", in.Wait)
		}
	}()
	for _, k := range keys {
		d := in.deferred[k]
		class, classified := in.classes[d.template]
		if !classified && now.Sub(d.lines[0].T) < in.Wait {
			continue
		}
		if !classified {
			fellBack++
			in.Log.Debug("template classified", "template", trimText(d.template, 200), "entity", d.ent.String(), "by", "keyword fallback",
				"error", d.keywords)
		}
		if class == ClassError || !classified && d.keywords {
			for _, l := range d.lines {
				in.newError(res, d.id, d.template, d.ent, l)
			}
			if ls := in.active[DetectorTemplate+"/new/"+fmt.Sprint(d.id)+"/"+d.ent.String()]; ls != nil && d.n > len(d.lines) {
				ls.sig.Value += float64(d.n - len(d.lines))
				ls.sig.Score = ls.sig.Value
			}
		}
		delete(in.deferred, k)
	}
}

// SetClasses records template classes, such as the classifier's or stored ones.
func (in *Intake) SetClasses(classes map[string]string) {
	for t, c := range classes {
		in.classes[t] = c
		delete(in.pending, t)
	}
	in.order = slices.DeleteFunc(in.order, func(t string) bool { return in.pending[t] == nil })
}

// Unclassified returns up to n templates waiting for the classifier: first those holding back a decision on a new
// error, then the rest, oldest first. They stay waiting until SetClasses gives them a class.
func (in *Intake) Unclassified(n int) []Unclassified {
	var first []string
	for _, d := range in.deferred {
		if in.pending[d.template] != nil && !slices.Contains(first, d.template) {
			first = append(first, d.template)
		}
	}
	sort.Strings(first)
	out := make([]Unclassified, 0, n)
	for _, t := range append(first, in.order...) {
		if len(out) == n {
			break
		}
		if slices.ContainsFunc(out, func(u Unclassified) bool { return u.Template == t }) {
			continue
		}
		u := *in.pending[t]
		u.Examples = slices.Clone(u.Examples)
		out = append(out, u)
	}
	return out
}

// Waiting returns how many templates wait for the classifier.
func (in *Intake) Waiting() int { return len(in.order) }

// OldestWaiting returns how long the template that has waited longest for the classifier has waited at now, from
// its line or from the start of live evaluation, whichever is later: the classifier can't start before that.
func (in *Intake) OldestWaiting(now time.Time) time.Duration {
	if len(in.order) == 0 || in.warm.IsZero() {
		return 0
	}
	return max(0, now.Sub(later(in.pending[in.order[0]].Since, in.warm)))
}

// Stats returns what the intake did since the last call, and starts counting again.
func (in *Intake) Stats() IntakeStats {
	out := in.stats
	in.stats = newIntakeStats()
	return out
}

// LastRead returns the end of each scope's last good read, so how far behind its reads are.
func (in *Intake) LastRead() map[string]time.Time { return maps.Clone(in.lastRead) }

// Events returns the log lines counted by entity and class since the last call.
func (in *Intake) Events() map[EventKey]int {
	out := in.events
	in.events = map[EventKey]int{}
	return out
}

// classOf returns a line's class: its own level when that's decisive, else its template's class. classified is
// false while a template that needs the classifier waits for it; the template is queued then.
func (in *Intake) classOf(template, level string, l query.LogLine, ent inventory.Entity) (class string, classified bool) {
	switch level {
	case logmine.LevelError:
		return ClassError, true
	case logmine.LevelInfo:
		return ClassInfo, true
	case logmine.LevelDebug:
		return ClassDebug, true
	}
	if c, ok := in.classes[template]; ok {
		return c, true
	}
	if u := in.pending[template]; u != nil {
		if len(u.Examples) < pendingExamples {
			u.Examples = append(u.Examples, example(l.Line))
		}
	} else if len(in.order) < maxPending {
		in.pending[template] = &Unclassified{
			Template: template, Group: ent.Group.Value, Workload: ent.Workload.Value, Level: level, Examples: []string{example(l.Line)},
			Since: l.T,
		}
		in.order = append(in.order, template)
	}
	if level == logmine.LevelWarn {
		return ClassWarning, false
	}
	return "", false
}

// trimText cuts s to n bytes for the log, on a rune boundary.
func trimText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func example(line string) string {
	ex := strings.TrimSpace(line)
	if len(ex) > maxExample {
		ex = ex[:maxExample] + "…"
	}
	return ex
}

// TemplateState is a learned template, for storage.
type TemplateState struct {
	ID       int
	Template string
	Path     []string
	Count    int
}

// State returns what the intake has learned: its templates, and which entity groups have seen which.
func (in *Intake) State() (templates []TemplateState, known []string) {
	for _, c := range in.miner.Clusters() {
		templates = append(templates, TemplateState{ID: c.ID, Template: c.Template(), Path: c.Path, Count: c.Count})
	}
	for k := range in.known {
		known = append(known, k)
	}
	sort.Strings(known)
	return templates, known
}

// Restore loads what an earlier run learned.
func (in *Intake) Restore(templates []TemplateState, known []string) {
	for _, t := range templates {
		in.miner.Restore(t.ID, t.Template, t.Path, t.Count)
	}
	for _, k := range known {
		in.known[k] = true
	}
}

// Templates returns how many templates the miner knows.
func (in *Intake) Templates() int { return in.miner.Len() }

// Seed reads history from `from` to `to` to learn the usual templates and rates, without raising signals.
func (in *Intake) Seed(ctx context.Context, from, to time.Time) error {
	ctx = tracing.Bulk(ctx)
	in.warm = to
	var res Result
	if err := in.read(ctx, in.scopes, from, to, &res, false); err != nil {
		return err
	}
	in.readTo = later(in.readTo, to)
	return nil
}

// Evaluate reads lines after from, up to and including to, and returns the signals that opened and closed.
func (in *Intake) Evaluate(ctx context.Context, from, to time.Time) Result {
	var res Result
	if in.warm.IsZero() {
		in.warm = from
	}
	if err := in.read(ctx, in.scopes, from, to, &res, true); err != nil {
		res.Errors = append(res.Errors, err)
	}
	in.readTo = later(in.readTo, to)
	in.resolve(to, &res)
	in.expire(to, &res)
	for _, sig := range res.Opened {
		in.Log.InfoContext(ctx, "signal opened", signalAttrs(sig)...)
	}
	for _, sig := range res.Closed {
		in.Log.InfoContext(ctx, "signal closed", append(signalAttrs(sig), "end", sig.End.UTC(), "duration", sig.End.Sub(sig.Start))...)
	}
	return res
}

// read reads scopes' lines from `from` up to `to` an hour at a time, so a week of history at startup never sits in
// memory at once.
func (in *Intake) read(ctx context.Context, scopes []config.Scope, from, to time.Time, res *Result, signal bool) error {
	src, phase := in.src, "live"
	if !signal {
		phase = "history"
		if in.History != nil {
			src = in.History
		}
	}
	for start := from; start.Before(to); start = start.Add(readChunk) {
		end := start.Add(readChunk)
		if end.After(to) {
			end = to
		}
		limit := max(1, int(end.Sub(start).Minutes())) * maxLinesPerMinute
		for _, sc := range scopes {
			sctx, span := tracing.Start(ctx, "read logs "+sc.Name, trace.WithAttributes(tracing.LogScope.String(sc.Name), tracing.Phase.String(phase),
				tracing.From.String(start.UTC().Format(time.RFC3339)), tracing.To.String(end.UTC().Format(time.RFC3339))))
			started := time.Now()
			lines, truncated, err := src.Lines(sctx, sc.Logs, start, end, limit)
			if err != nil {
				tracing.Fail(span, err)
				span.End()
				in.stats.ReadsFailed[sc.Name]++
				return &ReadError{Part: "logs of scope " + sc.Name, Err: err}
			}
			span.SetAttributes(tracing.Lines.Int(len(lines)), attribute.Bool("detective.truncated", truncated))
			in.Lines += len(lines)
			in.stats.Lines[sc.Name] += len(lines)
			in.stats.ReadsOK[sc.Name]++
			in.lastRead[sc.Name] = end
			if truncated {
				in.Truncated++
				in.stats.Truncated[sc.Name]++
			}
			in.scope = sc.Name
			in.Log.DebugContext(sctx, "logs read", "scope", sc.Name, "phase", phase, "from", start.UTC(), "to", end.UTC(), "lines", len(lines),
				"truncated", truncated, "duration", time.Since(started))
			opened := len(res.Opened)
			for _, l := range lines {
				if signal {
					in.expire(l.T, res)
				}
				in.line(l, res, signal)
			}
			for _, sig := range res.Opened[opened:] {
				span.AddEvent("signal opened", trace.WithAttributes(signalEventAttrs(sig)...))
			}
			span.End()
		}
	}
	return nil
}

func (in *Intake) line(l query.LogLine, res *Result, signal bool) {
	ent := in.mapping.Resolve(inventory.SourceLoki, l.Labels)
	group := ent.Scope.Value + "/" + ent.Group.Value

	p := logmine.Prepare(l.Line)
	level := p.Level
	for _, k := range levelLabels {
		if v := l.Labels[k]; v != "" && level == logmine.LevelUnknown {
			level = logmine.Prepare(v).Level
			if level == logmine.LevelUnknown {
				level = normaliseLabelLevel(v)
			}
		}
	}

	// A line that says it's routine is trusted to be: info and debug lines quote patterns too, in rule queries and
	// in plugin errors that are expected.
	if signal && level != logmine.LevelInfo && level != logmine.LevelDebug {
		for _, s := range logmine.MatchSignatures(l.Line) {
			in.stats.Signatures[s.Name]++
			in.Log.Log(context.Background(), logging.LevelTrace, "signature matched", "signature", s.Name, "entity", ent.String(),
				"line", trimText(l.Line, 500))
			in.hit(res, DetectorSignature, s.Name, ent, l, logFlags{critical: s.Critical, hostWide: s.HostWide}, func(n int) string {
				return fmt.Sprintf("%s (%s): %d %s", s.Description, ent, n, plural(n, "line"))
			})
		}
	}

	c, _ := in.miner.Add(p.Message)
	key := fmt.Sprintf("%s#%d", group, c.ID)
	template := c.Template()
	class, classified := in.classOf(template, level, l, ent)
	isError := class == ClassError || (!classified && errorWords.MatchString(p.Message))
	if signal {
		in.events[EventKey{Group: ent.Group.Value, Workload: ent.Workload.Value, Class: class}]++
	}

	isNew := !in.known[key]
	in.known[key] = true
	if isNew && signal && !l.T.Before(in.warm) {
		in.stats.NewTemplates[in.scope]++
		in.Log.Debug("new template", "template_id", c.ID, "template", trimText(template, 200), "entity", ent.String(), "level", level,
			"class", class, "classified", classified)
	}
	if d := in.deferred[key]; d != nil {
		d.n++
		if len(d.lines) < maxExamples {
			d.lines = append(d.lines, l)
		}
		return
	}
	if isNew && !classified && signal && in.Wait > 0 && !l.T.Before(in.warm) {
		in.deferred[key] = &deferredNew{id: c.ID, template: template, ent: ent, keywords: isError, lines: []query.LogLine{l}, n: 1}
		return
	}
	if !isError {
		return
	}
	hour := l.T.Unix() / 3600
	hc := in.counts[key]
	if hc == nil {
		hc = map[int64]int{}
		in.counts[key] = hc
	}
	hc[hour]++
	in.recent[key] = append(in.recent[key], l.T)
	rec := in.recent[key]
	for len(rec) > 0 && l.T.Sub(rec[0]) > rateWindow {
		rec = rec[1:]
	}
	in.recent[key] = rec
	if !signal || l.T.Before(in.warm) {
		return
	}
	if isNew {
		in.newError(res, c.ID, template, ent, l)
		return
	}
	if _, ok := in.active[DetectorTemplate+"/new/"+fmt.Sprint(c.ID)+"/"+ent.String()]; ok {
		in.hit(res, DetectorTemplate, fmt.Sprintf("%s/%d", TemplateNew, c.ID), ent, l, logFlags{}, nil)
		return
	}
	if len(rec) >= rateMinCount && in.counted(hc, hour) {
		usual := in.usualRate(hc, hour)
		if n := float64(len(rec)); n >= rateFactor*usual && n > usualPeak(hc, hour) {
			in.hit(res, DetectorTemplate, fmt.Sprintf("%s/%d", TemplateRate, c.ID), ent, l, logFlags{}, func(int) string {
				return fmt.Sprintf("error message from %s far above its usual rate: %q (%d %s in %s, usually about %.1f)",
					ent, template, len(in.recent[key]), plural(len(in.recent[key]), "line"), formatDuration(rateWindow), usual)
			})
		}
	}
	// Forget hours that no longer count towards the usual rate.
	for h := range hc {
		if h < hour-rateDays*24 {
			delete(hc, h)
		}
	}
}

// counted reports whether a template has been counted for at least a day, so its usual rate means something.
// After a restart, counts come back from the history the intake reads at startup.
func (in *Intake) counted(hc map[int64]int, hour int64) bool {
	for h := range hc {
		if h <= hour-24 {
			return true
		}
	}
	return false
}

// usualRate is the template's average count per rateWindow over the rateDays days before the current hour.
func (in *Intake) usualRate(hc map[int64]int, hour int64) float64 {
	total := 0
	for h, n := range hc {
		if h < hour && h >= hour-rateDays*24 {
			total += n
		}
	}
	windows := float64(rateDays*24*time.Hour) / float64(rateWindow)
	return float64(total) / windows
}

// usualPeak is a template's typical busiest hour: the median, over the days before the current hour, of each day's
// highest hourly count. An error that comes in bursts most days is part of its usual range, as daily highs are in
// the metric envelope; its average would make every burst look like a spike.
func usualPeak(hc map[int64]int, hour int64) float64 {
	first := hour
	for h := range hc {
		first = min(first, h)
	}
	var peaks []float64
	for d := range int64(rateDays) {
		to := hour - d*24
		if to <= first {
			break
		}
		peak := 0
		for h := to - 24; h < to; h++ {
			peak = max(peak, hc[h])
		}
		peaks = append(peaks, float64(peak))
	}
	return stats.Median(peaks)
}

type logFlags struct{ critical, hostWide bool }

// hit records a matching line for a log signal, opening it if it isn't active. summary is nil for a line that only
// keeps an open signal alive. The raw lines are kept as Examples, with secrets masked, for the evidence and the web
// UI; the summary, which becomes a candidate's title in the log, annotations and spans, holds none.
func (in *Intake) hit(res *Result, det, name string, ent inventory.Entity, l query.LogLine, flags logFlags, summary func(n int) string) {
	id := det + "/" + name + "/" + ent.String()
	ls, ok := in.active[id]
	if !ok {
		if summary == nil {
			return
		}
		ls = &logSignal{sig: &Signal{
			ID: id, Detector: det, Name: name, Entity: ent, Labels: entityLabels(ent), Start: l.T, Critical: flags.critical, HostWide: flags.hostWide,
			Source: inventory.SourceLoki,
		}}
		in.active[id] = ls
		defer func() { res.Opened = append(res.Opened, *ls.sig) }()
	}
	s := ls.sig
	ls.last = l.T
	s.Value++
	s.Score = s.Value
	if len(s.Examples) < maxExamples {
		s.Examples = append(s.Examples, redact.Secrets(example(l.Line)))
	}
	if summary != nil {
		s.Summary = redact.Secrets(summary(int(s.Value)))
	}
}

// expire ends log signals that have been quiet for logQuiet.
func (in *Intake) expire(now time.Time, res *Result) {
	var ended []string
	for id, ls := range in.active {
		if now.Sub(ls.last) >= logQuiet {
			ls.sig.End = ls.last
			res.Closed = append(res.Closed, *ls.sig)
			ended = append(ended, id)
		}
	}
	for _, id := range ended {
		delete(in.active, id)
	}
	sort.SliceStable(res.Closed, func(i, j int) bool { return res.Closed[i].End.Before(res.Closed[j].End) })
}

// Active returns snapshots of the log signals that haven't ended.
func (in *Intake) Active() []Signal {
	out := make([]Signal, 0, len(in.active))
	for _, ls := range in.active {
		out = append(out, *ls.sig)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}

// normaliseLabelLevel maps syslog severities and similar label values that Prepare's level words don't cover.
func normaliseLabelLevel(v string) string {
	switch strings.ToLower(v) {
	case "emerg", "alert", "crit", "err", "error", "fatal":
		return logmine.LevelError
	case "warning", "warn":
		return logmine.LevelWarn
	case "notice", "info", "informational":
		return logmine.LevelInfo
	case "debug", "trace":
		return logmine.LevelDebug
	}
	return logmine.LevelUnknown
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}
