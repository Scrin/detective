package metricml

import (
	"cmp"
	"slices"
	"time"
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

// WallLayout places every series on the wall: by job, then by family, then by key. A pixel's index is its place in
// that order. Version changes when series are added.
type WallLayout struct {
	Version int `json:"version"`
	// Entities names the entities the families' series are on, which they refer to by index.
	Entities []string  `json:"entities"`
	Jobs     []WallJob `json:"jobs"`
}

// WallJob is one job's block of the wall.
type WallJob struct {
	Name     string       `json:"name"`
	Families []WallFamily `json:"families"`
}

// WallFamily is one family's stripe in a job's block: its kind, and each series' entity, by index into the
// layout's Entities, in pixel order.
type WallFamily struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Entities []int  `json:"entities"`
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

// WallSignal is an open metricml signal, to outline its job's block.
type WallSignal struct {
	Job    string `json:"job"`
	Family string `json:"family"`
	Entity string `json:"entity"`
	// Open is whether it was promoted to open a candidate of its own.
	Open bool `json:"open"`
}

// WallTicker is the wall's running numbers.
type WallTicker struct {
	Series    int `json:"series"`
	Models    int `json:"models"`
	Lit       int `json:"lit"`
	Anomalous int `json:"anomalous"`
}

// WallView is what the wall reads: the layout, when the caller's is older, and the frame.
type WallView struct {
	Layout *WallLayout `json:"layout,omitempty"`
	Frame  WallFrame   `json:"frame"`
}

// wallOrder is the cached layout and the series in its order.
type wallOrder struct {
	layout WallLayout
	series []*series
}

// layoutNow returns the layout, laid out again when series were added since.
func (d *Detector) layoutNow() *wallOrder {
	if d.wall != nil && d.wall.layout.Version == d.generation {
		return d.wall
	}
	all := make([]*series, 0, len(d.series))
	for _, s := range d.series {
		all = append(all, s)
	}
	job := func(s *series) string { return cmp.Or(s.labels["job"], "(no job)") }
	slices.SortFunc(all, func(a, b *series) int {
		return cmp.Or(cmp.Compare(job(a), job(b)), cmp.Compare(a.family, b.family), cmp.Compare(a.key, b.key))
	})
	o := &wallOrder{layout: WallLayout{Version: d.generation}, series: all}
	entities := map[string]int{}
	for _, s := range all {
		e := s.entity.String()
		i, ok := entities[e]
		if !ok {
			i = len(o.layout.Entities)
			entities[e] = i
			o.layout.Entities = append(o.layout.Entities, e)
		}
		jobs := &o.layout.Jobs
		if n := len(*jobs); n == 0 || (*jobs)[n-1].Name != job(s) {
			*jobs = append(*jobs, WallJob{Name: job(s)})
		}
		j := &(*jobs)[len(*jobs)-1]
		if n := len(j.Families); n == 0 || j.Families[n-1].Name != s.family {
			j.Families = append(j.Families, WallFamily{Name: s.family, Kind: s.kind.String()})
		}
		f := &j.Families[len(j.Families)-1]
		f.Entities = append(f.Entities, i)
	}
	d.wall = o
	return o
}

// Wall returns the wall at t: its frame, and its layout when the caller's version isn't the current one. open are
// the open signals.
func (d *Detector) Wall(t time.Time, version int, open []WallSignal) WallView {
	o := d.layoutNow()
	f := WallFrame{At: t, Layout: o.layout.Version, Pixels: make([]byte, len(o.series)), Signals: open}
	for i, s := range o.series {
		f.Pixels[i] = s.pixel(t)
		if st := f.Pixels[i] & 0xf; st >= StateKMeans {
			f.Ticker.Lit++
		}
		f.Ticker.Models += len(s.models)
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
	// Pixel is the series' place on the wall in Layout, for the wall to mark it; Why, how it was chosen: pinned,
	// hottest (the series lit furthest beyond its bar) or tour (a calm one, in turn, when none is lit).
	Pixel  int    `json:"pixel"`
	Layout int    `json:"layout"`
	Why    string `json:"why"`
	Key    string `json:"key"`
	// Labels are the series' labels, as the metrics store has them: data from the stack, to show as text only.
	Labels map[string]string `json:"labels"`
	Family string            `json:"family"`
	Entity string            `json:"entity"`
	Kind   string            `json:"kind"`
	At     time.Time         `json:"at"`
	Value  float64           `json:"value"`
	// Models is the ring, oldest first; Seats, how many it can hold.
	Models []JuryModel `json:"models"`
	Seats  int         `json:"seats"`
	// LevelOn is whether the models cover enough time for the level check to count.
	LevelOn bool        `json:"level_on"`
	Verdict JuryVerdict `json:"verdict"`
	// Values are the newest values, oldest first, against Band, the newest model's usual range.
	Values []JuryPoint `json:"values"`
	Band   [2]float64  `json:"band"`
	// Tape is the newest scored samples' bits, oldest first: c calm, k k-means, l level, b both.
	Tape string `json:"tape"`
	// Anomalous is the series' state, and Since when it's been anomalous.
	Anomalous bool      `json:"anomalous"`
	Since     time.Time `json:"since,omitzero"`
}

// JuryModel is one model's vote on the newest sample: its distance against its bar (1 is the bar), or that it
// abstains, being flat; and how far the value is outside its range, against its tolerance.
type JuryModel struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Abstains bool      `json:"abstains"`
	Ratio    float64   `json:"ratio"`
	Level    float64   `json:"level"`
	Lo       float64   `json:"lo"`
	Hi       float64   `json:"hi"`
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

// juryValues is how many of the newest values the jury shows.
const juryValues = 120

// Jury returns the jury on the series at pixel in the layout version, when that's the current one and the pixel is
// in it; otherwise the series lit furthest beyond its bar, or with none lit a calm one, a different one each minute.
// ok is false when no series has been scored yet.
func (d *Detector) Jury(t time.Time, version, pixel int) (JuryView, bool) {
	o := d.layoutNow()
	pick, why := -1, "pinned"
	if version == o.layout.Version && pixel >= 0 && pixel < len(o.series) && o.series[pixel].last.scored {
		pick = pixel
	}
	if pick < 0 {
		why = "hottest"
		best := 0.0
		var calm []int
		for i, s := range o.series {
			if !s.last.scored || !s.fresh(t) {
				continue
			}
			if r := max(s.last.kmRatio, s.last.lvRatio); (s.last.kmeans || s.last.level) && r > best {
				pick, best = i, r
			}
			if !s.constant {
				calm = append(calm, i)
			}
		}
		if pick < 0 {
			if len(calm) == 0 {
				return JuryView{}, false
			}
			why, pick = "tour", calm[int(t.Unix()/60)%len(calm)]
		}
	}
	return d.cfg.jury(o.series[pick], pick, o.layout.Version, why), true
}

func (cfg *Config) jury(s *series, pixel, version int, why string) JuryView {
	l := s.last
	v := JuryView{
		Pixel: pixel, Layout: version, Why: why, Key: s.key, Labels: s.labels, Family: s.family, Entity: s.entity.String(),
		Kind: s.kind.String(), At: l.t, Value: l.x, Seats: cfg.Models, Anomalous: s.state.anomalous,
		Verdict: JuryVerdict{KMeans: l.kmeans, Level: l.level},
	}
	if s.state.anomalous {
		v.Since = s.state.since
	}
	if n := len(s.models); n > 0 {
		v.LevelOn = s.models[n-1].To.Sub(s.models[0].From) >= cfg.LevelMinSpan
		v.Band = [2]float64{s.models[n-1].Lo, s.models[n-1].Hi}
	}
	var vec vec
	haveVec := len(s.recent) == history
	if haveVec {
		vec = newest(s.recent)
	}
	for _, m := range s.models {
		jm := JuryModel{From: m.From, To: m.To, Lo: m.Lo, Hi: m.Hi, Abstains: true}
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
		jm.Level = m.levelRatio(l.x, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK, RuleNetdata)
		if jm.Level >= 1 {
			v.Verdict.LevelAgree++
		}
		v.Models = append(v.Models, jm)
	}
	for i := max(0, s.win.len()-juryValues); i < s.win.len(); i++ {
		at, x := s.win.at(i)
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
