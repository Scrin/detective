// Package correlate groups related signals into candidates: one possible incident each, with the changes that
// preceded it and whether it has happened at this time of day before.
package correlate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/traces"
)

// Timing.
const (
	// Linger keeps a candidate open after its last signal ends, so a flapping problem stays one candidate.
	Linger = 30 * time.Minute
	// ChangeWindow is how far before a candidate changes are attached as possible causes.
	ChangeWindow = 2 * time.Hour
	// RecurrenceDays is how many previous days are checked for the same candidate at the same time of day.
	RecurrenceDays = 7
	// RecurrenceSlack is how far from the same time of day a previous occurrence may be.
	RecurrenceSlack = time.Hour
	// WaveWindow groups the same signal starting on many entities at once, such as every container a deploy
	// recreated, or every probe a config change removed.
	WaveWindow = 5 * time.Minute
	// JoinWindow is how close in start time signals on neighbouring entities must be to join one candidate. Signals
	// of the same workload join for as long as the candidate is open; neighbours only when they start together, so
	// a long outage doesn't swallow everything else that happens on its host. A workload without a scope, such as a
	// trace service without a host, names that workload on every scope, so with the workload on a scope it's a
	// neighbour, not the same workload: they join only when they start together.
	JoinWindow = 30 * time.Minute
	// HostWindow is how close in start time two signals related only through their host must be to join: one on an
	// entity without a workload, such as the host's node_exporter or a scrape check, and one of another group on the
	// same host. Shorter than JoinWindow: on a busy host something starts within half an hour of anything, and such a
	// join can put unrelated problems in one candidate, which triage then explains by the wrong cause. A signal it
	// leaves apart still sees its host's changes, such as a rollout's restarts, which attach as before.
	HostWindow = 10 * time.Minute
)

// Candidate is a group of related signals: one possible incident.
type Candidate struct {
	ID string `json:"id"`
	// Fingerprint identifies the same problem across occurrences: its primary signal's detector, name and series.
	Fingerprint string    `json:"fingerprint"`
	Start       time.Time `json:"start"`
	// End is zero while the candidate is open.
	End time.Time `json:"end,omitzero"`
	// LastActive is when a signal of the candidate was last active.
	LastActive time.Time       `json:"last_active"`
	Signals    []detect.Signal `json:"signals"`
	Changes    []detect.Change `json:"changes,omitempty"`
	// Recurrence lists earlier days with the same fingerprint at about the same time of day.
	Recurrence []time.Time `json:"recurrence,omitempty"`
	// Critical means a signal justifies critical severity on its own.
	Critical bool   `json:"critical,omitempty"`
	Title    string `json:"title"`
	// Suppressed is the suppression rule that holds the candidate back, if any. The runner sets it from the
	// configuration's rules each time it saves the candidate; the correlator leaves it.
	Suppressed *Suppression `json:"suppressed,omitempty"`
	// Sealed means the candidate takes no new signals, as it has had all the judgements it gets and a signal that
	// joined would never be judged: anything that links to it opens a candidate of its own or joins another. Later
	// occurrences of its own signals still join, such as one that flaps or comes back after a restart. Seal sets it.
	Sealed bool `json:"sealed,omitempty"`
	// Notified means the candidate's finding has notified, or would have in shadow mode: it's never folded into
	// another candidate, which would end its alert while the other was judged again and notified the same problem
	// afresh. Candidates a signal links it with are folded into it instead. MarkNotified sets it.
	Notified bool `json:"notified,omitempty"`
	// Ordinary is what the trial rule for ordinary bursts would do with the candidate, when it's on and a burst opened
	// the candidate. MarkOrdinary sets it.
	Ordinary *Ordinary `json:"ordinary,omitempty"`
}

// Suppression is a suppression rule holding a candidate back: its name, its action (quiet or skip_triage) and its
// reason, as the configuration gives them.
type Suppression struct {
	Rule   string `json:"rule"`
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// Open reports whether the candidate hasn't ended.
func (c *Candidate) Open() bool { return c.End.IsZero() }

// Short is the ID people use, in the CLI and the web UI's URLs. Its finding has the same one.
func (c *Candidate) Short() string { return ShortID(c.ID) }

// ShortID is the short form of a candidate's or finding's ID: the first 4 bytes of its SHA-256, in hex.
func ShortID(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:4])
}

