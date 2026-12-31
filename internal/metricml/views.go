package metricml

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"time"
	"unique"
)

// The live displays' views of the models: the LED wall, one pixel a series, and the jury, one series' models at
// work. They're computed from the models' state on demand, so nobody watching costs nothing.

// Wall states, the low 4 bits of a pixel.
const (
	// StateWarming: no models yet. StateConstant: its last window never changed. StateCalm: scored, no bit set.
	StateWarming  = 0
	StateConstant = 1
	StateCalm     = 2
	// StateStale: no sample lately.
	StateStale = 3
	// StateKMeans, StateLevel and StateBoth: the newest sample set the k-means bit, the level bit, or both.
	StateKMeans = 4
	StateLevel  = 5
	StateBoth   = 6
)

// WallLayout places a display's series on the wall: in groups by the values of a label, job by default, then by job,
// family and key. A pixel's index is its place in that order. Version changes when series are added.
type WallLayout struct {
	Version int `json:"version"`
	// GroupBy is the label the groups are its values of; "" when the wall isn't grouped, as one group.
	GroupBy string `json:"group_by"`
	// Entities names the entities the families' series are on, which they refer to by index.
	Entities []string    `json:"entities"`
	Groups   []WallGroup `json:"groups"`
	// Values are every value of GroupBy with its series, shown or not, most series first, for choosing which to show;
	// "" is the series without the label.
	Values []WallValue `json:"values"`
	// Labels are the labels most series carry, with few enough values to be groups, most carried first: what the
	// wall can be grouped by besides job.
	Labels []WallValue `json:"labels"`
}

// WallGroup is one group's block of the wall: the series with one value of the label grouped by, "" for those
// without it and for a wall that isn't grouped.
type WallGroup struct {
	Name     string       `json:"name"`
	Families []WallFamily `json:"families"`
}

