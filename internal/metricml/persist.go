package metricml

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"time"

	"github.com/Scrin/detective/internal/inventory"
)

// What a restart starts from: each series' identity, how it's modelled, its ring of models and its training's
// bookkeeping. Its recent values, bits and state aren't saved: a start reads the hours since the last checkpoint, at
// least a training window's, which rebuilds them.

// stateFormat is the saved state's version: 2 leaves out the trimmed rule's fields, which only replays score and
// which a restored model does without; 1, which has them, is still read. A state of another version isn't restored,
// and the series learns again.
const stateFormat = 2

// Saved is one series' saved state: its key and the state's encoding.
type Saved struct {
	Key  string
	Data []byte
}

// Ended is a span a series was anomalous in.
type Ended struct {
	Key      string
	From, To time.Time
}

// Checkpoint returns the states of the series that changed since the last checkpoint, or of every series when all
// is set, and the anomaly intervals that ended since; and forgets both, as saved.
func (d *Detector) Checkpoint(all bool) ([]Saved, []Ended) {
	var saved []Saved
	var ended []Ended
	for _, s := range d.series {
		if s.dirty || all {
			saved = append(saved, Saved{Key: s.key, Data: s.encode()})
			s.dirty = false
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
		s.entity = d.mapping.Resolve(inventory.SourceMetrics, s.labels)
		s.group = s.entity.String() + "\x00" + s.family
		h := fnv.New64a()
		_, _ = h.Write([]byte(s.key))
		s.seed = h.Sum64()
		h.Reset()
		_, _ = h.Write([]byte(s.group))
		s.shard = int(h.Sum64() % uint64(len(d.shards))) //nolint:gosec // the remainder is below the shard count
		s.recorded = instantOf(through)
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
	for k, v := range s.labels {
		str(k)
		str(v)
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

	s := &series{key: key, family: str(), kind: Kind(one()), labels: map[string]string{}}
	for range min(uv(), 256) {
		k := str()
		s.labels[k] = str()
	}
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
