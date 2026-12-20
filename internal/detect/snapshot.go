package detect

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
)

// Snapshot is saved state a restart needs not to read again: a signal's baseline history, or what the log intake
// learned of its usual rates. Fingerprint names the settings it was made with; a snapshot made with others is
// ignored, and the history read again.
type Snapshot struct {
	Name        string
	Fingerprint string
	// Until is how far the state reaches: the end of a signal's history, or the last log line read.
	Until time.Time
	Data  []byte
}

// snapshotFormat changes when the saved data's meaning does, so a snapshot from an older build is read again.
const snapshotFormat = 1

// BaselinePrefix starts the names of the signals' baseline snapshots.
const BaselinePrefix = "baseline/"

// watchState is what a signal's snapshot holds: its history, as long-running Detective would have it.
type watchState struct {
	HistEnd  time.Time
	Step     time.Duration
	Series   []seriesState
	Versions []versionEntry
}

type seriesState struct {
	Labels    map[string]string
	FirstSeen time.Time
	Start     time.Time
	// Values are the history's samples as float32s, NaN where there's none: the samples' most significant bytes,
	// then their second, third and fourth, which compresses far better than the samples one after another.
	Values []byte
	// Detectors is where the series' detectors were, so a signal open at the stop goes on under the looser
	// condition for staying open, instead of having to cross the one for opening again. Snapshots from before it
	// have none, and their series start with no signal open, as before.
	Detectors *detectorState
}

// detectorState is a series' detector state: each detector's state machine, and the deviation episode and restart
// history the detectors keep between evaluations.
type detectorState struct {
	Conds                map[string]condState
	LastSeen             time.Time
	Episode, LastDeviant time.Time
	Settled              bool
	Normal               int
	ZSum                 float64
	ZN                   int
	RestartStart         float64
	HaveStart            bool
	Restarts             []time.Time
}

type condState struct {
	Run           int
	Since, QuietT time.Time
	Quiet         int
	Active        *Signal
}

type versionEntry struct {
	Key, Value string
	At         time.Time
}

// fingerprint names the settings a signal's history depends on: its query, how series map onto entities, and the
// history's step and length. Thresholds and detectors don't change the history, so tuning them keeps it.
func (w *watch) fingerprint() string {
	return hash(struct {
		Format       int
		Query        string
		Source       string
		Keep         []string
		Require      string
		Levels       *config.Levels
		VersionLabel string
		Mapping      inventory.MappingFor
		Step         time.Duration
		BaselineDays int
	}{snapshotFormat, w.query, w.source, w.sig.Keep, w.sig.Require, w.sig.Levels, w.sig.VersionLabel, w.mapping.For(w.source), w.set.HistoryStep, w.set.BaselineDays})
}

// legacyFingerprint is the fingerprint v0.4 and earlier saved, over the whole entity mapping: a snapshot with it is
// taken up while the settings are the same, so the first start after the change doesn't read every signal's history
// again. Drop it a release on.
func (w *watch) legacyFingerprint() string {
	return hash(struct {
		Format       int
		Query        string
		Source       string
		Keep         []string
		Require      string
		Levels       *config.Levels
		VersionLabel string
		Mapping      inventory.Mapping
		Step         time.Duration
		BaselineDays int
	}{snapshotFormat, w.query, w.source, w.sig.Keep, w.sig.Require, w.sig.Levels, w.sig.VersionLabel, w.mapping, w.set.HistoryStep, w.set.BaselineDays})
}

func hash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// Snapshots returns each signal's baseline history, for a restart to start from. Signals that haven't read their
// history yet have none.
func (e *Engine) Snapshots() ([]Snapshot, error) {
	var out []Snapshot
	for _, w := range e.watches {
		if w.histEnd.IsZero() {
			continue
		}
		st := watchState{HistEnd: w.histEnd, Step: w.set.HistoryStep}
		keys := make([]string, 0, len(w.series))
		for k := range w.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := w.series[k]
			if s.hist.empty() && s.firstSeen.IsZero() {
				continue
			}
			st.Series = append(st.Series, seriesState{
				Labels: s.labels, FirstSeen: s.firstSeen, Start: s.hist.start, Values: shuffle(s.hist.v), Detectors: s.detectorState(),
			})
		}
		for k, v := range w.versions {
			st.Versions = append(st.Versions, versionEntry{Key: k, Value: v.value, At: v.at})
		}
		sort.Slice(st.Versions, func(i, j int) bool { return st.Versions[i].Key < st.Versions[j].Key })
		data, err := encode(st)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", w.sig.Name, err)
		}
		out = append(out, Snapshot{Name: BaselinePrefix + w.sig.Name, Fingerprint: w.fingerprint(), Until: w.histEnd, Data: data})
	}
	return out, nil
}

