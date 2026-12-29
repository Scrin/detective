// Package traces finds new kinds of error in traces: an error pattern, a service's failing operation and its message,
// that the service hasn't shown in the last days. Each evaluation one TraceQL metrics query counts the error spans
// where failures start (those with no error span below them, so one failure is one pattern rather than a chain of
// parents failing with it), by service and the traces source's other entity attributes, span name and status
// message. Names and messages are reduced to patterns, as log lines are to templates; the patterns a service has
// shown are kept for the days known, in the store between runs, as the backend may keep traces for less.
//
// Most new patterns fail for a minute and never again, so their signals only join other detectors' candidates. One that
// keeps failing may open a candidate of its own, where detect.traces.open says so.
package traces

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logmine"
	"github.com/Scrin/detective/internal/query"
)

// DetectorName is the detector the signals carry.
const DetectorName = "trace"

// KindNew is the only kind of signal for now: an error pattern new on its service.
const KindNew = "new"

// Source is the traces backend the detector reads, as query.Traces gives it.
type Source interface {
	Metrics(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.TraceSeries, error)
	Search(ctx context.Context, q string, start, end time.Time, limit int) ([]query.TraceHit, error)
}

// Options configure a Detector.
type Options struct {
	Source  Source
	Mapping inventory.Mapping
	// Step is the evaluation step, which the counts are read at.
	Step time.Duration
	// KnownDays is how long a pattern stays known after it was last seen; CloseAfter, how long a signal stays after
	// its pattern's last span.
	KnownDays  int
	CloseAfter time.Duration
	// Ignore lists services left out.
	Ignore []string
	// Masks are patterns of your own, by placeholder name, as redact's: what they match is the same in every pattern,
	// so a masked ID doesn't make a new one.
	Masks map[string]string
	// Open is when a new pattern lasts, and its signal may open a candidate of its own; until then, signals only join
	// other detectors' candidates, as evidence. Not enabled, lasting ones are only counted: what the rule would do.
	// Spans don't decide it: a burst is one moment's failure however many it holds, and a quiet service's lasting
	// failure may be few.
	Open config.DetectTracesOpen
	Log  *slog.Logger
}

// What becomes of the signal of an error that lasts, decided once.
const (
	// LastingOpen: it may open a candidate, as one of the day's.
	LastingOpen = "open"
	// LastingSameService: it may too, but another of its service does already, whose candidate it joins and keeps open
	// for as long as it fails itself. One cause, such as an upstream that went down, fails many operations at once: the
	// outage takes one of the day's, not one an operation.
	LastingSameService = "same_service"
	// LastingCapped: it only joins, as the day's cap was reached.
	LastingCapped = "capped"
	// LastingOff: it only joins, as the rule isn't enabled.
	LastingOff = "off"
)

// Detector raises a signal for each error pattern new on its service.
type Detector struct {
	o     Options
	masks []mask
	query string
	// known is the day, numbered from the epoch in UTC, each pattern was last seen, by its key.
	known map[string]int32
	// open are the signals open now, by pattern key.
	open map[string]*openSignal
	// warm is the first time a new pattern raises a signal: before, patterns are only learned.
	warm time.Time
	// read is how far the error spans have been read, the end of a step: the next evaluation goes on from there.
	read time.Time
	// promotions is when each signal that may open a candidate got to, in the last 24 hours, for the cap.
	promotions []time.Time
	// again are signals an earlier run had open that no candidate holds: the next evaluation sends them once more.
	again []string
	stats Stats
	// days is KnownDays, as days are numbered.
	days int32
}

type mask struct {
	name string
	re   *regexp.Regexp
}

type openSignal struct {
	sig  detect.Signal
	last time.Time
	// spans counts the pattern's error spans while the signal is open, and minutes the minutes they were in; names, its
	// span names seen.
	spans, minutes int
	names          []string
	// lasting is what became of the signal once its error lasted: one of the Lasting constants, empty until then.
	lasting string
}

// Stats count what the detector did since the start.
type Stats struct {
	// New counts the signals raised, Learned the patterns first seen without one (while warming up, or of an ignored
	// service), and Failed the reads that failed.
	New, Learned, Failed int
	// Open, SameService, Capped and Off count the signals whose error lasted, by what became of them.
	Open, SameService, Capped, Off int
}