// Active reports whether a signal of the candidate is still active; one that only joins doesn't count.
func (c *Candidate) Active() bool {
	for _, s := range c.Signals {
		if s.Active() && !s.JoinOnly {
			return true
		}
	}
	return false
}

// The parts a detector's signals can play in a candidate, as Role names them.
const (
	// RoleAlone: the detector's signals are all the candidate has.
	RoleAlone = "alone"
	// RoleLed: one of its signals opened the candidate, and other detectors' joined.
	RoleLed = "led"
	// RoleJoined: its signals joined a candidate another detector's signal opened.
	RoleJoined = "joined"
)

// Role returns the part detector's signals played in the candidate: RoleAlone, RoleLed or RoleJoined, or "" when it
// has none of them. The signal that opened a candidate is its first, merges and restarts included.
func (c *Candidate) Role(detector string) string {
	var mine, others bool
	for _, s := range c.Signals {
		if s.Detector == detector {
			mine = true
		} else {
			others = true
		}
	}
	switch {
	case !mine:
		return ""
	case !others:
		return RoleAlone
	case c.Signals[0].Detector == detector:
		return RoleLed
	}
	return RoleJoined
}

// Primary returns the signal that best describes the candidate.
func (c *Candidate) Primary() detect.Signal {
	best := c.Signals[0]
	for _, s := range c.Signals[1:] {
		if rank(s) > rank(best) {
			best = s
		}
	}
	return best
}

// detectorRank orders detectors by how directly they point at a problem. A signature names the problem outright.
var detectorRank = map[string]int{
	detect.DetectorSignature:  7,
	config.DetectorSaturation: 6,
	config.DetectorHealth:     5,
	config.DetectorRestart:    4,
	detect.DetectorTemplate:   3,
	traces.DetectorName:       3,
	config.DetectorAbsence:    3,
	config.DetectorShift:      2,
	config.DetectorDeviation:  1,
}

func rank(s detect.Signal) float64 {
	if s.JoinOnly {
		return -1 // evidence, never what a candidate is about
	}
	r := float64(detectorRank[s.Detector]) * 1000
	if s.Critical {
		r += 10000
	}
	return r + min(s.Score, 999)
}

// Merge says that a signal linked two open candidates, and the newer was folded into the older.
type Merge struct {
	ID   string
	Into string
}

// Join says that a signal joined an open candidate, and why: in words for the log, and as one of the Link
// constants for metrics.
type Join struct {
	Signal, Candidate, Why, Reason string
}

// Why a signal joined a candidate.
const (
	LinkSameWorkload  = "same_workload"
	LinkAfterRestart  = "after_restart"
	LinkHostWide      = "host_wide"
	LinkRelatedEntity = "related_entity"
	LinkHostLevel     = "host_level"
	LinkWave          = "wave"
	LinkAlert         = "alert"
)

// linkReasons names what link says.
var linkReasons = map[string]string{
	"the same workload":                                            LinkSameWorkload,
	afterRestart:                                                   LinkAfterRestart,
	"a host-wide signal on the same scope":                         LinkHostWide,
	"a related entity within the join window":                      LinkRelatedEntity,
	"a signal on the same host within the host window":             LinkHostLevel,
	"the same signal starting together on the same scope or group": LinkWave,
	"an alert on the same entity":                                  LinkAlert,
}

// Refusal says that a signal would have joined an open candidate through its member Through, and why it didn't: one
// of the Refused constants.
type Refusal struct {
	Signal, Candidate, Through, Reason string
}

// Why a signal didn't join a candidate it links to.
const (
	// RefusedJoinOnly: the member only joined the candidate, as evidence, which draws no other signals in.
	RefusedJoinOnly = "join_only"
	// RefusedNoScope: the member has no scope, such as a trace service without a host, which names the same workload
	// on every scope, and the signal's scope is new to the candidate; or the signal has no scope and would merge
	// candidates on other scopes.
	RefusedNoScope = "no_scope"
	// RefusedSealed: the candidate is sealed, and the signal isn't one of its own.
	RefusedSealed = "sealed"
	// RefusedNotified: the candidate's finding has notified, as has the one the signal joined, so the two aren't
	// folded together: each keeps its alert.
	RefusedNotified = "notified"
)

// Attach says that a change was attached to a candidate, for the log.
type Attach struct {
	Candidate string
	Change    detect.Change
}

