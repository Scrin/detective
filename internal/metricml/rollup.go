package metricml

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
)

// DetectorName is the detector metricml's signals carry.
const DetectorName = "metricml"

// RollupConfig is when an entity's anomalous series of one family make a signal.
type RollupConfig struct {
	// Share of the family's scored series anomalous at once opens a signal, with at least MinAnomalous of them: at
	// least 2, so one series of a small family, which is a large share of it, must meet the conditions below.
	Share        float64
	MinAnomalous int
	// Hold is how long the family must keep meeting the share's or a lone series' conditions before its signal
	// opens, so short flaps don't open signals; the signal starts when its series became anomalous all the same.
	Hold time.Duration
	// One series anomalous for EscapeAfter at EscapeRatio or more opens a signal on its own, so a lone series in a
	// big family isn't drowned, when it's been seen for Established and isn't constant.
	EscapeAfter time.Duration
	EscapeRatio float64
	Established time.Duration
	// CloseAfter is how long the family must not meet those conditions before its signal ends.
	CloseAfter time.Duration
	// JoinOnly marks the signals as ones that only join other detectors' candidates (detect.Signal.JoinOnly).
	JoinOnly bool
}

// DefaultRollup returns the starting values, to be tuned on real data.
func DefaultRollup() RollupConfig {
	return RollupConfig{Share: 0.3, MinAnomalous: 2, EscapeAfter: 10 * time.Minute, EscapeRatio: 4, Established: 24 * time.Hour, CloseAfter: 10 * time.Minute}
}

// Rollup turns groups into signals, one per entity and family while it's anomalous.
type Rollup struct {
	cfg  RollupConfig
	open map[string]*openSignal
	// pending is since when each group not yet open has met its conditions, for Hold.
	pending map[string]time.Time
}

type openSignal struct {
	sig        detect.Signal
	lastActive time.Time
}

// NewRollup returns a rollup with cfg.
func NewRollup(cfg RollupConfig) *Rollup {
	return &Rollup{cfg: cfg, open: map[string]*openSignal{}, pending: map[string]time.Time{}}
}

// Why says what opened a signal: enough of the family's series at once, or one series long and far enough.
const (
	WhyShare     = "share"
	WhySustained = "sustained"
)

// Step takes the groups at t and returns the signals that opened and closed.
func (r *Rollup) Step(t time.Time, groups []Group) (opened, closed []detect.Signal) {
	meeting := map[string]bool{}
	for _, g := range groups {
		if len(g.Anomalous) == 0 {
			continue // nothing to open or keep open; an open signal closes by its last active time below
		}
		id := signalID(g)
		why := r.opens(t, g)
		if o := r.open[id]; o != nil {
			// A signal stays open while its family still meets the conditions that opened one, not while any of its
			// series is anomalous, which in a big family is nearly always.
			if why != "" {
				o.lastActive = t
				if w := g.Anomalous[0]; w.Ratio > o.sig.Score {
					o.sig.Score, o.sig.Value = w.Ratio, w.X
				}
				o.sig.Series = notes(g)
			}
			continue
		}
		if why == "" {
			continue
		}
		meeting[id] = true
		since, ok := r.pending[id]
		if !ok {
			since = t
			r.pending[id] = t
		}
		if t.Sub(since) < r.cfg.Hold {
			continue
		}
		delete(r.pending, id)
		sig := newSignal(t, id, g, why)
		sig.JoinOnly = r.cfg.JoinOnly
		r.open[id] = &openSignal{sig: sig, lastActive: t}
		opened = append(opened, sig)
	}
	for id := range r.pending {
		if !meeting[id] {
			delete(r.pending, id)
		}
	}
	ids := make([]string, 0, len(r.open))
	for id := range r.open {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		o := r.open[id]
		if t.Sub(o.lastActive) >= r.cfg.CloseAfter {
			o.sig.End = o.lastActive
			closed = append(closed, o.sig)
			delete(r.open, id)
		}
	}
	return opened, closed
}