// maxExamples is the most example traces a signal keeps; maxSearches, the most searches for them in one evaluation.
const (
	maxExamples = 3
	maxSearches = 5
)

// catchUp is how far back an evaluation reads what earlier ones couldn't, after reads that failed or a restart.
const catchUp = time.Hour

// never is the warm of a detector that hasn't been told when it may raise signals.
var never = time.Unix(1<<40, 0)

// New returns a detector, which learns until Warm says from when it may raise signals.
func New(o Options) (*Detector, error) {
	if o.Step <= 0 {
		o.Step = time.Minute
	}
	o.KnownDays = min(cmp.Or(o.KnownDays, 7), 3650)
	o.CloseAfter = cmp.Or(o.CloseAfter, 30*time.Minute)
	def := config.DefaultDetect().Traces.Open
	o.Open.SustainedFor = cmp.Or(o.Open.SustainedFor, def.SustainedFor)
	o.Open.MinMinutes = cmp.Or(o.Open.MinMinutes, def.MinMinutes)
	d := &Detector{o: o, known: map[string]int32{}, open: map[string]*openSignal{}, warm: never}
	d.days = int32(o.KnownDays) //nolint:gosec // at most 3650
	names := make([]string, 0, len(o.Masks))
	for n := range o.Masks {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		re, err := regexp.Compile(o.Masks[n])
		if err != nil {
			return nil, fmt.Errorf("traces: mask %s: %w", n, err)
		}
		d.masks = append(d.masks, mask{name: n, re: re})
	}
	d.query = Query(o.Mapping)
	return d, nil
}

// Query is the TraceQL metrics query the detector runs: the error spans with no error span below them, counted by
// the traces source's entity attributes, span name and status message.
func Query(m inventory.Mapping) string {
	by := []string{}
	for _, a := range m.AllLabels(inventory.SourceTraces) {
		by = append(by, "resource."+a)
	}
	if !slices.Contains(by, "resource.service.name") {
		by = append(by, "resource.service.name")
	}
	by = append(by, "name", "span:statusMessage")
	return "{ status = error } !<< { status = error } | count_over_time() by (" + strings.Join(by, ", ") + ")"
}

// Warm sets from when new patterns raise signals; before it, they're only learned. Learn and Restore set it to where
// the evaluations go on from.
func (d *Detector) Warm(t time.Time) { d.warm = t }

// Learn reads from to to and learns the patterns seen, raising nothing: what a first start does with the history the
// backend holds. Whole hours are read a day at a time, an hour a count, and the hour under way at the step, so
// evaluations go on from to with nothing left out between.
func (d *Detector) Learn(ctx context.Context, from, to time.Time) error {
	hour, end := to.Truncate(time.Hour), to.Truncate(d.o.Step)
	for start := from.Truncate(time.Hour); start.Before(hour); start = start.Add(24 * time.Hour) {
		dayEnd := start.Add(24 * time.Hour)
		if dayEnd.After(hour) {
			dayEnd = hour
		}
		if err := d.learn(ctx, start, dayEnd, time.Hour); err != nil {
			return err
		}
	}
	if end.After(hour) {
		if err := d.learn(ctx, hour, end, d.o.Step); err != nil {
			return err
		}
	}
	d.read, d.warm = end, end
	return nil
}

func (d *Detector) learn(ctx context.Context, start, end time.Time, step time.Duration) error {
	series, err := d.o.Source.Metrics(ctx, d.query, start, end, step)
	if err != nil {
		return err
	}
	for _, s := range series {
		p := d.patternOf(s.Labels)
		if p.ignored {
			continue
		}
		for _, pt := range s.Points {
			if pt.V > 0 {
				d.see(p.key, pt.T.Add(-step))
			}
		}
	}
	return nil
}

// Result is one evaluation's signals.
type Result struct {
	Opened, Closed []detect.Signal
	Errors         []error
}

