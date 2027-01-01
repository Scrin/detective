package correlate

import (
	"fmt"
	"time"

	"github.com/Scrin/detective/internal/detect"
)

const (
	// ordinaryDays is on how many of the days before a burst its series must have gone as far for it to be ordinary.
	ordinaryDays = 4
	// ordinaryOthers is how many signals may have joined an ordinary burst as evidence: more, and something wider than
	// the burst is going on.
	ordinaryOthers = 2
)

// What the trial rule for ordinary bursts makes of a candidate, as Ordinary.Outcome names it.
const (
	// OrdinaryHeld: it would hold the candidate back from triage, so far or to its end.
	OrdinaryHeld = "held"
	// OrdinaryReleased: it would have held the candidate back at first, and triaged it later.
	OrdinaryReleased = "released"
	// OrdinaryJudged: it would leave the candidate to triage as without the rule.
	OrdinaryJudged = "judged"
)

// Ordinary is what the trial rule for ordinary bursts would do with a candidate a burst opened. The rule would hold a
// burst back from triage while its height and length are ordinary for its series (detect.Precedent) and little else
// joined it. It's on trial: the mark changes nothing, and triage isn't told.
type Ordinary struct {
	// From is when the rule first looked at the candidate, as it opened.
	From time.Time `json:"from"`
	// Held means it would hold the candidate back, so far or, once the candidate has ended, to its end.
	Held bool `json:"held"`
	// Released is when it would have sent the candidate to triage after all, having held it back when its triage was due.
	Released time.Time `json:"released,omitzero"`
	// Why says what makes the candidate's bursts ordinary, or what doesn't.
	Why string `json:"why"`
}

// Outcome is OrdinaryHeld, OrdinaryReleased or OrdinaryJudged.
func (o *Ordinary) Outcome() string {
	switch {
	case o.Held:
		return OrdinaryHeld
	case !o.Released.IsZero():
		return OrdinaryReleased
	}
	return OrdinaryJudged
}

// MarkOrdinary marks the open candidates that a burst opened with what the trial rule would do with them at now, where
// triage starts settle after a candidate opens; see Ordinary. A candidate the rule has left to triage stays left to it,
// as its judgement can't be taken back. precedent compares a burst with its series' days before. It returns the
// candidates whose outcome changed or is new.
func (c *Correlator) MarkOrdinary(now time.Time, settle time.Duration, precedent func(detect.Signal) (detect.Precedent, bool)) []Candidate {
	var changed []Candidate
	for _, cand := range c.open {
		was := cand.Ordinary
		if was == nil && !detect.Burst(cand.Signals[0]) {
			continue
		}
		if was != nil && !was.Held && !now.Before(was.From.Add(settle)) {
			continue
		}
		// A snapshot of the candidate shares the mark, so it's replaced, never changed.
		mark := Ordinary{From: now}
		if was != nil {
			mark.From = was.From
		}
		mark.Held, mark.Why = ordinary(cand, precedent)
		if was != nil && was.Held && !mark.Held && !now.Before(mark.From.Add(settle)) {
			mark.Released = now
		}
		cand.Ordinary = &mark
		if was == nil || was.Outcome() != mark.Outcome() {
			changed = append(changed, c.snapshot(cand))
		}
	}
	return changed
}

// ordinary says whether the candidate's bursts are ordinary, and why or why not.
func ordinary(cand *Candidate, precedent func(detect.Signal) (detect.Precedent, bool)) (held bool, why string) {
	if cand.Critical {
		return false, "a signal is critical on its own."
	}
	others := map[string]bool{}
	least := detect.PrecedentDays + 1
	seen := map[string]bool{}
	for _, s := range cand.Signals {
		if s.JoinOnly {
			others[s.ID] = true
			continue
		}
		what := fmt.Sprintf("%s (%s)", s.Name, s.Entity)
		if !detect.Burst(s) {
			return false, fmt.Sprintf("%s isn't a burst: the %s detector found it.", what, s.Detector)
		}
		p, ok := precedent(s)
		switch {
		case !ok:
			return false, fmt.Sprintf("%s has no history to compare it with.", what)
		case p.Days < ordinaryDays:
			return false, fmt.Sprintf("%s went this far from its usual value on %d of the %d days before; %d are needed.", what, p.Days, detect.PrecedentDays, ordinaryDays)
		case p.Lasted > p.Longest:
			return false, fmt.Sprintf("%s has stayed this far from its usual value for %s, and for at most %s in the %d days before.", what, minutes(p.Lasted), minutes(p.Longest), detect.PrecedentDays)
		}
		seen[s.ID] = true
		if p.Days < least {
			least = p.Days
			why = fmt.Sprintf("%s went as far from its usual value on %d of the %d days before, and stayed there for up to %s; now for %s.", what, p.Days, detect.PrecedentDays, minutes(p.Longest), minutes(p.Lasted))
		}
	}
	if len(others) > ordinaryOthers {
		return false, fmt.Sprintf("%d other signals joined; at most %d may.", len(others), ordinaryOthers)
	}
	if n := len(seen) - 1; n == 1 {
		why += " So did the 1 other burst, on as many days or more."
	} else if n > 1 {
		why += fmt.Sprintf(" So did the %d other bursts, on as many days or more.", n)
	}
	return true, why
}

// minutes is d in words. A burst shorter than the history's step can fall between two of its samples, and lasts 0.
func minutes(d time.Duration) string {
	if d == 0 {
		return "a moment"
	}
	return fmt.Sprintf("%.0f min", d.Minutes())
}
