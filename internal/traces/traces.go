// Package traces finds new kinds of error in traces: an error pattern, a service's failing operation and its message,
// that the service hasn't shown in the last days. Each evaluation one TraceQL metrics query counts the error spans
// where failures start (those with no error span below them, so one failure is one pattern rather than a chain of
// parents failing with it), by service and the traces source's other entity attributes, span name and status
// message. Names and messages are reduced to patterns, as log lines are to templates; the patterns a service has
// shown are kept for the days known, in the store between runs, as the backend may keep traces for less.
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
	// JoinOnly has the signals only join other detectors' candidates, as evidence.
	JoinOnly bool
	Log      *slog.Logger
}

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
	read  time.Time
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
	// spans counts the pattern's error spans while the signal is open; names, its span names seen.
	spans int
	names []string
}

// Stats count what the detector did since the start.
type Stats struct {
	// New counts the signals raised, Learned the patterns first seen without one (while warming up, or of an ignored
	// service), and Failed the reads that failed.
	New, Learned, Failed int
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
// opened, as new patterns appeared, and those that closed, their patterns quiet for CloseAfter.
//
// The live loop's windows are some milliseconds more or less than a step, and a read can fail, so the detector goes
// on from where it last read to rather than from from, which is where only the first evaluation starts; it goes back
// catchUp at most. Tempo's count at a time covers the step that ends then, and it needs a range longer than a moment,
// so the first count of an answer is the step before, already read, and is left out. A count is dated to its step's
// start, when the errors were.
func (d *Detector) Evaluate(ctx context.Context, from, to time.Time) Result {
	var res Result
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
		if o := d.open[h.p.key]; o != nil {
			o.last, o.spans = h.t, o.spans+int(h.n)
			if !slices.Contains(o.names, h.p.name) {
				o.names = append(o.names, h.p.name)
			}
			o.sig.Examples = mergeExamples(o.sig.Examples, h.traces)
			o.sig.Value, o.sig.Score = float64(o.spans), float64(o.spans)
			o.sig.Summary = summary(h.p, o.sig.Entity, o.spans, o.sig.Start, d.o.Step)
			d.see(h.p.key, h.t)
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
		o := d.raise(h.p, h.ent, h.t, int(h.n), h.traces)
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
	}
	for key, o := range d.open {
		if to.Sub(o.last) >= d.o.CloseAfter {
			o.sig.End = o.last.Add(d.o.Step)
			res.Closed = append(res.Closed, o.sig)
			delete(d.open, key)
		}
	}
	slices.SortFunc(res.Closed, func(a, b detect.Signal) int { return strings.Compare(a.ID, b.ID) })
	d.forget(to)
	return res
}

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

// State is what the detector keeps between runs: the day each pattern was last seen, by key, how far it had read, and
// from when it raises signals, while it's still only learning.
type State struct {
	Known map[string]int32 `json:"known"`
	Read  time.Time        `json:"read,omitzero"`
	Warm  time.Time        `json:"warm,omitzero"`
}

// State returns what the detector keeps between runs.
func (d *Detector) State() State {
	s := State{Known: make(map[string]int32, len(d.known)), Read: d.read}
	for k, v := range d.known {
		s.Known[k] = v
	}
	if d.warm.After(d.read) && !d.warm.Equal(never) {
		s.Warm = d.warm
	}
	return s
}

// Restore puts back what an earlier run knew, before the first evaluation, leaving out what's past the days known. The
// evaluations go on from where that run had read to, so what failed first while Detective restarted is new; a run that
// was still learning goes on learning until it would have.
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
	sig := detect.Signal{
		ID: id, Detector: DetectorName, Name: KindNew + "/" + p.id, Entity: ent, Labels: labels, Start: t,
		Value: float64(spans), Score: float64(spans), Summary: summary(p, ent, spans, t, d.o.Step), Source: "traces",
		Query: p.query, Examples: mergeExamples(nil, traces), JoinOnly: d.o.JoinOnly,
	}
	return &openSignal{sig: sig, last: t, spans: spans, names: []string{p.name}}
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

func summary(p pattern, ent inventory.Entity, spans int, since time.Time, step time.Duration) string {
	what := "failing"
	if p.message != "" {
		what = fmt.Sprintf("failing with %q", p.message)
	}
	plural := "s"
	if spans == 1 {
		plural = ""
	}
	return fmt.Sprintf("new error on %s: %s %s (%d error span%s since %s, none in the days before)", ent, p.name, what, spans, plural,
		since.Truncate(step).UTC().Format("15:04 UTC"))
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