// Correlator turns the engine's signals into candidates.
type Correlator struct {
	loc  *time.Location
	open []*Candidate
	// changes are the changes of the last keep, ChangeWindow or longer (KeepChanges).
	changes []detect.Change
	keep    time.Duration
	// absorbed collects the candidates folded into others during one Update; joins and attached, the signals that
	// joined candidates and the changes attached to them.
	absorbed []absorbed
	joins    []Join
	refused  []Refusal
	attached []Attach
	// seen holds the start times of earlier candidates by fingerprint, for recurrence.
	seen map[string][]time.Time
	// resumed holds the signals an earlier run left active, which Resume ended at its stop, by signalKey.
	resumed map[string]bool
	// waiting holds the signals that only join and found no candidate to, while they're live, for one that opens.
	waiting []detect.Signal
	seq     int
}

// New returns a correlator that measures time of day in loc.
func New(loc *time.Location) *Correlator {
	return &Correlator{loc: loc, keep: ChangeWindow, seen: map[string][]time.Time{}, resumed: map[string]bool{}}
}

// KeepChanges keeps changes for d when that's longer than ChangeWindow, for signals that open a candidate long after
// they began, as the learned models' may: the changes before such a signal are still there to explain it (ChangeOn)
// and to attach to its candidate.
func (c *Correlator) KeepChanges(d time.Duration) { c.keep = max(ChangeWindow, d) }

// Resume puts back the candidates an earlier run left open; stopped is its last evaluation. going are the signals
// the engine took over from that run, still open: those stay open in their candidates. Every other signal still
// active then ends at stopped, since its state went with that run, and its candidate lingers as one whose signals
// have ended. A detector opens such a signal again soon after a restart, and when it does within Linger, it joins
// the candidate, wherever its entity is: the restart doesn't split one problem into two candidates.
func (c *Correlator) Resume(cs []Candidate, stopped time.Time, going []detect.Signal) {
	on := map[string]bool{}
	for _, s := range going {
		on[signalKey(s)] = true
	}
	for _, cand := range cs {
		cand.Signals = slices.Clone(cand.Signals)
		cand.Changes = slices.Clone(cand.Changes)
		cand.Recurrence = slices.Clone(cand.Recurrence)
		end := laterOf(cand.LastActive, stopped)
		for i := range cand.Signals {
			if s := &cand.Signals[i]; s.Active() && !on[signalKey(*s)] {
				s.End = end
				cand.LastActive = end
				c.resumed[signalKey(*s)] = true
			}
		}
		c.open = append(c.open, &cand)
	}
}

// signalKey tells apart the occurrences of a signal, which share its ID.
func signalKey(s detect.Signal) string { return s.Key() }

// Remember loads the start times of earlier candidates, such as from storage, for recurrence.
func (c *Correlator) Remember(starts map[string][]time.Time) {
	for fp, ts := range starts {
		c.seen[fp] = append(c.seen[fp], ts...)
	}
}

type absorbed struct{ from, into *Candidate }

// Update applies one evaluation's result, whose steps run up to now. It returns snapshots of the candidates that
// opened and those that closed, and the earlier candidates that were folded into others, whose signals now show in
// those. A candidate that opened and was folded within one Update is in neither list.
func (c *Correlator) Update(res detect.Result, now time.Time) (opened, closed []Candidate, merged []Merge) {
	c.absorbed, c.joins, c.refused, c.attached = nil, nil, nil, nil
	type event struct {
		at     time.Time
		order  int
		signal *detect.Signal
		change *detect.Change
		ended  bool
	}
	var events []event
	for i := range res.Changes {
		events = append(events, event{at: res.Changes[i].At, order: 0, change: &res.Changes[i]})
	}
	for i := range res.Opened {
		events = append(events, event{at: res.Opened[i].Start, order: 1, signal: &res.Opened[i]})
	}
	for i := range res.Closed {
		events = append(events, event{at: res.Closed[i].End, order: 2, signal: &res.Closed[i], ended: true})
	}
	sort.SliceStable(events, func(i, j int) bool {
		if !events[i].at.Equal(events[j].at) {
			return events[i].at.Before(events[j].at)
		}
		return events[i].order < events[j].order
	})

	isNew := map[*Candidate]bool{}
	for _, ev := range events {
		closed = append(closed, c.expire(ev.at)...)
		switch {
		case ev.change != nil:
			c.addChange(*ev.change)
		case ev.ended:
			c.end(*ev.signal)
		default:
			if cand := c.add(*ev.signal); cand != nil {
				isNew[cand] = true
			}
		}
	}
	closed = append(closed, c.expire(now)...)
	gone := map[*Candidate]bool{}
	for _, a := range c.absorbed {
		gone[a.from] = true
		if !isNew[a.from] {
			merged = append(merged, Merge{ID: a.from.ID, Into: a.into.ID})
		}
	}
	for cand := range isNew {
		if cand.Open() && !gone[cand] {
			opened = append(opened, c.snapshot(cand))
		}
	}
	sort.Slice(opened, func(i, j int) bool { return opened[i].Start.Before(opened[j].Start) })
	return opened, closed, merged
}