// Restored says, for each signal, whether its history came from a snapshot, and why not when it didn't: the
// history is then read whole, as on a first start.
type Restored struct {
	Signals []string
	// Cold maps a signal to why its snapshot wasn't used.
	Cold map[string]string
	// Active counts the signals the snapshots had open, which KeepActive sorts out.
	Active int
}

// Restore starts the signals' history from snapshots made by an earlier run, so the first evaluation reads only
// what's newer. A snapshot made with other settings, or older than the baseline window, is ignored.
func (e *Engine) Restore(ctx context.Context, snaps []Snapshot, now time.Time) Restored {
	byName := map[string]Snapshot{}
	for _, s := range snaps {
		byName[s.Name] = s
	}
	res := Restored{Cold: map[string]string{}}
	for _, w := range e.watches {
		reason := w.restore(byName[BaselinePrefix+w.sig.Name], now)
		if reason != "" {
			res.Cold[w.sig.Name] = reason
			w.log.DebugContext(ctx, "baselines not restored", "reason", reason)
			continue
		}
		res.Signals = append(res.Signals, w.sig.Name)
		active := 0
		for _, s := range w.series {
			for _, c := range s.conds {
				if c.active != nil {
					active++
				}
			}
		}
		res.Active += active
		w.log.DebugContext(ctx, "baselines restored", "series", len(w.series), "until", w.histEnd.UTC(), "signals_active", active)
	}
	return res
}

// restore loads snap into w, or returns why it can't.
func (w *watch) restore(snap Snapshot, now time.Time) string {
	retain := time.Duration(w.set.BaselineDays) * 24 * time.Hour
	switch {
	case snap.Name == "":
		return "no saved history"
	case snap.Fingerprint != w.fingerprint() && snap.Fingerprint != w.legacyFingerprint():
		return "the signal's query or the history settings changed"
	case snap.Until.Before(now.Add(-retain)):
		return "the saved history is older than the baseline window"
	case snap.Until.After(now):
		return "the saved history ends in the future"
	}
	var st watchState
	if err := decode(snap.Data, &st); err != nil {
		return "the saved history can't be read: " + err.Error()
	}
	if st.Step != w.set.HistoryStep {
		return "the saved history has another step"
	}
	for _, ss := range st.Series {
		s := w.get(ss.Labels)
		if s == nil {
			continue
		}
		s.hist, s.firstSeen = &grid{start: ss.Start, step: st.Step, v: unshuffle(ss.Values)}, ss.FirstSeen
		if ss.Detectors != nil {
			s.restoreDetectors(*ss.Detectors)
		}
	}
	for _, v := range st.Versions {
		w.versions[v.Key] = versionState{value: v.Value, at: v.At}
	}
	w.histEnd = st.HistEnd
	return ""
}

func (s *series) detectorState() *detectorState {
	d := &detectorState{
		Conds: map[string]condState{}, LastSeen: s.lastSeen, Episode: s.episode, LastDeviant: s.lastDeviant, Settled: s.settled,
		Normal: s.normal, ZSum: s.zSum, ZN: s.zN, RestartStart: s.start, HaveStart: s.haveStart, Restarts: s.restarts,
	}
	for name, c := range s.conds {
		cs := condState{Run: c.run, Since: c.since, Quiet: c.quiet, QuietT: c.quietT}
		if c.active != nil {
			a := *c.active
			cs.Active = &a
		}
		d.Conds[name] = cs
	}
	return d
}