// Evaluate reads the error spans of the whole steps up to to that no evaluation has read, and returns the signals that
// opened, as new patterns appeared, and those that closed, their patterns quiet for CloseAfter. A signal whose error
// lasts, as Options.Open has it, is among the opened again, without JoinOnly.
//
// The live loop's windows are some milliseconds more or less than a step, and a read can fail, so the detector goes
// on from where it last read to rather than from from, which is where only the first evaluation starts; it goes back
// catchUp at most. Tempo's count at a time covers the step that ends then, and it needs a range longer than a moment,
// so the first count of an answer is the step before, already read, and is left out. A count is dated to its step's
// start, when the errors were.
func (d *Detector) Evaluate(ctx context.Context, from, to time.Time) Result {
	var res Result
	for _, key := range d.again {
		if o := d.open[key]; o != nil {
			res.Opened = append(res.Opened, o.sig)
		}
	}
	d.again = nil
	start, end := from.Truncate(d.o.Step), to.Truncate(d.o.Step)
	if !d.read.IsZero() {
		if oldest := start.Add(-catchUp); d.read.Before(oldest) {
			start = oldest
		} else {
			start = d.read
		}
	}
	var series []query.TraceSeries
	if end.After(start) {
		var err error
		if series, err = d.o.Source.Metrics(ctx, d.query, start, end, d.o.Step); err != nil {
			d.stats.Failed++
			res.Errors = append(res.Errors, &detect.ReadError{Part: "traces", Err: err})
			return res
		}
		d.read = end
	}
	type hit struct {
		t      time.Time
		n      float64
		p      pattern
		ent    inventory.Entity
		traces []string
	}
	var hits []hit
	for _, s := range series {
		p := d.patternOf(s.Labels)
		ent := d.o.Mapping.Resolve(inventory.SourceTraces, attributes(s.Labels))
		examples := s.TraceIDs // go with the series' first count
		for _, pt := range s.Points {
			if pt.V <= 0 || !pt.T.After(start) || pt.T.After(end) {
				continue
			}
			hits = append(hits, hit{t: pt.T.Add(-d.o.Step), n: pt.V, p: p, ent: ent, traces: examples})
			examples = nil
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].t.Before(hits[j].t) })
	searches := 0
	for _, h := range hits {
		o := d.open[h.p.key]
		if o != nil && h.t.Sub(o.last) >= d.o.CloseAfter {
			// A window of many steps, as a replay's, holds the quiet that ended the signal and what came after it.
			d.close(h.p.key, o, &res)
			o = nil
		}
		if o != nil {
			if !minuteOf(h.t).Equal(minuteOf(o.last)) {
				o.minutes++
			}
			o.last, o.spans = h.t, o.spans+int(h.n)
			if !slices.Contains(o.names, h.p.name) {
				o.names = append(o.names, h.p.name)
			}
			o.sig.Examples = mergeExamples(o.sig.Examples, h.traces)
			o.sig.Value, o.sig.Score = float64(o.spans), float64(o.spans)
			o.sig.Summary = summary(h.p, o)
			d.see(h.p.key, h.t)
			d.promote(ctx, o, h.t, &res)
			continue
		}
		isNew := d.isNew(h.p.key, h.t)
		d.see(h.p.key, h.t)
		if !isNew {
			continue
		}
		if h.p.ignored || h.t.Before(d.warm) {
			d.stats.Learned++
			continue
		}
		o = d.raise(h.p, h.ent, h.t, int(h.n), h.traces)
		if len(o.sig.Examples) == 0 && searches < maxSearches {
			searches++
			o.sig.Examples = d.examples(ctx, h.p, h.t)
		}
		d.open[h.p.key] = o
		d.stats.New++
		res.Opened = append(res.Opened, o.sig)
		if d.o.Log != nil {
			d.o.Log.InfoContext(ctx, "trace error new", "id", o.sig.ID, "service", h.p.service, "span", h.p.name, "message", h.p.message, "spans", int(h.n))
		}
		d.promote(ctx, o, h.t, &res)
	}
	for key, o := range d.open {
		if to.Sub(o.last) >= d.o.CloseAfter {
			d.close(key, o, &res)
		}
	}
	slices.SortFunc(res.Closed, func(a, b detect.Signal) int { return strings.Compare(a.ID, b.ID) })
	d.forget(to)
	return res
}

// close ends the signal o, open under key, at its pattern's last error span.
func (d *Detector) close(key string, o *openSignal, res *Result) {
	o.sig.End = o.last.Add(d.o.Step)
	res.Closed = append(res.Closed, o.sig)
	delete(d.open, key)
}