// Joins returns the signals that joined open candidates during the last Update, and why.
func (c *Correlator) Joins() []Join { return c.joins }

// Refused returns the links to open candidates refused during the last Update, and why.
func (c *Correlator) Refused() []Refusal { return c.refused }

// Attached returns the changes attached to candidates during the last Update.
func (c *Correlator) Attached() []Attach { return c.attached }

// Refresh replaces the snapshots of signals that are still active with newer ones, so open candidates carry their
// signals' peaks, and a forecast that has come close enough to justify critical makes its candidate critical.
func (c *Correlator) Refresh(active []detect.Signal) {
	now := make(map[string]detect.Signal, len(active))
	for _, s := range active {
		now[signalKey(s)] = s
	}
	for _, cand := range c.open {
		for i, s := range cand.Signals {
			if n, ok := now[signalKey(s)]; ok && s.Active() {
				cand.Signals[i] = n
				cand.Critical = cand.Critical || n.Critical
			}
		}
	}
	for i, w := range c.waiting {
		if n, ok := now[signalKey(w)]; ok && w.Active() {
			c.waiting[i] = n
		}
	}
}

// Seal stops the open candidate id taking new signals; see Candidate.Sealed. It reports whether the candidate was
// open and not sealed already.
func (c *Correlator) Seal(id string) bool {
	for _, cand := range c.open {
		if cand.ID == id && !cand.Sealed {
			cand.Sealed = true
			return true
		}
	}
	return false
}

// MarkNotified records that the open candidate id's finding has notified, or would have in shadow mode; see
// Candidate.Notified. It reports whether the candidate was open and not marked already.
func (c *Correlator) MarkNotified(id string) bool {
	for _, cand := range c.open {
		if cand.ID == id && !cand.Notified {
			cand.Notified = true
			return true
		}
	}
	return false
}

// Open returns snapshots of the open candidates.
func (c *Correlator) Open() []Candidate {
	out := make([]Candidate, 0, len(c.open))
	for _, cand := range c.open {
		out = append(out, c.snapshot(cand))
	}
	return out
}

func (c *Correlator) snapshot(cand *Candidate) Candidate {
	s := *cand
	s.Signals = slices.Clone(cand.Signals)
	s.Changes = slices.Clone(cand.Changes)
	s.Recurrence = slices.Clone(cand.Recurrence)
	p := s.Primary()
	s.Title = p.Summary
	// A signal that ended and opened again within the candidate counts once.
	ids := map[string]bool{}
	for _, sig := range s.Signals {
		ids[sig.ID] = true
	}
	if n := len(ids) - 1; n > 0 {
		s.Title += fmt.Sprintf(" (+%d related)", n)
	}
	return s
}