// opens says why g opens a signal at t, or "" when it doesn't.
func (r *Rollup) opens(t time.Time, g Group) string { return meets(r.cfg, t, g) }

// meets says why g meets cfg's conditions at t, or "" when it doesn't.
func meets(cfg RollupConfig, t time.Time, g Group) string {
	n := len(g.Anomalous)
	if n == 0 {
		return ""
	}
	if n >= cfg.MinAnomalous && float64(n) >= cfg.Share*float64(g.Scored) {
		return WhyShare
	}
	for _, s := range g.Anomalous {
		if t.Sub(s.Since) >= cfg.EscapeAfter && s.Ratio >= cfg.EscapeRatio && s.Established >= cfg.Established && !s.Constant {
			return WhySustained
		}
	}
	return ""
}

// Tiers raises signals in two tiers. The join rollup's signals only join other detectors' candidates, as evidence;
// one whose family also meets the open conditions for their hold is promoted: sent again without JoinOnly, so it may
// open a candidate of its own. At most cap a day are promoted; the rest stay join-only. Some aren't promoted at all,
// and only join others' candidates: those of a family that only joins (JoinOnly), those that began just after a
// change on their entity (AfterChange), which belong to the change, and those of a family habitual on its entity, its
// signals active there on habitual of the habitualWindow days before: anomalous that often, it's part of the entity's
// ordinary life there.
type Tiers struct {
	join     *Rollup
	open     RollupConfig
	cap      int
	habitual int
	joinOnly func(family string) bool
	change   ChangeFinder
	// seen is the days, numbered from the epoch in UTC, each family's signal was active on its entity, by the
	// signal's ID: the last habitualWindow of them and today.
	seen map[string][]int32
	// pending is since when each open signal's family has met the open conditions; promoted and capped, the
	// signals promoted and those the cap held back, by ID; held, those held back for good, with why (a Hold's
	// reason); promotions, when each promotion of the last day was.
	pending    map[string]time.Time
	promoted   map[string]bool
	capped     map[string]bool
	held       map[string]string
	promotions []time.Time
	stats      TierStats
	// restoredAt is when Restore put back an earlier run's promoted and capped signals: those that haven't opened
	// again by restoreGrace after it are forgotten, as their episodes ended while nothing watched.
	restoredAt time.Time
	// last is the time of the last Step.
	last time.Time
}

// restoreGrace is how long a signal an earlier run promoted or capped has to open again after a restart to stay so:
// long enough for the rollup to raise it again from the series as they stood at the stop.
const restoreGrace = time.Hour

// habitualWindow is the days before today a family's signals are counted over, to tell whether it's habitual.
const habitualWindow = 7

// TierState is where the tiers' daily cap stands, for a restart to carry on from: when each promotion of the last day
// was, the open signals promoted, those the cap held back, those held back as habitual and those held back for
// another reason, with it, and the days each family's signals were active, by signal ID.
type TierState struct {
	Promotions []time.Time        `json:"promotions"`
	Promoted   []string           `json:"promoted,omitempty"`
	Capped     []string           `json:"capped,omitempty"`
	Habitual   []string           `json:"habitual,omitempty"`
	Held       map[string]string  `json:"held,omitempty"`
	Seen       map[string][]int32 `json:"seen,omitempty"`
}

// State returns where the tiers' cap stands.
func (ts *Tiers) State() TierState {
	s := TierState{Promotions: slices.Clone(ts.promotions)}
	for id := range ts.promoted {
		s.Promoted = append(s.Promoted, id)
	}
	for id := range ts.capped {
		s.Capped = append(s.Capped, id)
	}
	for id, why := range ts.held {
		if why == HoldHabitual {
			s.Habitual = append(s.Habitual, id)
			continue
		}
		if s.Held == nil {
			s.Held = map[string]string{}
		}
		s.Held[id] = why
	}
	if len(ts.seen) > 0 {
		s.Seen = make(map[string][]int32, len(ts.seen))
		for id, days := range ts.seen {
			s.Seen[id] = slices.Clone(days)
		}
	}
	slices.Sort(s.Promoted)
	slices.Sort(s.Capped)
	slices.Sort(s.Habitual)
	return s
}