// promote lets o, which has just failed at t, open a candidate of its own once its error lasts, unless the rule is off
// or the day's cap was reached.
func (d *Detector) promote(ctx context.Context, o *openSignal, t time.Time, res *Result) {
	if o.lasting != "" || o.minutes < d.o.Open.MinMinutes || t.Sub(o.sig.Start) < time.Duration(d.o.Open.SustainedFor) {
		return
	}
	d.promotions = slices.DeleteFunc(d.promotions, func(p time.Time) bool { return t.Sub(p) >= 24*time.Hour })
	switch {
	case !d.o.Open.Enabled:
		o.lasting = LastingOff
		d.stats.Off++
	case d.besideAnother(o):
		o.lasting = LastingSameService
		d.stats.SameService++
	case d.o.Open.MaxPerDay > 0 && len(d.promotions) >= d.o.Open.MaxPerDay:
		o.lasting = LastingCapped
		d.stats.Capped++
	default:
		o.lasting = LastingOpen
		d.stats.Open++
		d.promotions = append(d.promotions, t)
	}
	if d.o.Log != nil {
		d.o.Log.InfoContext(ctx, "trace error lasting", "outcome", o.lasting, "id", o.sig.ID, "service", o.sig.Labels["service.name"],
			"span", o.sig.Labels["span"], "message", o.sig.Labels["status_message"], "since", o.sig.Start.UTC(), "minutes", o.minutes, "spans", o.spans)
	}
	if o.lasting == LastingOff || o.lasting == LastingCapped {
		return
	}
	o.sig.JoinOnly = false
	// One that opened within the same evaluation is sent once.
	if i := slices.IndexFunc(res.Opened, func(s detect.Signal) bool { return s.Key() == o.sig.Key() }); i >= 0 {
		res.Opened[i] = o.sig
	} else {
		res.Opened = append(res.Opened, o.sig)
	}
}

// besideAnother reports whether another open signal of o's service may open a candidate already: correlation puts two
// of one workload in the same candidate for as long as it's open. Without a workload they may land in two.
func (d *Detector) besideAnother(o *openSignal) bool {
	if o.sig.Entity.Workload.Value == "" {
		return false
	}
	for _, x := range d.open {
		if x != o && !x.sig.JoinOnly && x.sig.Entity == o.sig.Entity && o.last.Sub(x.last) < d.o.CloseAfter {
			return true
		}
	}
	return false
}

func minuteOf(t time.Time) time.Time { return t.Truncate(time.Minute) }