// restoreDetectors loads d into s, for the detectors the signal still has.
func (s *series) restoreDetectors(d detectorState) {
	s.lastSeen, s.episode, s.lastDeviant, s.settled, s.normal, s.zSum = d.LastSeen, d.Episode, d.LastDeviant, d.Settled, d.Normal, d.ZSum
	s.zN = d.ZN
	s.start, s.haveStart, s.restarts = d.RestartStart, d.HaveStart, d.Restarts
	for name, cs := range d.Conds {
		c, ok := s.conds[name]
		if !ok {
			continue
		}
		c.run, c.since, c.quiet, c.quietT, c.active = cs.Run, cs.Since, cs.Quiet, cs.QuietT, cs.Active
	}
}

// shuffle writes vs as their most significant bytes, then the next, and so on.
func shuffle(vs []float32) []byte {
	n := len(vs)
	out := make([]byte, 4*n)
	for i, x := range vs {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], math.Float32bits(x))
		for j := range b {
			out[j*n+i] = b[j]
		}
	}
	return out
}

// unshuffle reverses shuffle.
func unshuffle(data []byte) []float32 {
	n := len(data) / 4
	out := make([]float32, n)
	for i := range out {
		out[i] = math.Float32frombits(binary.BigEndian.Uint32([]byte{data[i], data[n+i], data[2*n+i], data[3*n+i]}))
	}
	return out
}

// IntakeSnapshot names the log intake's snapshot.
const IntakeSnapshot = "intake"

// intakeState is what the log intake's snapshot holds: what it learned of its error templates' usual rates.
type intakeState struct {
	ReadTo time.Time
	Counts map[string]map[int64]int
	Recent map[string][]time.Time
}

// fingerprint names the settings the intake's counts depend on: the scopes and how streams map onto entities.
func (in *Intake) fingerprint() string {
	scopes := make([][2]string, 0, len(in.scopes))
	for _, s := range in.scopes {
		scopes = append(scopes, [2]string{s.Name, s.Logs})
	}
	return hash(struct {
		Format  int
		Scopes  [][2]string
		Mapping inventory.MappingFor
	}{snapshotFormat, scopes, in.mapping.For(inventory.SourceLoki)})
}

// legacyFingerprint is the fingerprint v0.4 and earlier saved, over the whole entity mapping; see
// watch.legacyFingerprint. Drop it a release on.
func (in *Intake) legacyFingerprint() string {
	scopes := make([][2]string, 0, len(in.scopes))
	for _, s := range in.scopes {
		scopes = append(scopes, [2]string{s.Name, s.Logs})
	}
	return hash(struct {
		Format  int
		Scopes  [][2]string
		Mapping inventory.Mapping
	}{snapshotFormat, scopes, in.mapping})
}

// Snapshot returns what the intake learned of its templates' usual rates and how far it read, for a restart to
// start from. The templates themselves are saved with State.
func (in *Intake) Snapshot() (Snapshot, error) {
	data, err := encode(intakeState{ReadTo: in.readTo, Counts: in.counts, Recent: in.recent})
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Name: IntakeSnapshot, Fingerprint: in.fingerprint(), Until: in.readTo, Data: data}, nil
}

// RestoreSnapshot loads the usual rates an earlier run learned, after Restore loaded its templates, and returns how
// far that run read, from where Seed should go on. It returns why not when snap was made with other settings, or
// can't be read: Seed then reads the history it always has.
func (in *Intake) RestoreSnapshot(snap Snapshot) (time.Time, string) {
	switch {
	case snap.Name == "":
		return time.Time{}, "no saved rates"
	case snap.Fingerprint != in.fingerprint() && snap.Fingerprint != in.legacyFingerprint():
		return time.Time{}, "the scopes or the entity settings changed"
	}
	var st intakeState
	if err := decode(snap.Data, &st); err != nil {
		return time.Time{}, "the saved rates can't be read: " + err.Error()
	}
	if st.ReadTo.IsZero() {
		return time.Time{}, "the saved rates were never read up to anywhere"
	}
	for k, v := range st.Counts {
		in.counts[k] = v
	}
	for k, v := range st.Recent {
		in.recent[k] = v
	}
	in.readTo = st.ReadTo
	return st.ReadTo, ""
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// encode writes v as gzipped gob.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	zw, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if err := gob.NewEncoder(zw).Encode(v); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// decode reads gzipped gob into v.
func decode(data []byte, v any) error {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer zr.Close()
	return gob.NewDecoder(zr).Decode(v)
}