// Restore puts back where an earlier run's cap stood, before the first Step, so a restart neither promotes again
// what it promoted nor lets through what its cap held back: the promotions of the day before now count against the
// cap, a promoted signal that opens again is sent as promoted without counting, and a capped one stays join-only.
func (ts *Tiers) Restore(s TierState, now time.Time) {
	cut := now.Add(-24 * time.Hour)
	for _, p := range s.Promotions {
		if !p.Before(cut) && !p.After(now) {
			ts.promotions = append(ts.promotions, p)
		}
	}
	slices.SortFunc(ts.promotions, time.Time.Compare)
	for _, id := range s.Promoted {
		ts.promoted[id] = true
	}
	for _, id := range s.Capped {
		ts.capped[id] = true
	}
	for _, id := range s.Habitual {
		ts.held[id] = HoldHabitual
	}
	for id, why := range s.Held {
		ts.held[id] = why
	}
	today := dayOf(now)
	for id, days := range s.Seen {
		days = slices.DeleteFunc(slices.Clone(days), func(d int32) bool { return d < today-habitualWindow || d > today })
		if len(days) > 0 {
			ts.seen[id] = days
		}
	}
	ts.restoredAt = now
}

// Habitual sets the days of the last habitualWindow a family's signals must have been active on its entity for the
// family to count as habitual there, and not be promoted; 0, the default, turns it off. It returns ts.
func (ts *Tiers) Habitual(days int) *Tiers {
	ts.habitual = days
	return ts
}

// JoinOnly sets the families whose signals only join others' candidates, never promoted: those match reports; nil,
// the default, is none. It returns ts.
func (ts *Tiers) JoinOnly(match func(family string) bool) *Tiers {
	ts.joinOnly = match
	return ts
}

// FamilyMatcher returns whether a family's name matches one of patterns, each a regular expression matched against
// the whole name, as PromQL's =~ matches; nil for no patterns. It's what Tiers.JoinOnly takes.
func FamilyMatcher(patterns []string) (func(family string) bool, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	alts := make([]string, len(patterns))
	for i, p := range patterns {
		if _, err := regexp.Compile(p); err != nil {
			return nil, fmt.Errorf("%q: %w", p, err)
		}
		alts[i] = "(?:" + p + ")"
	}
	re := regexp.MustCompile("^(?:" + strings.Join(alts, "|") + ")$")
	return re.MatchString, nil
}

// ChangeFinder returns a change recorded on e, or on its host itself, from from to to, if there's one.
type ChangeFinder func(e inventory.Entity, from, to time.Time) (detect.Change, bool)

// A signal that began from ChangeLead after a change on its entity to ChangeSlack before it isn't promoted
// (AfterChange): the change explains it. The slack is for a change timed a little late, as a restart seen at the
// first scrape after it.
const (
	ChangeLead  = 15 * time.Minute
	ChangeSlack = 5 * time.Minute
	// changeMargin is for conditions met a little later than they could be: a hold that lapsed and began again.
	changeMargin = 30 * time.Minute
)

// ChangeReach is how old the change a signal followed may be when c, as the open tier's conditions, promotes the
// signal: whoever finds changes for AfterChange keeps them that long.
func (c RollupConfig) ChangeReach() time.Duration {
	return ChangeLead + c.EscapeAfter + c.Hold + changeMargin
}

// AfterChange sets where the tiers find the changes recorded on an entity, to hold back the signals that began just
// after one: a deploy's restart shifts its workload's series, and their signals belong to the change. Nil, the
// default, finds none. It returns ts.
func (ts *Tiers) AfterChange(find ChangeFinder) *Tiers {
	ts.change = find
	return ts
}

// dayOf is t's day, numbered from the epoch in UTC.
func dayOf(t time.Time) int32 { return int32(t.Unix() / 86400) } //nolint:gosec // days since the epoch fit an int32

