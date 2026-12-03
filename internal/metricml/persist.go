package metricml

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"time"
	"unique"
)

// What a restart starts from: each series' identity, how it's modelled, its ring of models and its training's
// bookkeeping, saved at each checkpoint. Where it stands, its recent values and state, is saved only at a stop
// (position.go); its training window isn't saved.

// stateFormat is the saved state's version: 2 leaves out the trimmed rule's fields, which only replays score and
// which a restored model does without; 1, which has them, is still read. A state of another version isn't restored,
// and the series learns again.
const stateFormat = 2

// Saved is one series' saved state: its key and the state's encoding; and, for Restore, when the store saved it.
type Saved struct {
	Key  string
	Data []byte
	At   time.Time
}

// Ended is a span a series was anomalous in.
type Ended struct {
	Key      string
	From, To time.Time
}

// Checkpoint returns the states of the series that changed since the last checkpoint, or of every series when all
// is set, and the anomaly intervals that ended since, those of the series let go included; and forgets both, as
// saved at now. A state saved resaveAfter before now is saved again, though unchanged, as a start restores only the
// states saved within a ring (Store.MetricML): a series that doesn't train, such as an idle mean, would otherwise
// lose its state at the first restart two days into a run.
func (d *Detector) Checkpoint(all bool, now time.Time) ([]Saved, []Ended) {
	var saved []Saved
	ended := d.goneEnded
	d.goneEnded = nil
	at := secondsOf(now)
	again := min(2*d.cfg.TrainEvery, time.Duration(d.cfg.Models)*d.cfg.TrainEvery/2)
	for _, s := range d.series {
		if s.dirty || all || s.saved != 0 && at > s.saved && time.Duration(at-s.saved)*time.Second >= again {
			saved = append(saved, Saved{Key: s.key, Data: s.encode()})
			s.dirty, s.saved = false, at
		}
		for _, iv := range s.ended {
			ended = append(ended, Ended{Key: s.key, From: iv.from.asTime(), To: iv.to.asTime()})
		}
		s.ended = s.ended[:0]
	}
	return saved, ended
}

// Restore puts back the series' saved states, with the intervals they were anomalous in, before anything is fed. It
// returns how many it restored; a state it can't read is left out, and that series learns again. through is how far
// the models had read at the checkpoint that saved them: the samples up to it, read again, rebuild where each series
// stands without recording again the intervals that ended by then, which ended has.
func (d *Detector) Restore(saved []Saved, ended []Ended, through time.Time) int {
	n := 0
	for _, sv := range saved {
		s, err := decode(sv.Key, sv.Data)
		if err != nil {
			continue
		}
		d.place(s, s.labels.asMap())
		h := fnv.New64a()
		_, _ = h.Write([]byte(s.key))
		s.seed = h.Sum64()
		s.recorded, s.saved = instantOf(through), secondsOf(sv.At)
		d.series[s.key] = s
		d.shards[s.shard] = append(d.shards[s.shard], s)
		d.generation++
		n++
	}
	for _, e := range ended {
		if s := d.series[e.Key]; s != nil {
			s.intervals = append(s.intervals, interval{from: instantOf(e.From), to: instantOf(e.To)})
		}
	}
	return n
}

// secondsOf is t in whole seconds since the epoch, as a series keeps when it was saved: 0 for the zero time, or one
// before 1970 or after 2106, which a uint32 doesn't hold; such a series is saved again only when it changes.
func secondsOf(t time.Time) uint32 {
	if u := t.Unix(); u > 0 && u <= math.MaxUint32 {
		return uint32(u)
	}
	return 0
}