// Active returns the signals open now.
func (d *Detector) Active() []detect.Signal {
	out := make([]detect.Signal, 0, len(d.open))
	for _, o := range d.open {
		out = append(out, o.sig)
	}
	slices.SortFunc(out, func(a, b detect.Signal) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Stats returns what the detector did since the start, and the patterns known now.
func (d *Detector) Stats() (Stats, int) { return d.stats, len(d.known) }

// State is what the detector keeps between runs: the day each pattern was last seen, by key, how far it had read, from
// when it raises signals, while it's still only learning, the signals open, and when those of the last day that may
// open a candidate got to, for the cap.
type State struct {
	Known      map[string]int32 `json:"known"`
	Read       time.Time        `json:"read,omitzero"`
	Warm       time.Time        `json:"warm,omitzero"`
	Open       []OpenState      `json:"open,omitempty"`
	Promotions []time.Time      `json:"promotions,omitempty"`
}

// OpenState is a signal open between runs: its pattern's key, when it last failed, and what's counted of it.
type OpenState struct {
	Key     string        `json:"key"`
	Signal  detect.Signal `json:"signal"`
	Last    time.Time     `json:"last"`
	Spans   int           `json:"spans"`
	Minutes int           `json:"minutes"`
	Names   []string      `json:"names,omitempty"`
	Lasting string        `json:"lasting,omitempty"`
}

// State returns what the detector keeps between runs.
func (d *Detector) State() State {
	s := State{Known: make(map[string]int32, len(d.known)), Read: d.read, Promotions: slices.Clone(d.promotions)}
	for k, v := range d.known {
		s.Known[k] = v
	}
	for k, o := range d.open {
		s.Open = append(s.Open, OpenState{Key: k, Signal: o.sig, Last: o.last, Spans: o.spans, Minutes: o.minutes, Names: slices.Clone(o.names), Lasting: o.lasting})
	}
	slices.SortFunc(s.Open, func(a, b OpenState) int { return strings.Compare(a.Key, b.Key) })
	if d.warm.After(d.read) && !d.warm.Equal(never) {
		s.Warm = d.warm
	}
	return s
}

// Restore puts back what an earlier run knew, before the first evaluation, leaving out what's past the days known. The
// evaluations go on from where that run had read to, so what failed first while Detective restarted is new; a run that
// was still learning goes on learning until it would have. The signals open then go on, and the first evaluation ends
// those that have been quiet since; KeepActive says which of them a candidate holds.
func (d *Detector) Restore(s State, now time.Time) {
	if !s.Read.After(now) {
		d.read = s.Read.Truncate(d.o.Step)
	}
	d.warm = d.read
	if s.Warm.After(d.warm) {
		d.warm = s.Warm
	}
	for k, v := range s.Known {
		if dayOf(now)-v <= d.days {
			d.known[k] = max(d.known[k], v)
		}
	}
	for _, p := range s.Promotions {
		if !p.After(now) {
			d.promotions = append(d.promotions, p)
		}
	}
	for _, x := range s.Open {
		o := &openSignal{sig: x.Signal, last: x.Last, spans: x.Spans, minutes: x.Minutes, names: slices.Clone(x.Names), lasting: x.Lasting}
		if o.lasting == LastingOff {
			o.lasting = "" // the rule may be on now
		}
		d.open[x.Key] = o
		d.again = append(d.again, x.Key)
	}
}

// KeepActive returns the signals an earlier run had open that keep says are in a candidate, which goes on with them.
// The next evaluation sends the others again as opened: nothing else holds them after a restart, and they may still
// join a candidate or open one.
func (d *Detector) KeepActive(keep func(detect.Signal) bool) []detect.Signal {
	var kept []detect.Signal
	d.again = slices.DeleteFunc(d.again, func(key string) bool {
		if o := d.open[key]; o != nil && keep(o.sig) {
			kept = append(kept, o.sig)
			return true
		}
		return false
	})
	return kept
}

func (d *Detector) isNew(key string, t time.Time) bool {
	last, ok := d.known[key]
	return !ok || dayOf(t)-last > d.days
}

func (d *Detector) see(key string, t time.Time) { d.known[key] = max(d.known[key], dayOf(t)) }

// forget lets go of the patterns past the days known.
func (d *Detector) forget(now time.Time) {
	for k, v := range d.known {
		if dayOf(now)-v > d.days {
			delete(d.known, k)
		}
	}
}

func (d *Detector) raise(p pattern, ent inventory.Entity, t time.Time, spans int, traces []string) *openSignal {
	id := DetectorName + "/" + KindNew + "/" + p.id + "/" + ent.String()
	labels := map[string]string{"service.name": p.service, "span": p.name}
	if p.message != "" {
		labels["status_message"] = p.message
	}
	o := &openSignal{last: t, spans: spans, minutes: 1, names: []string{p.name}, sig: detect.Signal{
		ID: id, Detector: DetectorName, Name: KindNew + "/" + p.id, Entity: ent, Labels: labels, Start: t,
		Value: float64(spans), Score: float64(spans), Source: inventory.SourceTraces,
		Query: p.query, Examples: mergeExamples(nil, traces), JoinOnly: true,
	}}
	o.sig.Summary = summary(p, o)
	return o
}

// examples searches for traces of the pattern around t, when its counts came without exemplars.
func (d *Detector) examples(ctx context.Context, p pattern, t time.Time) []string {
	hits, err := d.o.Source.Search(ctx, p.query, t.Add(-d.o.Step), t.Add(d.o.Step), maxExamples)
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.TraceID)
	}
	return mergeExamples(nil, ids)
}

func mergeExamples(have, more []string) []string {
	for _, id := range more {
		if len(have) >= maxExamples {
			break
		}
		if id != "" && !slices.Contains(have, id) {
			have = append(have, id)
		}
	}
	return have
}

// summary says what fails, how much and when: a signal stays open for a while after its last error, so without the
// times a moment's failure would read as one going on.
func summary(p pattern, o *openSignal) string {
	what := "failing"
	if p.message != "" {
		what = fmt.Sprintf("failing with %q", p.message)
	}
	spans := fmt.Sprintf("%d error spans", o.spans)
	if o.spans == 1 {
		spans = "1 error span"
	}
	from, to := minuteOf(o.sig.Start).UTC(), minuteOf(o.last).UTC()
	when := "at " + from.Format("15:04 UTC")
	if o.minutes > 1 {
		layout := "15:04"
		if dayOf(from) != dayOf(to) {
			layout = "2006-01-02 15:04"
		}
		when = fmt.Sprintf("in %d separate minutes from %s to %s UTC", o.minutes, from.Format(layout), to.Format(layout))
	}
	return fmt.Sprintf("new error on %s: %s %s (%s %s, none in the days before)", o.sig.Entity, p.name, what, spans, when)
}