// habitualDays is how many of the habitualWindow days before t's the signal id's family was active on, and whether
// that makes it habitual.
func (ts *Tiers) habitualDays(id string, t time.Time) (int, bool) {
	if ts.habitual <= 0 {
		return 0, false
	}
	today, n := dayOf(t), 0
	for _, d := range ts.seen[id] {
		if d >= today-habitualWindow && d < today {
			n++
		}
	}
	return n, n >= ts.habitual
}

// see records that the open signals were active at t, and forgets the days past the window.
func (ts *Tiers) see(t time.Time) {
	if ts.habitual <= 0 {
		return
	}
	today := dayOf(t)
	for id := range ts.join.open {
		days := ts.seen[id]
		if n := len(days); n > 0 && days[n-1] == today {
			continue
		}
		days = slices.DeleteFunc(days, func(d int32) bool { return d < today-habitualWindow })
		ts.seen[id] = append(days, today)
	}
}

// TierStats count what the tiers did.
type TierStats struct {
	// Opened counts the join tier's signals, Promoted those promoted, Capped those the cap held back, Habitual those
	// held back as their family's habitual on its entity, JoinOnly those of a family that only joins, and Changed
	// those that began just after a change on their entity.
	Opened, Promoted, Capped, Habitual, JoinOnly, Changed int
	// HabitualFamilies counts the families habitual now, each on its entity.
	HabitualFamilies int
	// Open and OpenPromoted are the signals open now, and those of them promoted.
	Open, OpenPromoted int
}

// NewTiers returns tiers with join's and open's conditions, promoting at most capPerDay a day (0: no cap). join's
// CloseAfter ends the signals; open's isn't used.
func NewTiers(join, open RollupConfig, capPerDay int) *Tiers {
	join.JoinOnly = true
	return &Tiers{
		join: NewRollup(join), open: open, cap: capPerDay,
		pending: map[string]time.Time{}, promoted: map[string]bool{}, capped: map[string]bool{}, held: map[string]string{},
		seen: map[string][]int32{},
	}
}

// Why a signal that met the open tier's conditions wasn't promoted, in Hold.
const (
	// HoldJoinOnly: its family only joins (Tiers.JoinOnly).
	HoldJoinOnly = "join_only"
	// HoldChange: it began just after a change on its entity (Tiers.AfterChange).
	HoldChange = "change"
	// HoldHabitual: its family is habitual on its entity.
	HoldHabitual = "habitual"
	// HoldCapped: the day's promotions reached the cap.
	HoldCapped = "capped"
)

// Hold is a signal that met the open tier's conditions and wasn't promoted, and why (HoldJoinOnly, HoldChange,
// HoldHabitual, HoldCapped), with the change, for HoldChange. It still joins other candidates.
type Hold struct {
	Signal detect.Signal
	Reason string
	Change detect.Change
}