// add places a newly opened signal. It returns the candidate when the signal started a new one. A signal sent again,
// such as one that only joined and may now open a candidate, takes the place of its earlier self.
func (c *Correlator) add(s detect.Signal) *Candidate {
	key := signalKey(s)
	for _, cand := range c.open {
		for i := range cand.Signals {
			if signalKey(cand.Signals[i]) == key {
				cand.Signals[i] = s
				return nil
			}
		}
	}
	c.waiting = slices.DeleteFunc(c.waiting, func(w detect.Signal) bool { return signalKey(w) == key })
	var near []*Candidate
	why, reasons, via := map[*Candidate]string{}, map[*Candidate]string{}, map[*Candidate]string{}
	for _, cand := range c.open {
		var refused Refusal
		for _, o := range cand.Signals {
			r := c.link(o, s)
			if r == "" || !live(o, s.Start) {
				continue
			}
			if no := through(cand, o, s); no != "" {
				if refused.Reason == "" {
					refused = Refusal{Signal: s.ID, Candidate: cand.ID, Through: o.ID, Reason: no}
				}
				continue
			}
			near = append(near, cand)
			why[cand], reasons[cand], via[cand] = r+" as "+o.ID, linkReasons[r], o.ID
			refused = Refusal{}
			break
		}
		if refused.Reason != "" {
			c.refused = append(c.refused, refused)
		}
	}
	if len(near) == 0 {
		if s.JoinOnly {
			c.waiting = append(c.waiting, s)
			return nil
		}
		c.seq++
		cand := &Candidate{Start: s.Start, LastActive: s.Start, Signals: []detect.Signal{s}, Critical: s.Critical}
		cand.Fingerprint = fingerprint(s)
		cand.ID = fmt.Sprintf("%s@%d", cand.Fingerprint, s.Start.Unix())
		cand.Recurrence = c.recurrence(cand.Fingerprint, s.Start)
		c.attachChanges(cand, s.Entity, s.Start.Add(-ChangeWindow))
		c.open = append(c.open, cand)
		c.takeWaiting(cand, s)
		return cand
	}
	// Merge every linked candidate into the oldest; a signal without a scope merges only candidates on its scopes,
	// unless it has none yet. A sealed candidate takes back its own signal and merges nothing: what else the signal
	// links to stays apart. So does the candidate of a signal back after a restart: one that starts anew, as after a
	// crash, also links to whatever started near it on its host, and would draw that into a problem it's no part of.
	into := near[0]
	if i := slices.IndexFunc(near, func(x *Candidate) bool { return x.Sealed }); i >= 0 {
		into, near = near[i], near[i:i+1]
	}
	for i, x := range near {
		if o, ok := c.earlierSelf(x, s); ok {
			into, near = x, near[i:i+1]
			why[x], reasons[x] = afterRestart+" as "+o.ID, LinkAfterRestart
			break
		}
	}
	// A candidate whose finding notified isn't folded into another, which would end its alert while the other, judged
	// again, notified the same problem under its own ID: the others are folded into it, and another that notified
	// too stays apart.
	if i := slices.IndexFunc(near, func(x *Candidate) bool { return x.Notified }); i > 0 {
		into, near = near[i], append([]*Candidate{near[i]}, slices.Delete(slices.Clone(near), i, i+1)...)
	}
	for _, other := range near[1:] {
		if other.Notified {
			c.refused = append(c.refused, Refusal{Signal: s.ID, Candidate: other.ID, Through: via[other], Reason: RefusedNotified})
			continue
		}
		if s.Entity.Scope.Value == "" {
			if in, more := into.scopes(), other.scopes(); len(in) > 0 && !subset(more, in) {
				c.refused = append(c.refused, Refusal{Signal: s.ID, Candidate: other.ID, Through: via[other], Reason: RefusedNoScope})
				continue
			}
		}
		into.Signals = append(into.Signals, other.Signals...)
		for _, ch := range other.Changes {
			if !slices.ContainsFunc(into.Changes, func(x detect.Change) bool { return sameChange(x, ch) }) {
				into.Changes = append(into.Changes, ch)
			}
		}
		into.Critical = into.Critical || other.Critical
		into.LastActive = laterOf(into.LastActive, other.LastActive)
		c.open = slices.DeleteFunc(c.open, func(x *Candidate) bool { return x == other })
		c.absorbed = append(c.absorbed, absorbed{from: other, into: into})
	}
	into.Signals = append(into.Signals, s)
	into.Critical = into.Critical || s.Critical
	if !s.JoinOnly {
		into.LastActive = laterOf(into.LastActive, s.Start)
	}
	c.joins = append(c.joins, Join{Signal: s.ID, Candidate: into.ID, Why: why[into], Reason: reasons[into]})
	c.attachChanges(into, s.Entity, into.Start.Add(-ChangeWindow))
	if !s.JoinOnly && !into.Sealed {
		c.takeWaiting(into, s)
	}
	return nil
}