// pattern is an error pattern: a service's failing span, its name and message reduced.
type pattern struct {
	key, id                string
	service, name, message string
	ignored                bool
	// query is the TraceQL selecting the pattern's spans, with the first name and message seen as they are.
	query string
}

// patternOf reduces a series' labels to its pattern: keyed on the service and the message, or the span name when
// the message is empty, so one cause on many operations is one pattern.
func (d *Detector) patternOf(labels map[string]string) pattern {
	service := labels["resource.service.name"]
	rawName := cmp.Or(labels["name"], labels["span:name"])
	rawMessage := cmp.Or(labels["statusMessage"], labels["span:statusMessage"])
	p := pattern{service: service, name: d.reduceName(rawName), message: d.reduceMessage(rawMessage)}
	p.ignored = slices.Contains(d.o.Ignore, service)
	key := service + "\x00m\x00" + p.message
	if p.message == "" {
		key = service + "\x00s\x00" + p.name
	}
	p.key = key
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	p.id = fmt.Sprintf("%016x", h.Sum64())[:12]
	p.query = fmt.Sprintf("{ resource.service.name = %q && status = error && name = %q }", service, rawName)
	return p
}

// pathIDRE finds a URL path's opaque segments, such as tokens and long IDs, which logmine's masks leave; pathNameRE, a
// file's or host's name in a path, after its first segment; ulidRE, a ULID, such as a storage block's ID, which reads
// as a word to logmine's masks. (Log templates need no mask for one: a token that varies is a wildcard in them.)
var (
	pathIDRE   = regexp.MustCompile(`/[A-Za-z0-9_\-.~%]{20,}(/|$)`)
	pathNameRE = regexp.MustCompile(`(/[^/\s]+)/[^/.\s][^/\s]*\.[^/\s]*`)
	ulidRE     = regexp.MustCompile(`\b[0-7][0-9A-HJKMNP-TV-Z]{25}\b`)
)

// reduceMessage masks what varies in a status message: the masks of your own first, then logmine's, a path whole, as
// it's mostly a file's, then a path's opaque segments.
func (d *Detector) reduceMessage(s string) string { return maskPathIDs(logmine.Mask(d.maskIDs(s))) }

// reduceName masks what varies in a span name. Its path says which operation failed, so it's kept but for what varies
// in it: IDs, and the names of files and hosts.
func (d *Detector) reduceName(s string) string {
	s = maskPathIDs(logmine.MaskInPaths(d.maskIDs(s)))
	for range 3 { // a match takes the segment before, so a pass can leave the name after another
		s = pathNameRE.ReplaceAllString(s, "$1/<NAME>")
	}
	return sameSegments(s)
}

// sameSegments makes a path's masked segments all alike: one route's ID is a number in one request, and hex or a token
// in the next, which would each be a pattern. A mask of your own keeps its name, as it says what it matches.
func sameSegments(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts[1:] {
		switch p {
		case "<ID>", "<NAME>", "<NUM>", "<HEX>", "<UUID>", "<IP>", "<TS>", "<EMAIL>":
			parts[i+1] = logmine.Wildcard
		}
	}
	return strings.Join(parts, "/")
}

// maskIDs replaces what your own masks match, then ULIDs.
func (d *Detector) maskIDs(s string) string { return ulidRE.ReplaceAllString(d.maskOwn(s), "<ID>") }

func (d *Detector) maskOwn(s string) string {
	for _, m := range d.masks {
		s = m.re.ReplaceAllString(s, "<"+m.name+">")
	}
	return s
}

func maskPathIDs(s string) string {
	for range 3 { // adjacent segments share a slash, so a pass takes every other one
		s = pathIDRE.ReplaceAllString(s, "/<ID>$1")
	}
	return strings.TrimSpace(s)
}

// attributes are a series' resource attributes without their scope, as the entity mapping names them.
func attributes(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if a, ok := strings.CutPrefix(k, "resource."); ok {
			out[a] = v
		}
	}
	return out
}

func dayOf(t time.Time) int32 { return int32(t.Unix() / 86400) } //nolint:gosec // days since the epoch fit an int32