// Step takes the groups at t and returns the signals that opened, including those promoted, sent again, those that
// closed, and those held back from promotion.
func (ts *Tiers) Step(t time.Time, groups []Group) (opened, closed []detect.Signal, held []Hold) {
	ts.last = t
	opened, closed = ts.join.Step(t, groups)
	ts.stats.Opened += len(opened)
	for _, c := range closed {
		delete(ts.pending, c.ID)
		delete(ts.promoted, c.ID)
		delete(ts.capped, c.ID)
		delete(ts.held, c.ID)
	}
	// A signal of a habitual family says so as it opens, for the evidence it joins.
	for i, s := range opened {
		if n, ok := ts.habitualDays(s.ID, t); ok {
			opened[i].HabitualDays = n
			if o := ts.join.open[s.ID]; o != nil {
				o.sig.HabitualDays = n
			}
		}
	}
	ts.see(t)
	cut := t.Add(-24 * time.Hour)
	ts.promotions = slices.DeleteFunc(ts.promotions, func(p time.Time) bool { return p.Before(cut) })
	// A signal an earlier run promoted, open again after the restart, is sent as promoted, as it was: its candidate
	// goes on, and it doesn't count against the cap again.
	for i, s := range opened {
		if o := ts.join.open[s.ID]; o != nil && ts.promoted[s.ID] {
			o.sig.JoinOnly = false
			opened[i] = o.sig
		}
	}
	if !ts.restoredAt.IsZero() && t.Sub(ts.restoredAt) >= restoreGrace {
		for id := range ts.promoted {
			if ts.join.open[id] == nil {
				delete(ts.promoted, id)
			}
		}
		for id := range ts.capped {
			if ts.join.open[id] == nil {
				delete(ts.capped, id)
			}
		}
		for id := range ts.held {
			if ts.join.open[id] == nil {
				delete(ts.held, id)
			}
		}
		ts.restoredAt = time.Time{}
	}
	for _, g := range groups {
		id := signalID(g)
		o := ts.join.open[id]
		if o == nil || ts.promoted[id] || ts.capped[id] || ts.held[id] != "" {
			continue
		}
		if meets(ts.open, t, g) == "" {
			delete(ts.pending, id)
			continue
		}
		since, ok := ts.pending[id]
		if !ok {
			since = t
			ts.pending[id] = t
		}
		if t.Sub(since) < ts.open.Hold {
			continue
		}
		delete(ts.pending, id)
		if ts.joinOnly != nil && ts.joinOnly(g.Family) {
			ts.held[id] = HoldJoinOnly
			ts.stats.JoinOnly++
			held = append(held, Hold{Signal: o.sig, Reason: HoldJoinOnly})
			continue
		}
		if ts.change != nil {
			if ch, ok := ts.change(o.sig.Entity, o.sig.Start.Add(-ChangeLead), o.sig.Start.Add(ChangeSlack)); ok {
				ts.held[id] = HoldChange
				ts.stats.Changed++
				held = append(held, Hold{Signal: o.sig, Reason: HoldChange, Change: ch})
				continue
			}
		}
		if n, ok := ts.habitualDays(id, t); ok {
			ts.held[id] = HoldHabitual
			ts.stats.Habitual++
			o.sig.HabitualDays = n
			held = append(held, Hold{Signal: o.sig, Reason: HoldHabitual})
			continue
		}
		if ts.cap > 0 && len(ts.promotions) >= ts.cap {
			ts.capped[id] = true
			ts.stats.Capped++
			held = append(held, Hold{Signal: o.sig, Reason: HoldCapped})
			continue
		}
		ts.promoted[id] = true
		ts.promotions = append(ts.promotions, t)
		ts.stats.Promoted++
		o.sig.JoinOnly = false
		// A signal opened and promoted in one step is sent once, as promoted.
		if i := slices.IndexFunc(opened, func(s detect.Signal) bool { return s.ID == id }); i >= 0 {
			opened[i] = o.sig
		} else {
			opened = append(opened, o.sig)
		}
	}
	return opened, closed, held
}

// Active returns the signals open now, as they stand.
func (ts *Tiers) Active() []detect.Signal { return ts.join.Open() }

// Stats returns what the tiers have done.
func (ts *Tiers) Stats() TierStats {
	s := ts.stats
	s.Open = len(ts.join.open)
	for id := range ts.promoted {
		if ts.join.open[id] != nil {
			s.OpenPromoted++
		}
	}
	for id := range ts.seen {
		if _, ok := ts.habitualDays(id, ts.last); ok {
			s.HabitualFamilies++
		}
	}
	return s
}