// takeWaiting joins to cand the waiting signals that link to s, its newest member.
func (c *Correlator) takeWaiting(cand *Candidate, s detect.Signal) {
	c.waiting = slices.DeleteFunc(c.waiting, func(w detect.Signal) bool {
		r := c.link(w, s)
		if r == "" || !live(w, s.Start) || through(cand, s, w) != "" {
			return false
		}
		cand.Signals = append(cand.Signals, w)
		c.joins = append(c.joins, Join{Signal: w.ID, Candidate: cand.ID, Why: r + " as " + s.ID, Reason: linkReasons[r]})
		return true
	})
}

// through says why s may not join cand through its member o, or "" when it may. A sealed candidate takes only later
// occurrences of its own signals. A member that only joined is evidence, not a bridge: nothing joins through it but a
// later occurrence of itself. A member without a scope, such as a trace service without a host, names its workload
// on every scope: through it, a signal joins only on a scope the candidate's other members have, or when they have
// none.
func through(cand *Candidate, o, s detect.Signal) string {
	if cand.Sealed && o.ID != s.ID {
		return RefusedSealed
	}
	if o.JoinOnly && o.ID != s.ID {
		return RefusedJoinOnly
	}
	if o.Entity.Scope.Value == "" && s.Entity.Scope.Value != "" {
		if in := cand.scopes(); len(in) > 0 && !in[s.Entity.Scope.Value] {
			return RefusedNoScope
		}
	}
	return ""
}

// scopes are the scopes of the candidate's members that can open one: those it spans by its own signals, not by
// the evidence that joined it.
func (c *Candidate) scopes() map[string]bool {
	out := map[string]bool{}
	for _, s := range c.Signals {
		if !s.JoinOnly && s.Entity.Scope.Value != "" {
			out[s.Entity.Scope.Value] = true
		}
	}
	return out
}