// WallFamily is one family's stripe in a group's block, of one job: its kind, and each series' entity, by index into
// the layout's Entities, in pixel order.
type WallFamily struct {
	Job      string `json:"job"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Entities []int  `json:"entities"`
}

// WallValue is a value, or a label, and its series.
type WallValue struct {
	Value  string `json:"value"`
	Series int    `json:"series"`
}

// WallFrame is every series' state at At.
type WallFrame struct {
	At     time.Time `json:"at"`
	Layout int       `json:"layout"`
	// Pixels is one byte a series in the layout's order: the low 4 bits its state, the high 4 bits how far its
	// newest sample went beyond its models' bar, 0 at the bar to 15 at three times it or more.
	Pixels  []byte       `json:"pixels"`
	Signals []WallSignal `json:"signals"`
	Ticker  WallTicker   `json:"ticker"`
}

// WallSignal is an open metricml signal, to outline its group's block: Group is its worst series' value of the label
// the display groups by.
type WallSignal struct {
	Group  string `json:"group"`
	Job    string `json:"job"`
	Family string `json:"family"`
	Entity string `json:"entity"`
	// Open is whether it was promoted to open a candidate of its own.
	Open bool `json:"open"`
}

// WallTicker is the wall's running numbers; Scored counts the samples scored since the start, for a rate.
type WallTicker struct {
	Series    int `json:"series"`
	Models    int `json:"models"`
	Lit       int `json:"lit"`
	Anomalous int `json:"anomalous"`
	Scored    int `json:"scored"`
}

// WallView is what the wall reads: the layout, when the caller's is older, and the frame.
type WallView struct {
	Layout *WallLayout `json:"layout,omitempty"`
	Frame  WallFrame   `json:"frame"`
}

// Display is how a viewer lays the wall out: in groups by the values of a label, job when GroupBy is "", or as one
// block with NoGrouping; and which groups it shows, every one, or those Only lists. A series without the label is in
// the group "", which Only lists as "" too.
type Display struct {
	GroupBy string
	Only    []string
}

// NoGrouping lays the wall out as one block.
const NoGrouping = "-"

// label is the label d groups by, "" when it doesn't.
func (d Display) label() string {
	switch d.GroupBy {
	case NoGrouping:
		return ""
	case "":
		return "job"
	}
	return d.GroupBy
}

// groupOf is a series' group under d, from its labels.
func (d Display) groupOf(get func(string) string) string {
	if l := d.label(); l != "" {
		return get(l)
	}
	return ""
}

// shows reports whether d shows group.
func (d Display) shows() func(group string) bool {
	if d.Only == nil {
		return func(string) bool { return true }
	}
	set := make(map[string]bool, len(d.Only))
	for _, g := range d.Only {
		set[g] = true
	}
	return func(g string) bool { return set[g] }
}

// key tells displays apart, for the layouts and autopilots kept for each: each group shown with its length before it,
// so no group's value can make two displays one.
func (d Display) key() string {
	var k strings.Builder
	k.WriteString(d.label())
	if d.Only != nil {
		only := slices.Clone(d.Only)
		slices.Sort(only)
		k.WriteString("\x00only")
		for _, g := range only {
			fmt.Fprintf(&k, "\x00%d:%s", len(g), g)
		}
	}
	return k.String()
}

// wallOrder is a display's cached layout and its series in their order; and the series in the layout before, by its
// version, so a pin a viewer made before the new layout reached it still finds its series. A series let go since is nil
// in both (clearWalls).
type wallOrder struct {
	display     Display
	layout      WallLayout
	series      []*series
	prevVersion int
	prev        []*series
	// used is when it was last asked for, in Detector.wallUses, so the least used is let go first.
	used uint64
	// pilot is the display's autopilot, kept and let go with its layout, and carried to its next one.
	pilot *autopilot
}

// maxDisplays is how many displays' layouts and autopilots are kept: as many as there are viewers with different
// groupings or groups shown, say; the least used goes when another comes.
const maxDisplays = 16

// compare is o's order: by group, job, family and key.
func (o *wallOrder) compare(a, b *series) int {
	return cmp.Or(cmp.Compare(o.display.groupOf(a.labels.get), o.display.groupOf(b.labels.get)),
		cmp.Compare(a.labels.get("job"), b.labels.get("job")), cmp.Compare(a.family, b.family), cmp.Compare(a.key, b.key))
}

// pixelOf is s's pixel in o; -1 when o was laid out before s was made, or doesn't show it, or s was let go (nil).
func (o *wallOrder) pixelOf(s *series) int {
	if s == nil {
		return -1
	}
	i, ok := slices.BinarySearchFunc(o.series, s, o.compare)
	if !ok || o.series[i] != s {
		return -1
	}
	return i
}

// wallLabels are the labels the wall can be grouped by besides job: those at least wallLabelShare of the series
// carry, with at most maxWallGroups values.
const (
	wallLabelShare = 0.2
	maxWallGroups  = 200
)

// layoutFor returns display's layout, laid out again when series were added since. Viewers call it at once, under the
// models' read lock, so the layouts it keeps have a lock of their own.
func (d *Detector) layoutFor(display Display) *wallOrder {
	d.wallMu.Lock()
	defer d.wallMu.Unlock()
	d.wallUses++
	k := display.key()
	old := d.walls[k]
	if old != nil && old.layout.Version == d.generation {
		old.used = d.wallUses
		return old
	}
	label := display.label()
	values := map[string]int{}
	shown := make([]*series, 0, len(d.series))
	shows := display.shows()
	for _, s := range d.series {
		g := display.groupOf(s.labels.get)
		values[g]++
		if shows(g) {
			shown = append(shown, s)
		}
	}
	o := &wallOrder{
		display: display, prevVersion: -1, used: d.wallUses, pilot: &autopilot{},
		// Empty, not null, where there's nothing: no series shown, or no grouping to choose values of.
		layout: WallLayout{Version: d.generation, GroupBy: label, Entities: []string{}, Groups: []WallGroup{}, Values: []WallValue{}},
	}
	slices.SortFunc(shown, o.compare)
	o.series = shown
	if old != nil {
		o.prevVersion, o.prev, o.pilot = old.layout.Version, old.series, old.pilot
	}
	if label != "" {
		for v, n := range values {
			o.layout.Values = append(o.layout.Values, WallValue{Value: v, Series: n})
		}
		slices.SortFunc(o.layout.Values, func(a, b WallValue) int {
			return cmp.Or(cmp.Compare(b.Series, a.Series), cmp.Compare(a.Value, b.Value))
		})
	}
	o.layout.Labels = d.wallLabels()
	entities := map[string]int{}
	for _, s := range shown {
		e := s.entity.Value().String()
		i, ok := entities[e]
		if !ok {
			i = len(o.layout.Entities)
			entities[e] = i
			o.layout.Entities = append(o.layout.Entities, e)
		}
		groups := &o.layout.Groups
		g := display.groupOf(s.labels.get)
		if n := len(*groups); n == 0 || (*groups)[n-1].Name != g {
			*groups = append(*groups, WallGroup{Name: g})
		}
		grp := &(*groups)[len(*groups)-1]
		job := s.labels.get("job")
		if n := len(grp.Families); n == 0 || grp.Families[n-1].Name != s.family || grp.Families[n-1].Job != job {
			grp.Families = append(grp.Families, WallFamily{Job: job, Name: s.family, Kind: s.kind.String()})
		}
		f := &grp.Families[len(grp.Families)-1]
		f.Entities = append(f.Entities, i)
	}
	if d.walls == nil {
		d.walls = map[string]*wallOrder{}
	}
	d.walls[k] = o
	if len(d.walls) > maxDisplays {
		least := ""
		for key, w := range d.walls {
			if key != k && (least == "" || w.used < d.walls[least].used) {
				least = key
			}
		}
		delete(d.walls, least)
	}
	return o
}

// clearWalls empties the places of the series let go in the layouts kept. A layout stays until its display is asked for
// again, which may be never, and would hold their models and values in memory until then. The generation has changed
// when it's called, so no layout with an empty place is shown: only a pin or a hover by its pixel still looks in one.
func (d *Detector) clearWalls() {
	d.wallMu.Lock()
	defer d.wallMu.Unlock()
	for _, o := range d.walls {
		for _, shown := range [][]*series{o.series, o.prev} {
			for i, s := range shown {
				if s != nil && d.series[s.key] != s {
					shown[i] = nil
				}
			}
		}
	}
}

// wallLabels returns the labels the wall can be grouped by besides job, counted again once a generation.
func (d *Detector) wallLabels() []WallValue {
	if d.labelsAt == d.generation && d.labels != nil {
		return d.labels
	}
	carried := map[unique.Handle[string]]int{}
	values := map[unique.Handle[string]]map[unique.Handle[string]]bool{}
	for _, s := range d.series {
		for _, l := range s.labels {
			if n := l.name.Value(); n == "__name__" || n == "job" {
				continue
			}
			carried[l.name]++
			vs := values[l.name]
			if vs == nil {
				vs = map[unique.Handle[string]]bool{}
				values[l.name] = vs
			}
			if len(vs) <= maxWallGroups {
				vs[l.value] = true
			}
		}
	}
	out := []WallValue{}
	for name, n := range carried {
		if float64(n) >= wallLabelShare*float64(len(d.series)) && len(values[name]) <= maxWallGroups {
			out = append(out, WallValue{Value: name.Value(), Series: n})
		}
	}
	slices.SortFunc(out, func(a, b WallValue) int {
		return cmp.Or(cmp.Compare(b.Series, a.Series), cmp.Compare(a.Value, b.Value))
	})
	d.labels, d.labelsAt = out, d.generation
	return out
}

// Wall returns display's wall at t: its frame, and its layout when the caller's version isn't the current one. open
// are the open signals, those of the groups it shows.
func (d *Detector) Wall(t time.Time, display Display, version int, open []WallSignal) WallView {
	o := d.layoutFor(display)
	f := WallFrame{At: t, Layout: o.layout.Version, Pixels: make([]byte, len(o.series)), Signals: open}
	for i, s := range o.series {
		f.Pixels[i] = s.pixel(t)
		if st := f.Pixels[i] & 0xf; st >= StateKMeans {
			f.Ticker.Lit++
		}
		f.Ticker.Models += len(s.models)
		f.Ticker.Scored += s.stats.Scored
		if s.state.anomalous {
			f.Ticker.Anomalous++
		}
	}
	f.Ticker.Series = len(o.series)
	v := WallView{Frame: f}
	if version != o.layout.Version {
		v.Layout = &o.layout
	}
	return v
}

// pixel is the series' state at t, with its ratio in the high bits when lit.
func (s *series) pixel(t time.Time) byte {
	switch {
	case !s.fresh(t):
		return StateStale
	case len(s.models) == 0 || !s.last.scored:
		return StateWarming
	case s.constant:
		return StateConstant
	}
	l := s.last
	var st byte
	ratio := 0.0
	switch {
	case l.kmeans && l.level:
		st, ratio = StateBoth, max(l.kmRatio, l.lvRatio)
	case l.kmeans:
		st, ratio = StateKMeans, l.kmRatio
	case l.level:
		st, ratio = StateLevel, l.lvRatio
	default:
		return StateCalm
	}
	// 1 to 3 times the bar, in 16 steps.
	level := min(max((ratio-1)/2*15, 0), 15)
	return st | byte(level)<<4
}

// JuryView is one series' models at work on its newest sample.
type JuryView struct {
	// Pixel is the series' place on the wall in Layout, for the wall to mark it; Why, how it was chosen: pinned;
	// newest (the autopilot's pick of the series the newest samples lit); hottest (its pick of all the lit series,
	// when the one it showed went calm); or tour (a calm one, in turn, when none is lit).
	Pixel  int    `json:"pixel"`
	Layout int    `json:"layout"`
	Why    string `json:"why"`
	Key    string `json:"key"`
	// Labels are the series' labels, as the metrics store has them: data from the stack, to show as text only.
	Labels map[string]string `json:"labels"`
	// Name is the labels that tell it from the other series of its family on its entity, such as a sensor's name.
	Name   []NameLabel `json:"name,omitempty"`
	Family string      `json:"family"`
	Entity string      `json:"entity"`
	Kind   string      `json:"kind"`
	At     time.Time   `json:"at"`
	Value  float64     `json:"value"`
	// Models is the ring, oldest first; Seats, how many it can hold.
	Models []JuryModel `json:"models"`
	Seats  int         `json:"seats"`
	// LevelOn is whether the models cover enough time for the level check to count.
	LevelOn bool        `json:"level_on"`
	Verdict JuryVerdict `json:"verdict"`
	// Values are its values over its training window, oldest first, which the models' ranges are drawn against;
	// Band is the newest model's range.
	Values []JuryPoint `json:"values"`
	Band   [2]float64  `json:"band"`
	// Tape is the newest scored samples' bits, oldest first: c calm, k k-means, l level, b both.
	Tape string `json:"tape"`
	// Anomalous is the series' state, and Since when it's been anomalous.
	Anomalous bool      `json:"anomalous"`
	Since     time.Time `json:"since,omitzero"`
}

// JuryModel is one model's vote on the newest sample: its distance against its bar (1 is the bar), or that it
// abstains, being flat; and how far the value is outside its range, against its tolerance. TolLo and TolHi are the
// range with that tolerance: the level check counts a value as outside the range only at or beyond them.
type JuryModel struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Abstains bool      `json:"abstains"`
	Ratio    float64   `json:"ratio"`
	Level    float64   `json:"level"`
	Lo       float64   `json:"lo"`
	Hi       float64   `json:"hi"`
	TolLo    float64   `json:"tol_lo"`
	TolHi    float64   `json:"tol_hi"`
}

// JuryVerdict is what the models found together: the bits, and how many voted and agreed.
type JuryVerdict struct {
	KMeans bool `json:"kmeans"`
	Level  bool `json:"level"`
	// Voters is the models that didn't abstain, Agree those of them at or beyond their bar, and LevelAgree the
	// models whose range the value is outside of.
	Voters     int `json:"voters"`
	Agree      int `json:"agree"`
	LevelAgree int `json:"level_agree"`
}

// JuryPoint is one value at its time.
type JuryPoint struct {
	T time.Time `json:"t"`
	X float64   `json:"x"`
}

// Pin is the series a viewer put before the jury: by its key, which holds when new series lay the wall out again, or,
// until the viewer knows its key, by its pixel in a layout. NoPin is none.
type Pin struct {
	Key           string
	Layout, Pixel int
}

// NoPin leaves the jury to the autopilot.
var NoPin = Pin{Layout: -1, Pixel: -1}

// Jury returns the jury on the series pinned: the one with the pin's key, wherever the layout has it now; without a
// key, or one no series has, the one at its pixel when its layout is the current one or the one before, as a click
// may come before a new layout reached the viewer. Otherwise, the one the autopilot picks (autopilotPick). ok is false
// when no series has been scored yet.
func (d *Detector) Jury(t time.Time, display Display, pin Pin) (JuryView, bool) {
	o := d.layoutFor(display)
	pixel := -1
	switch s := d.series[pin.Key]; {
	case pin.Key != "" && s != nil:
		pixel = o.pixelOf(s)
	case pin.Layout == o.layout.Version:
		pixel = pin.Pixel
	case pin.Layout == o.prevVersion && pin.Pixel >= 0 && pin.Pixel < len(o.prev):
		pixel = o.pixelOf(o.prev[pin.Pixel])
	}
	if pixel >= 0 && pixel < len(o.series) && o.series[pixel].last.scored {
		return d.juryOf(o.series[pixel], pixel, o.layout.Version, "pinned"), true
	}
	pick, why := d.autopilotPick(t, o, o.pilot)
	if pick < 0 {
		return JuryView{}, false
	}
	return d.juryOf(o.series[pick], pick, o.layout.Version, why), true
}

// autopilotDwell is the least the jury's autopilot stays on a series before it moves on, so it doesn't flicker between
// the series every push lights; autopilotRecent, how many of those it showed last it doesn't go back to while there are
// others.
const (
	autopilotDwell  = 15 * time.Second
	autopilotRecent = 8
)

// autopilot is the jury's pick when nobody pinned a series, one for every display, so it picks among the series that
// display shows: the series shown, why, since when, the feed it last looked through, and the last few shown. Viewers
// read the models at once, so it has a lock of its own.
type autopilot struct {
	mu    sync.Mutex
	key   string
	why   string
	at    time.Time
	feeds uint32
	shown []string
}

// interest is how much a lit series is worth showing, for the autopilot: not one it showed lately, then one that has
// just lit (its sample before was calm) rather than one lit a while, then how far beyond its bar, counted up to three
// times it as the wall's heat is, so a ratio pinned at its cap by a range of zero width isn't worth more than any
// other far beyond its bar; then the newest fed.
type interest struct {
	recent, newlyLit bool
	ratio            float64
	fed              uint32
}

func interestOf(s *series, shown []string) interest {
	bits := s.tapeKM | s.tapeLV
	return interest{
		recent: slices.Contains(shown, s.key), newlyLit: bits&1 == 1 && (s.taped < 2 || bits&2 == 0),
		ratio: min(max(s.last.kmRatio, s.last.lvRatio), 3), fed: s.fed,
	}
}

func (a interest) better(b interest) bool {
	switch {
	case a.recent != b.recent:
		return !a.recent
	case a.newlyLit != b.newlyLit:
		return a.newlyLit
	case a.ratio != b.ratio:
		return a.ratio > b.ratio
	}
	return a.fed > b.fed
}

// autopilotPick picks the series the jury shows when nobody pinned one, and says why: newest, hottest or tour. At most
// every autopilotDwell it moves on to the most interesting of the series lit by the samples fed since it last looked;
// meanwhile, and when none was lit, it stays on the series it shows while that's still lit. When it isn't, it moves
// to the most interesting lit series of all; with none lit, to a calm one, a different one each minute.
func (d *Detector) autopilotPick(t time.Time, o *wallOrder, ap *autopilot) (int, string) {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	due := t.Sub(ap.at) >= autopilotDwell
	cur, curLit, newest, hottest := -1, false, -1, -1
	var newestI, hottestI interest
	var calm []int
	for i, s := range o.series {
		if !s.last.scored || !s.fresh(t) {
			continue
		}
		if !s.constant {
			calm = append(calm, i)
		}
		lit := s.last.kmeans || s.last.level
		if s.key == ap.key {
			cur, curLit = i, lit
		}
		if !lit {
			continue
		}
		in := interestOf(s, ap.shown)
		if hottest < 0 || in.better(hottestI) {
			hottest, hottestI = i, in
		}
		if s.fed > ap.feeds && (newest < 0 || in.better(newestI)) {
			newest, newestI = i, in
		}
	}
	move := func(i int, why string) (int, string) {
		if key := o.series[i].key; key != ap.key {
			ap.key, ap.at = key, t
			ap.shown = append(ap.shown, key)
			if len(ap.shown) > autopilotRecent {
				ap.shown = ap.shown[len(ap.shown)-autopilotRecent:]
			}
		}
		ap.why = why
		return i, why
	}
	if due {
		ap.feeds = d.feeds
	}
	switch {
	case due && newest >= 0:
		return move(newest, "newest")
	case cur >= 0 && (curLit || !due):
		return cur, ap.why
	case hottest >= 0:
		return move(hottest, "hottest")
	case len(calm) > 0:
		return move(calm[int(t.Unix()/60)%len(calm)], "tour")
	}
	return -1, ""
}

// juryOf is the jury on s, with its name.
func (d *Detector) juryOf(s *series, pixel, version int, why string) JuryView {
	v := d.cfg.jury(s, pixel, version, why)
	v.Name = d.nameOf(s)
	return v
}

// PixelView is the series at one of the wall's pixels, for its hover card: what the layout doesn't say, its key and
// name.
type PixelView struct {
	Layout int         `json:"layout"`
	Pixel  int         `json:"pixel"`
	Key    string      `json:"key"`
	Family string      `json:"family"`
	Entity string      `json:"entity"`
	Name   []NameLabel `json:"name,omitempty"`
}

// Pixel returns the series at pixel in the layout version, the current one or the one before it, as a hover may come
// before a new layout reached the viewer; false when there's none.
func (d *Detector) Pixel(display Display, version, pixel int) (PixelView, bool) {
	o := d.layoutFor(display)
	var s *series
	switch {
	case version == o.layout.Version && pixel >= 0 && pixel < len(o.series):
		s = o.series[pixel]
	case version == o.prevVersion && pixel >= 0 && pixel < len(o.prev):
		s = o.prev[pixel]
	}
	if s == nil || d.series[s.key] != s {
		return PixelView{}, false
	}
	return PixelView{Layout: version, Pixel: pixel, Key: s.key, Family: s.family, Entity: s.entity.Value().String(), Name: d.nameOf(s)}, true
}

func (cfg *Config) jury(s *series, pixel, version int, why string) JuryView {
	l := s.last
	v := JuryView{
		Pixel: pixel, Layout: version, Why: why, Key: s.key, Labels: s.labels.asMap(), Family: s.family, Entity: s.entity.Value().String(),
		Kind: s.kind.String(), At: l.t.asTime(), Value: l.x, Seats: cfg.Models, Anomalous: s.state.anomalous,
		Verdict: JuryVerdict{KMeans: l.kmeans, Level: l.level},
	}
	if s.state.anomalous {
		v.Since = s.state.since.asTime()
	}
	if n := len(s.models); n > 0 {
		v.LevelOn = s.models[n-1].To().Sub(s.models[0].From()) >= cfg.LevelMinSpan
		v.Band = [2]float64{s.models[n-1].Lo, s.models[n-1].Hi}
	}
	var vec vec
	haveVec := len(s.recent) == history
	if haveVec {
		vec = newest(s.recent)
	}
	// As the score judged it: an age only above its range, a timestamp not refreshed in the models' span not at all.
	lv := s.levelMode(l.t.asTime(), l.x)
	for i := range s.models {
		m := &s.models[i]
		pad := m.levelPad(m.Lo, m.Hi, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK)
		jm := JuryModel{From: m.From(), To: m.To(), Lo: m.Lo, Hi: m.Hi, TolLo: m.Lo - pad, TolHi: m.Hi + pad, Abstains: true}
		if haveVec {
			r, ok := m.shapeRatio(m.nearest(vec), cfg.BitThreshold, RuleNetdata)
			jm.Abstains, jm.Ratio = !ok, min(r, ratioCap)
			if ok {
				v.Verdict.Voters++
				if r >= 1 {
					v.Verdict.Agree++
				}
			}
		}
		if lv != levelNone {
			jm.Level = m.levelRatio(l.x, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK, RuleNetdata, lv == levelAbove)
		}
		if jm.Level >= 1 {
			v.Verdict.LevelAgree++
		}
		v.Models = append(v.Models, jm)
	}
	for at, x := range s.win.all() {
		v.Values = append(v.Values, JuryPoint{T: at, X: x})
	}
	tape := make([]byte, 0, s.taped)
	for i := s.taped - 1; i >= 0; i-- {
		k, lv := s.tapeKM>>i&1 == 1, s.tapeLV>>i&1 == 1
		switch {
		case k && lv:
			tape = append(tape, 'b')
		case k:
			tape = append(tape, 'k')
		case lv:
			tape = append(tape, 'l')
		default:
			tape = append(tape, 'c')
		}
	}
	v.Tape = string(tape)
	return v
}

// The Metric ML page's views: an overview of every series, by state, kind and family, and the series anomalous now;
// and one series in detail.

// OverviewView is the models at a glance.
type OverviewView struct {
	At     time.Time `json:"at"`
	Totals Totals    `json:"totals"`
	// States counts the series by their state now: warming, constant, calm, stale, kmeans, level, both; Kinds, by
	// how they're modelled: gauge, rate, mean, age.
	States map[string]int `json:"states"`
	Kinds  map[string]int `json:"kinds"`
	// Families are every job's families, by job then family.
	Families []FamilyRow `json:"families"`
	// Anomalous are the series anomalous now, furthest beyond their bar first, at most maxAnomalousRows.
	Anomalous     []AnomalousRow `json:"anomalous"`
	AnomalousMore int            `json:"anomalous_more"`
	// History is the models' own numbers, a point an evaluation, over the last day: filled in by the runner.
	History []HistoryPoint `json:"history"`
}

// FamilyRow is one job's family of series: how many, how many scored and anomalous now, and how often their samples
// set a bit, over the newest samples (the tapes, up to 64 a series) and since the start.
type FamilyRow struct {
	Job          string `json:"job"`
	Family       string `json:"family"`
	Kind         string `json:"kind"`
	Series       int    `json:"series"`
	Scored       int    `json:"scored"`
	Anomalous    int    `json:"anomalous"`
	Recent       int    `json:"recent"`
	RecentKMeans int    `json:"recent_kmeans"`
	RecentLevel  int    `json:"recent_level"`
	Samples      int    `json:"samples"`
	KMeans       int    `json:"kmeans"`
	Level        int    `json:"level"`
}

// AnomalousRow is a series anomalous now, with its newest values against its usual range.
type AnomalousRow struct {
	Key    string            `json:"key"`
	Job    string            `json:"job"`
	Name   []NameLabel       `json:"name,omitempty"`
	Family string            `json:"family"`
	Entity string            `json:"entity"`
	Kind   string            `json:"kind"`
	Labels map[string]string `json:"labels"`
	Shape  bool              `json:"shape"`
	Level  bool              `json:"level"`
	Ratio  float64           `json:"ratio"`
	Since  time.Time         `json:"since"`
	Value  float64           `json:"value"`
	Lo     float64           `json:"lo"`
	Hi     float64           `json:"hi"`
	Values []float64         `json:"values"`
	Query  string            `json:"query"`
}

// HistoryPoint is the models' own numbers at an evaluation.
type HistoryPoint struct {
	At        time.Time `json:"at"`
	Series    int       `json:"series"`
	Anomalous int       `json:"anomalous"`
	Lit       int       `json:"lit"`
	// Samples, KMeans, Level and Trained count what happened since the point before.
	Samples int `json:"samples"`
	KMeans  int `json:"kmeans"`
	Level   int `json:"level"`
	Trained int `json:"trained"`
	// Join and Open are the signals open, joining only and promoted.
	Join int `json:"join"`
	Open int `json:"open"`
	// Seconds is how long the evaluation took; HeapBytes, Detective's heap after it.
	Seconds   float64 `json:"seconds"`
	HeapBytes uint64  `json:"heap_bytes"`
}

const (
	maxAnomalousRows = 100
	rowValues        = 60
)

var stateNames = map[byte]string{
	StateWarming: "warming", StateConstant: "constant", StateCalm: "calm", StateStale: "stale",
	StateKMeans: "kmeans", StateLevel: "level", StateBoth: "both",
}

// Overview returns the models at t.
func (d *Detector) Overview(t time.Time) OverviewView {
	o := d.layoutFor(Display{})
	v := OverviewView{At: t, Totals: d.Totals(), States: map[string]int{}, Kinds: map[string]int{}, History: []HistoryPoint{}}
	rows := map[[2]string]*FamilyRow{}
	var anomalous []*series
	for _, s := range o.series {
		v.States[stateNames[s.pixel(t)&0xf]]++
		v.Kinds[s.kind.String()]++
		job := cmp.Or(s.labels.get("job"), "(no job)")
		r := rows[[2]string{job, s.family}]
		if r == nil {
			r = &FamilyRow{Job: job, Family: s.family, Kind: s.kind.String()}
			rows[[2]string{job, s.family}] = r
		}
		r.Series++
		if s.last.scored && s.fresh(t) {
			r.Scored++
		}
		if s.state.anomalous {
			r.Anomalous++
			anomalous = append(anomalous, s)
		}
		mask := uint64(1)<<s.taped - 1
		if s.taped == 64 {
			mask = ^uint64(0)
		}
		r.Recent += s.taped
		r.RecentKMeans += bits.OnesCount64(s.tapeKM & mask)
		r.RecentLevel += bits.OnesCount64(s.tapeLV & mask)
		r.Samples += s.stats.Scored
		r.KMeans += s.stats.KMeans
		r.Level += s.stats.Level
	}
	// The layout's order is by job, then family, so the rows come out in it.
	seen := map[[2]string]bool{}
	for _, s := range o.series {
		k := [2]string{cmp.Or(s.labels.get("job"), "(no job)"), s.family}
		if !seen[k] {
			seen[k] = true
			v.Families = append(v.Families, *rows[k])
		}
	}
	ratio := func(s *series) float64 { return max(s.last.kmRatio, s.last.lvRatio) }
	slices.SortFunc(anomalous, func(a, b *series) int { return cmp.Or(cmp.Compare(ratio(b), ratio(a)), cmp.Compare(a.key, b.key)) })
	if len(anomalous) > maxAnomalousRows {
		v.AnomalousMore = len(anomalous) - maxAnomalousRows
		anomalous = anomalous[:maxAnomalousRows]
	}
	v.Anomalous = make([]AnomalousRow, 0, len(anomalous))
	for _, s := range anomalous {
		r := AnomalousRow{
			Key: s.key, Job: cmp.Or(s.labels.get("job"), "(no job)"), Family: s.family, Entity: s.entity.Value().String(), Kind: s.kind.String(),
			Labels: s.labels.asMap(), Name: d.nameOf(s), Shape: s.last.kmeans, Level: s.last.level, Ratio: min(ratio(s), ratioCap), Since: s.state.since.asTime(),
			Value: s.last.x, Query: promQL(s.labels.asMap(), s.kind),
		}
		if n := len(s.models); n > 0 {
			r.Lo, r.Hi = s.models[n-1].Lo, s.models[n-1].Hi
		}
		r.Values = append(r.Values, s.win.tail(rowValues)...)
		v.Anomalous = append(v.Anomalous, r)
	}
	return v
}

// SeriesDetailView is one series in detail: how it's modelled, its values over its training window, its ring of
// models and its verdict.
type SeriesDetailView struct {
	Key      string            `json:"key"`
	Job      string            `json:"job"`
	Name     []NameLabel       `json:"name,omitempty"`
	Family   string            `json:"family"`
	Entity   string            `json:"entity"`
	Kind     string            `json:"kind"`
	Labels   map[string]string `json:"labels"`
	Query    string            `json:"query"`
	Step     float64           `json:"step_seconds"`
	First    time.Time         `json:"first"`
	Retyped  bool              `json:"retyped"`
	Reverted bool              `json:"reverted"`
	Constant bool              `json:"constant"`
	// Values are its values over its training window, oldest first; Tape, its newest scored samples' bits, oldest
	// first, c calm, k k-means, l level, b both; Band, the newest model's range.
	Values []JuryPoint `json:"values"`
	Tape   string      `json:"tape"`
	Band   [2]float64  `json:"band"`
	// Models is the ring, oldest first; NextTrain, when it gets its next model.
	Models    []SeriesModel `json:"models"`
	NextTrain time.Time     `json:"next_train,omitzero"`
	KeptOld   int           `json:"kept_old"`
	Absorbed  int           `json:"absorbed"`
	Verdict   JuryVerdict   `json:"verdict"`
	Ratio     float64       `json:"ratio"`
	Anomalous bool          `json:"anomalous"`
	Since     time.Time     `json:"since,omitzero"`
	Stats     SeriesStats   `json:"stats"`
}

// SeriesModel is one model of a series: the window it learned from, its range, and whether it's flat.
type SeriesModel struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Lo      float64   `json:"lo"`
	Hi      float64   `json:"hi"`
	Flat    bool      `json:"flat"`
	Integer bool      `json:"integer"`
}

// SeriesDetail returns the series with key, or false when there's none.
func (d *Detector) SeriesDetail(key string) (SeriesDetailView, bool) {
	s := d.series[key]
	if s == nil {
		return SeriesDetailView{}, false
	}
	j := d.cfg.jury(s, -1, 0, "")
	v := SeriesDetailView{
		Key: s.key, Job: cmp.Or(s.labels.get("job"), "(no job)"), Family: s.family, Entity: s.entity.Value().String(), Kind: s.kind.String(),
		Labels: s.labels.asMap(), Name: d.nameOf(s), Query: promQL(s.labels.asMap(), s.kind), Step: s.step.Seconds(), First: s.first.asTime(), Retyped: s.retyped,
		Reverted: s.reverted, Constant: s.constant, Tape: j.Tape, Band: j.Band, KeptOld: s.keptOld, Absorbed: s.absorbed,
		Verdict: j.Verdict, Ratio: min(max(s.last.kmRatio, s.last.lvRatio), ratioCap), Anomalous: s.state.anomalous, Stats: s.stats,
	}
	if s.state.anomalous {
		v.Since = s.state.since.asTime()
	}
	if len(s.models) > 0 {
		v.NextTrain = max(s.nextSlot(s.lastTrain, d.cfg.TrainEvery), s.nextTry).asTime()
	}
	for at, x := range s.win.all() {
		v.Values = append(v.Values, JuryPoint{T: at, X: x})
	}
	for i := range s.models {
		m := &s.models[i]
		v.Models = append(v.Models, SeriesModel{From: m.From(), To: m.To(), Lo: m.Lo, Hi: m.Hi, Flat: m.flat(), Integer: m.Integer})
	}
	return v, true
}