// Open returns the signals still open.
func (r *Rollup) Open() []detect.Signal {
	out := make([]detect.Signal, 0, len(r.open))
	for _, o := range r.open {
		out = append(out, o.sig)
	}
	slices.SortFunc(out, func(a, b detect.Signal) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func signalID(g Group) string { return DetectorName + "/" + g.Family + "/" + g.Entity.String() }

// newSignal is the signal of g's anomalous series at t, its worst first.
func newSignal(t time.Time, id string, g Group, why string) detect.Signal {
	w := g.Anomalous[0]
	start := w.Since
	shape, level := 0, 0
	for _, s := range g.Anomalous {
		if s.Since.Before(start) {
			start = s.Since
		}
		if s.KMeans {
			shape++
		}
		if s.Level {
			level++
		}
	}
	how := "shape and level"
	switch {
	case level == 0:
		how = "shape"
	case shape == 0:
		how = "level"
	}
	summary := fmt.Sprintf("%d of %d series of %s on %s behave unlike they have lately (%s)", len(g.Anomalous), g.Scored, g.Family, g.Entity, how)
	if why == WhySustained {
		family := g.Family
		if len(w.Name) > 0 {
			family += " (" + nameText(w.Name) + ")"
		}
		summary = fmt.Sprintf("one series of %s on %s has behaved unlike it has lately for %s (%s)", family, g.Entity, t.Sub(w.Since).Round(time.Minute), how)
	}
	return detect.Signal{
		ID: id, Detector: DetectorName, Name: g.Family, Entity: g.Entity, Labels: w.Labels, Start: start,
		Value: w.X, Baseline: (w.Lo + w.Hi) / 2, Score: w.Ratio, Summary: summary, Query: promQL(w.Labels, g.Kind), Source: "metrics",
		Series: notes(g),
	}
}

// maxNotes is how many of a signal's series it describes: the worst.
const maxNotes = 6

// noteValues is how many of a series' newest values its note keeps: an hour at a minute's step.
const noteValues = 60

// notes describes g's anomalous series, worst first, for triage and the web UI.
func notes(g Group) []detect.SeriesNote {
	out := make([]detect.SeriesNote, 0, min(len(g.Anomalous), maxNotes))
	for _, s := range g.Anomalous[:min(len(g.Anomalous), maxNotes)] {
		n := detect.SeriesNote{
			Key: s.Key, Query: promQL(s.Labels, s.Kind), Kind: s.Kind.String(), Shape: s.KMeans, Level: s.Level,
			Value: s.X, Lo: s.Lo, Hi: s.Hi, Since: s.Since,
		}
		if s.src != nil {
			for _, x := range s.src.win.tail(noteValues) {
				n.Values = append(n.Values, fourFigures(x))
			}
		}
		out = append(out, n)
	}
	return out
}

// fourFigures rounds x to four significant figures, which a chart needs, and keeps a stored note short.
func fourFigures(x float64) float64 {
	v, err := strconv.ParseFloat(strconv.FormatFloat(x, 'g', 4, 64), 64)
	if err != nil {
		return x
	}
	return v
}

// plainMetricRE and plainLabelRE are the metric and label names PromQL takes bare; others, such as names with dots,
// Prometheus 3 takes quoted.
var (
	plainMetricRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	plainLabelRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// promQL is a query for the series with labels as it's modelled: the value, its rate, its mean or its age. The names
// came from a push, so any that isn't a plain name is quoted: a name never ends the selector it's in.
func promQL(labels map[string]string, kind Kind) string {
	name := labels["__name__"]
	sel := func(n string) string {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			if k != "__name__" {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys)+1)
		for _, k := range keys {
			written := k
			if !plainLabelRE.MatchString(k) {
				written = strconv.Quote(k)
			}
			parts = append(parts, written+"="+strconv.Quote(labels[k]))
		}
		if plainMetricRE.MatchString(n) {
			return n + "{" + strings.Join(parts, ", ") + "}"
		}
		return "{" + strings.Join(append([]string{strconv.Quote(n)}, parts...), ", ") + "}"
	}
	switch kind {
	case KindRate:
		return "rate(" + sel(name) + "[5m])"
	case KindMean:
		return "rate(" + sel(name+"_sum") + "[5m]) / rate(" + sel(name+"_count") + "[5m])"
	case KindAge:
		return "time() - " + sel(name)
	}
	return sel(name)
}