func subset(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// end records that a signal ended.
func (c *Correlator) end(s detect.Signal) {
	for _, cand := range c.open {
		for i := range cand.Signals {
			if cand.Signals[i].ID == s.ID && cand.Signals[i].Start.Equal(s.Start) {
				cand.Signals[i] = s
				cand.Critical = cand.Critical || s.Critical
				if !s.JoinOnly {
					cand.LastActive = laterOf(cand.LastActive, s.End)
				}
				return
			}
		}
	}
	for i := range c.waiting {
		if signalKey(c.waiting[i]) == signalKey(s) {
			c.waiting[i] = s
			return
		}
	}
}

// expire closes candidates whose signals have all ended and stayed quiet for Linger.
func (c *Correlator) expire(now time.Time) []Candidate {
	var closed []Candidate
	kept := c.open[:0]
	for _, cand := range c.open {
		if cand.Active() || now.Sub(cand.LastActive) < Linger {
			kept = append(kept, cand)
			continue
		}
		cand.End = cand.LastActive
		c.seen[cand.Fingerprint] = append(c.seen[cand.Fingerprint], cand.Start)
		for _, s := range cand.Signals {
			delete(c.resumed, signalKey(s))
		}
		closed = append(closed, c.snapshot(cand))
	}
	c.open = kept
	c.waiting = slices.DeleteFunc(c.waiting, func(w detect.Signal) bool { return !live(w, now) })
	// Older changes are taken to be too old for the signals still to come.
	cut := now.Add(-c.keep)
	c.changes = slices.DeleteFunc(c.changes, func(ch detect.Change) bool { return ch.At.Before(cut) })
	return closed
}

func (c *Correlator) addChange(ch detect.Change) {
	c.changes = append(c.changes, ch)
	for _, cand := range c.open {
		if slices.ContainsFunc(cand.Signals, func(s detect.Signal) bool { return applies(ch, s.Entity) }) &&
			!slices.ContainsFunc(cand.Changes, func(x detect.Change) bool { return sameChange(x, ch) }) {
			cand.Changes = append(cand.Changes, ch)
			c.attached = append(c.attached, Attach{Candidate: cand.ID, Change: ch})
		}
	}
}

func (c *Correlator) attachChanges(cand *Candidate, e inventory.Entity, since time.Time) {
	for _, ch := range c.changes {
		if !ch.At.Before(since) && applies(ch, e) && !slices.ContainsFunc(cand.Changes, func(x detect.Change) bool { return sameChange(x, ch) }) {
			cand.Changes = append(cand.Changes, ch)
			c.attached = append(c.attached, Attach{Candidate: cand.ID, Change: ch})
		}
	}
	sort.Slice(cand.Changes, func(i, j int) bool { return cand.Changes[i].At.Before(cand.Changes[j].At) })
}

// recurrence lists earlier days on which the same fingerprint started at about the same local time.
func (c *Correlator) recurrence(fp string, start time.Time) []time.Time {
	var out []time.Time
	local := start.In(c.loc)
	for d := 1; d <= RecurrenceDays; d++ {
		same := local.AddDate(0, 0, -d)
		for _, t := range c.seen[fp] {
			if diff := t.Sub(same); diff >= -RecurrenceSlack && diff <= RecurrenceSlack {
				out = append(out, t)
				break
			}
		}
	}
	// Forget what recurrence can no longer use.
	cut := start.AddDate(0, 0, -RecurrenceDays-1)
	c.seen[fp] = slices.DeleteFunc(c.seen[fp], func(t time.Time) bool { return t.Before(cut) })
	return out
}

// seriesDetectors raise signals about a series; config.Detectors' others record changes.
var seriesDetectors = []string{
	config.DetectorDeviation, config.DetectorShift, config.DetectorSaturation, config.DetectorAbsence, config.DetectorRestart,
	config.DetectorHealth,
}

// Related returns the fingerprints of the same problem as fingerprint, which comes first: the same signal on the same
// series, whichever detector found it, and the same log template on the same stream, whether it was new or above its
// usual rate.
func Related(fingerprint string) []string {
	out := []string{fingerprint}
	det, rest, ok := strings.Cut(fingerprint, "/")
	if !ok {
		return out
	}
	switch {
	case det == detect.DetectorTemplate:
		kind, tail, ok := strings.Cut(rest, "/")
		kinds := []string{detect.TemplateNew, detect.TemplateRate}
		if !ok || !slices.Contains(kinds, kind) {
			return out
		}
		for _, k := range kinds {
			if k != kind {
				out = append(out, det+"/"+k+"/"+tail)
			}
		}
	case slices.Contains(seriesDetectors, det):
		for _, d := range seriesDetectors {
			if d != det {
				out = append(out, d+"/"+rest)
			}
		}
	}
	return out
}

// Detector is the detector that a fingerprint's signal came from.
func Detector(fingerprint string) string {
	det, _, _ := strings.Cut(fingerprint, "/")
	return det
}

func fingerprint(s detect.Signal) string {
	return s.Detector + "/" + s.Name + "/" + s.Entity.String() + keptLabels(s)
}

func keptLabels(s detect.Signal) string {
	var parts []string
	for k, v := range s.Labels {
		if k != s.Entity.Scope.Label && k != s.Entity.Group.Label && k != s.Entity.Workload.Label {
			parts = append(parts, k+"="+v)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return "{" + strings.Join(parts, ",") + "}"
}

// live reports whether o can still draw new signals at t: it's active, or ended less than Linger ago. Only live
// signals link, so a candidate that one long signal keeps open doesn't gather everything near its earlier members.
func live(o detect.Signal, t time.Time) bool {
	return o.Active() || t.Sub(o.End) < Linger
}

// afterRestart is the link of a signal to its earlier self, which a restart ended.
const afterRestart = "the same signal, after a restart"

// link is the package's link, and also joins a signal to the same signal that a restart ended.
func (c *Correlator) link(o, s detect.Signal) string {
	if o.ID == s.ID && c.resumed[signalKey(o)] {
		return afterRestart
	}
	return link(o, s)
}

// earlierSelf returns cand's member that s is again after a restart, when it has one that can still draw signals.
func (c *Correlator) earlierSelf(cand *Candidate, s detect.Signal) (detect.Signal, bool) {
	for _, o := range cand.Signals {
		if o.ID == s.ID && c.resumed[signalKey(o)] && live(o, s.Start) {
			return o, true
		}
	}
	return detect.Signal{}, false
}

// link says why signal s belongs with o, or "" when it doesn't. The same workload links for as long as the
// candidate is open; a workload without a scope and the same one on a scope, only when they start together, as the
// one without a scope names it on every scope. An alert from the people's own rules and a signal on exactly the same
// entity link for as long as the candidate is open too: the alert is their view of what Detective is tracking there.
func link(o, s detect.Signal) string {
	d := s.Start.Sub(o.Start)
	together := d <= JoinWindow && d >= -JoinWindow
	if sameWorkload(o.Entity, s.Entity) && (o.Entity.Scope.Value == s.Entity.Scope.Value || together) {
		return "the same workload"
	}
	if (o.Detector == alerts.DetectorName || s.Detector == alerts.DetectorName) && o.Entity == s.Entity &&
		(o.Entity.Scope.Value != "" || o.Entity.Group.Value != "" || o.Entity.Workload.Value != "") {
		return "an alert on the same entity"
	}
	if !together {
		return ""
	}
	if (o.HostWide || s.HostWide) && o.Entity.Scope.Value != "" && o.Entity.Scope.Value == s.Entity.Scope.Value {
		return "a host-wide signal on the same scope"
	}
	switch relate(o.Entity, s.Entity) {
	case closely:
		return "a related entity within the join window"
	case byHost:
		if d := s.Start.Sub(o.Start); d <= HostWindow && d >= -HostWindow {
			return "a signal on the same host within the host window"
		}
	}
	if wave(o, s) {
		return "the same signal starting together on the same scope or group"
	}
	return ""
}

// sameWorkload reports whether two entities name the same workload: the same container, or a container and the
// trace service of the same name.
func sameWorkload(a, b inventory.Entity) bool {
	return a.Workload.Value != "" && a.Workload.Value == b.Workload.Value &&
		(a.Scope.Value == "" || b.Scope.Value == "" || a.Scope.Value == b.Scope.Value)
}

// relation is how two entities relate: not at all; closely, by the same workload name (a container and the trace
// service of the same name) or the same group on the same scope; or only by their host, when one has no workload,
// such as a host's node_exporter, and the other is anything else on its scope.
type relation int

const (
	unrelated relation = iota
	closely
	byHost
)

func relate(a, b inventory.Entity) relation {
	if sameWorkload(a, b) {
		return closely
	}
	if a.Scope.Value != b.Scope.Value {
		return unrelated
	}
	if a.Group.Value != "" && a.Group.Value == b.Group.Value {
		return closely
	}
	hostLevel := func(e inventory.Entity) bool { return e.Scope.Value != "" && e.Workload.Value == "" }
	if hostLevel(a) || hostLevel(b) {
		return byHost
	}
	return unrelated
}

// related reports whether two entities are related at all, closely or by their host: a change on one may explain
// signals on the other.
func related(a, b inventory.Entity) bool { return relate(a, b) != unrelated }

// ChangeOn returns the first of changes, timed from from to to, made on e or on e's host itself: on the same workload
// or the same group, or on the host alone, with neither, when e is on it. Not a change elsewhere on e's host, such as
// another job's, nor one without an entity, which may explain a signal but needn't. It's what the learned models ask before promoting a
// signal (metricml.Tiers.AfterChange).
func ChangeOn(changes []detect.Change, e inventory.Entity, from, to time.Time) (detect.Change, bool) {
	for _, ch := range changes {
		if ch.At.Before(from) || ch.At.After(to) || ch.Entity == (inventory.Entity{}) {
			continue
		}
		switch relate(e, ch.Entity) {
		case closely:
			return ch, true
		case byHost:
			if ch.Entity.Workload.Value == "" && ch.Entity.Group.Value == "" { // the host's own, not a job's on it
				return ch, true
			}
		case unrelated:
		}
	}
	return detect.Change{}, false
}

// Changes returns the changes recorded in the last ChangeWindow, or as long as KeepChanges says, as of the last
// Update, for ChangeOn. They're the correlator's own: read them, don't change them.
func (c *Correlator) Changes() []detect.Change { return c.changes }

// applies reports whether a change may explain signals on e. A change without an entity applies to everything.
func applies(ch detect.Change, e inventory.Entity) bool {
	return ch.Entity == (inventory.Entity{}) || related(e, ch.Entity)
}

// wave reports whether two signals are the same signal starting at about the same time on the same scope or in the
// same group.
func wave(a, b detect.Signal) bool {
	if a.Detector != b.Detector || a.Name != b.Name {
		return false
	}
	if d := a.Start.Sub(b.Start); d > WaveWindow || d < -WaveWindow {
		return false
	}
	return (a.Entity.Scope.Value != "" && a.Entity.Scope.Value == b.Entity.Scope.Value) ||
		(a.Entity.Group.Value != "" && a.Entity.Group.Value == b.Entity.Group.Value)
}

func sameChange(a, b detect.Change) bool {
	return a.At.Equal(b.At) && a.Kind == b.Kind && a.Name == b.Name && a.Entity == b.Entity
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
