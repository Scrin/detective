package metricml

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"
)

// Where a series stands, saved at a stop so the next start goes on from it without reading history: its previous raw
// sample (a rate's or mean's next value needs it), its step, its current run of values (scoring needs history of
// them), its hysteresis and newest verdict, the jury's tape, and its training's bookkeeping between trainings. Its
// training window isn't saved: the first training after a start learns from what came since. Prometheus resends what
// it couldn't deliver while Detective was down, from the sample after the last one taken, so the run goes on.

// positionFormat is the saved position's version; one of another isn't put back, and its series starts its run again.
const positionFormat = 1

// Position is where one series stands: its key and the position's encoding.
type Position struct {
	Key  string
	Data []byte
}

// Positions returns where every series stands, to save at a stop.
func (d *Detector) Positions() []Position {
	out := make([]Position, 0, len(d.series))
	for _, s := range d.series {
		out = append(out, Position{Key: s.key, Data: s.position()})
	}
	return out
}

// Resume puts back where the series stood, from a stop's positions, after Restore: each onto its restored series,
// whose run goes on from it. A position without a restored series, or one it can't read, is left out, and that series
// starts its run again at its next sample. It returns how many it put back.
func (d *Detector) Resume(ps []Position) int {
	n := 0
	for _, p := range ps {
		s := d.series[p.Key]
		if s == nil || s.resume(p.Data) != nil {
			continue
		}
		n++
	}
	return n
}

func (s *series) position() []byte {
	b := make([]byte, 0, 160+8*len(s.recent))
	b = append(b, positionFormat)
	at := func(t instant) { b = binary.AppendVarint(b, int64(t)) }
	f64 := func(v float64) { b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v)) }
	flags := func(fs ...bool) {
		var v byte
		for i, f := range fs {
			if f {
				v |= 1 << i
			}
		}
		b = append(b, v)
	}

	at(s.prevT)
	f64(s.prevV)
	f64(s.prevC)
	b = binary.AppendVarint(b, int64(s.step))
	b = append(b, byte(len(s.recent))) //nolint:gosec // at most history
	for _, x := range s.recent {
		f64(x)
	}
	for _, t := range s.state.times {
		at(t)
	}
	at(s.state.since)
	b = append(b, s.state.bits)
	at(s.last.t)
	f64(s.last.x)
	f64(s.last.kmRatio)
	f64(s.last.lvRatio)
	b = binary.LittleEndian.AppendUint64(b, s.tapeKM)
	b = binary.LittleEndian.AppendUint64(b, s.tapeLV)
	b = append(b, byte(s.taped))                 //nolint:gosec // at most 64
	b = binary.AppendUvarint(b, uint64(s.rises)) //nolint:gosec // a count
	b = binary.AppendUvarint(b, uint64(s.falls)) //nolint:gosec // a count
	at(s.nextTry)
	flags(s.havePrev, s.state.anomalous, s.last.scored, s.last.kmeans, s.last.level)
	return b
}

// resume reads a position into s, or changes nothing when it can't.
func (s *series) resume(b []byte) error {
	if len(b) == 0 || b[0] != positionFormat {
		return fmt.Errorf("a position of another format")
	}
	b = b[1:]
	var err error
	iv := func() int64 {
		v, n := binary.Varint(b)
		if n <= 0 {
			err = errShort
			return 0
		}
		b = b[n:]
		return v
	}
	uv := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			err = errShort
			return 0
		}
		b = b[n:]
		return v
	}
	u64 := func() uint64 {
		if len(b) < 8 {
			err = errShort
			return 0
		}
		v := binary.LittleEndian.Uint64(b)
		b = b[8:]
		return v
	}
	f64 := func() float64 { return math.Float64frombits(u64()) }
	one := func() byte {
		if len(b) < 1 {
			err = errShort
			return 0
		}
		v := b[0]
		b = b[1:]
		return v
	}

	var p series
	p.prevT = instant(iv())
	p.prevV, p.prevC = f64(), f64()
	p.step = durationOf(iv())
	n := int(one())
	if n > history {
		return fmt.Errorf("a run of %d values, longer than %d", n, history)
	}
	p.recent = make([]float64, n, history)
	for i := range p.recent {
		p.recent[i] = f64()
	}
	for i := range p.state.times {
		p.state.times[i] = instant(iv())
	}
	p.state.since = instant(iv())
	p.state.bits = one()
	p.last.t = instant(iv())
	p.last.x, p.last.kmRatio, p.last.lvRatio = f64(), f64(), f64()
	p.tapeKM, p.tapeLV = u64(), u64()
	p.taped = int(one())
	p.rises, p.falls = int(uv()), int(uv()) //nolint:gosec // counts this package wrote
	p.nextTry = instant(iv())
	fl := one()
	if err != nil {
		return err
	}
	p.havePrev, p.state.anomalous, p.last.scored, p.last.kmeans, p.last.level = fl&1 != 0, fl&2 != 0, fl&4 != 0, fl&8 != 0, fl&16 != 0

	s.prevT, s.prevV, s.prevC, s.havePrev, s.step = p.prevT, p.prevV, p.prevC, p.havePrev, p.step
	s.recent, s.state, s.last = p.recent, p.state, p.last
	s.tapeKM, s.tapeLV, s.taped = p.tapeKM, p.tapeLV, min(p.taped, 64)
	s.rises, s.falls, s.nextTry = p.rises, p.falls, p.nextTry
	return nil
}

// durationOf is v nanoseconds, never negative.
func durationOf(v int64) time.Duration { return time.Duration(max(v, 0)) }