func (s *series) encode() []byte {
	b := []byte{stateFormat}
	str := func(v string) {
		b = binary.AppendUvarint(b, uint64(len(v)))
		b = append(b, v...)
	}
	when := func(t time.Time) {
		if t.IsZero() {
			b = binary.AppendVarint(b, math.MinInt64)
			return
		}
		b = binary.AppendVarint(b, t.Unix())
	}
	f32 := func(v float32) { b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v)) }
	f64 := func(v float64) { b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v)) }

	str(s.family)
	b = append(b, byte(s.kind))
	b = binary.AppendUvarint(b, uint64(len(s.labels)))
	for _, l := range s.labels {
		str(l.name.Value())
		str(l.value.Value())
	}
	var flags byte
	for i, f := range []bool{s.retyped, s.reverted, s.negative, s.constant} {
		if f {
			flags |= 1 << i
		}
	}
	b = append(b, flags)
	when(s.first.asTime())
	b = binary.AppendVarint(b, int64(s.step/time.Second))
	when(s.lastTrain.asTime())
	b = binary.AppendUvarint(b, uint64(s.keptOld))  //nolint:gosec // a count
	b = binary.AppendUvarint(b, uint64(s.absorbed)) //nolint:gosec // a count
	b = binary.AppendUvarint(b, uint64(len(s.models)))
	for i := range s.models {
		m := &s.models[i]
		b = binary.AppendVarint(b, m.from)
		b = binary.AppendVarint(b, m.to)
		for _, c := range m.Centres {
			for _, v := range c {
				f32(v)
			}
		}
		f32(m.MinDist)
		f32(m.MaxDist)
		f64(m.Lo)
		f64(m.Hi)
		if m.Integer {
			b = append(b, 1)
		} else {
			b = append(b, 0)
		}
	}
	return b
}

var errShort = errors.New("the saved state ends early")

func decode(key string, b []byte) (*series, error) {
	if len(b) == 0 || (b[0] != stateFormat && b[0] != 1) {
		return nil, fmt.Errorf("a saved state of another format")
	}
	format := b[0]
	b = b[1:]
	var err error
	uv := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			err = errShort
			return 0
		}
		b = b[n:]
		return v
	}
	iv := func() int64 {
		v, n := binary.Varint(b)
		if n <= 0 {
			err = errShort
			return 0
		}
		b = b[n:]
		return v
	}
	str := func() string {
		n := uv()
		if err != nil || uint64(len(b)) < n {
			err = errShort
			return ""
		}
		v := string(b[:n])
		b = b[n:]
		return v
	}
	when := func() time.Time {
		v := iv()
		if v == math.MinInt64 {
			return time.Time{}
		}
		return time.Unix(v, 0).UTC()
	}
	one := func() byte {
		if len(b) < 1 {
			err = errShort
			return 0
		}
		v := b[0]
		b = b[1:]
		return v
	}
	f32 := func() float32 {
		if len(b) < 4 {
			err = errShort
			return 0
		}
		v := math.Float32frombits(binary.LittleEndian.Uint32(b))
		b = b[4:]
		return v
	}
	f64 := func() float64 {
		if len(b) < 8 {
			err = errShort
			return 0
		}
		v := math.Float64frombits(binary.LittleEndian.Uint64(b))
		b = b[8:]
		return v
	}

	s := &series{key: key, family: str(), kind: Kind(one())}
	m := map[string]string{}
	for range min(uv(), 256) {
		k := str()
		m[k] = str()
	}
	name := unique.Make(s.family)
	s.family, s.labels = name.Value(), makeLabels(m, name)
	flags := one()
	s.retyped, s.reverted, s.negative, s.constant = flags&1 != 0, flags&2 != 0, flags&4 != 0, flags&8 != 0
	s.first = instantOf(when())
	s.step = time.Duration(iv()) * time.Second
	s.lastTrain = instantOf(when())
	s.keptOld, s.absorbed = int(uv()), int(uv()) //nolint:gosec // counts this package wrote
	n := min(uv(), 64)
	s.models = make([]Model, 0, n)
	for range n {
		m := Model{from: iv(), to: iv()}
		for c := range m.Centres {
			for j := range m.Centres[c] {
				m.Centres[c][j] = f32()
			}
		}
		if format == 1 {
			m.MinDist, m.MaxDist, _ = f32(), f32(), f32()
			m.Lo, m.Hi, _, _ = f64(), f64(), f64(), f64()
		} else {
			m.MinDist, m.MaxDist = f32(), f32()
			m.Lo, m.Hi = f64(), f64()
		}
		m.Integer = one() == 1
		s.models = append(s.models, m)
	}
	if err != nil {
		return nil, err
	}
	if len(b) != 0 {
		return nil, errors.New("the saved state goes on past its end")
	}
	return s, nil
}
