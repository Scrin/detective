package agent

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/logmine"
)

// maxSummarySentences is the most sentences a summary may have.
const maxSummarySentences = 3

var sentenceEndRE = regexp.MustCompile(`[.!?](\s|$)`)

// check finds what makes an answer unusable as it stands: values outside the schema and missing parts. These are
// worth one repair.
func check(v *Verdict) []string {
	var problems []string
	if !slices.Contains(Verdicts, v.Verdict) {
		problems = append(problems, fmt.Sprintf("verdict %q must be one of %s", v.Verdict, strings.Join(Verdicts, ", ")))
	}
	if !slices.Contains(Severities, v.Severity) {
		problems = append(problems, fmt.Sprintf("severity %q must be one of %s", v.Severity, strings.Join(Severities, ", ")))
	}
	if !slices.Contains(Confidences, v.Confidence) {
		problems = append(problems, fmt.Sprintf("confidence %q must be one of %s", v.Confidence, strings.Join(Confidences, ", ")))
	}
	if strings.TrimSpace(v.Title) == "" || strings.Contains(v.Title, "\n") {
		problems = append(problems, "the title must be one line")
	}
	if strings.TrimSpace(v.Summary) == "" {
		problems = append(problems, "the summary is empty")
	} else {
		v.Summary = firstSentences(v.Summary, maxSummarySentences)
	}
	for i, c := range v.Causes {
		if len(c.Evidence) == 0 {
			problems = append(problems, fmt.Sprintf("cause %d cites no evidence", i+1))
		}
	}
	return problems
}

// firstSentences keeps the first n sentences of s.
func firstSentences(s string, n int) string {
	s = strings.TrimSpace(s)
	ends := sentenceEndRE.FindAllStringIndex(s, -1)
	if len(ends) <= n {
		return s
	}
	return strings.TrimSpace(s[:ends[n-1][0]+1])
}

// numberRE finds numbers in prose: 94.5, 1,881, 12 and so on.
var numberRE = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)

// quantityRE finds a number a model wrote, standing on its own rather than in a name such as E24 or p95, and the unit
// after it, if it's one the evidence may hold in another unit.
var quantityRE = regexp.MustCompile(`\b(\d[\d,]*(?:\.\d+)?)(?:\s?(%|(?:[KMGTk]i?B|ms|s|secs?|seconds)\b))?`)

// quantity is a number a model wrote, with its unit when quantityRE knows it.
type quantity struct {
	n    float64
	unit string
}

// dottedRE finds versions and addresses, such as v1.21.3 and 192.0.2.7: names, not quantities.
var dottedRE = regexp.MustCompile(`\b[vV]?\d+(?:\.\d+){2,}`)

func quantities(s string) []quantity {
	var out []quantity
	for _, m := range quantityRE.FindAllStringSubmatch(dottedRE.ReplaceAllString(s, " "), -1) {
		if v, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", ""), 64); err == nil {
			out = append(out, quantity{n: v, unit: m[2]})
		}
	}
	return out
}

// Verification is what the verifier did to one answer, for metrics: how many causes it kept, why it dropped the
// others, the citations it added and why it lowered or raised the severity, each as one of the constants below.
type Verification struct {
	Kept    int
	Drops   []string
	Added   []string
	Lowered []string
	Raised  []string
	// AlertNotes counts the notes on alerts kept, one a rule, AlertNotesJoined those joined to an earlier one on the
	// same rule, and AlertNotesDropped those dropped, on an alert the candidate doesn't hold.
	AlertNotes, AlertNotesJoined, AlertNotesDropped int
}

// Why the verifier drops a cause.
const (
	DropCitation   = "citation"    // it cites an item that doesn't exist
	DropNoEvidence = "no_evidence" // it cites nothing
	DropQuote      = "quote"       // a quote isn't in what it cites
	DropNumber     = "number"      // a number isn't in what it cites
)

// What the verifier found in an item a cause didn't cite, and so added to its citations.
const (
	AddedQuote  = "quote"
	AddedTime   = "time"
	AddedNumber = "number"
)

// Why the verifier lowers a severity.
const (
	LoweredNotAnomaly       = "not_anomaly"       // the verdict isn't anomaly, so the severity is info
	LoweredNotDeterministic = "not_deterministic" // critical without a signal critical on its own
	LoweredLLMCap           = "llm_cap"           // above the most an LLM's judgement may give
	LoweredUntrusted        = "untrusted"         // everything it cites is text outsiders control
)

// Why the verifier raises a severity.
const (
	RaisedFault = "fault" // an anomaly below warning on a candidate with a signature hit that's a failure in itself
)

// Verify checks a verdict against the evidence and the candidate, the model proposing and code disposing. It drops
// causes whose citations, quotes or numbers the evidence doesn't bear out, after adding the items holding quotes and
// numbers a cause cited from the wrong item. It caps the severity: critical only on deterministic evidence, no
// higher than maxLLM otherwise, and info when everything cited is text outsiders control; and it sets a floor: an
// anomaly with a signature hit that's a failure in itself, such as the OOM killer ending a process, is at least
// warning. It returns what's kept and notes on what wasn't.
func Verify(v Verdict, p *Pack, c correlate.Candidate, maxLLM config.Severity) (Verdict, []string) {
	kept, notes, _ := verifyAll(v, p, c, maxLLM)
	return kept, notes
}

// verifyAll is Verify, also telling what it did.
func verifyAll(v Verdict, p *Pack, c correlate.Candidate, maxLLM config.Severity) (Verdict, []string, Verification) {
	var did Verification
	var notes []string
	v.Alerts, notes, did.AlertNotesJoined = alertNotes(v.Alerts, c)
	did.AlertNotes, did.AlertNotesDropped = len(v.Alerts), len(notes)
	var kept []Cause
	for i, cause := range v.Causes {
		cause.Evidence = citations(cause.Evidence)
		cause, added, kinds := recite(cause, p)
		for _, a := range added {
			notes = append(notes, fmt.Sprintf("cause %d: %s", i+1, a))
		}
		did.Added = append(did.Added, kinds...)
		if reason, problem := verifyCause(cause, p); problem != "" {
			notes = append(notes, fmt.Sprintf("cause %d dropped: %s", i+1, problem))
			did.Drops = append(did.Drops, reason)
			continue
		}
		kept = append(kept, cause)
	}
	v.Causes = kept
	did.Kept = len(kept)

	if v.Verdict != "anomaly" && v.Severity != string(config.SeverityInfo) {
		notes = append(notes, fmt.Sprintf("severity %s lowered to info: the verdict is %s", v.Severity, v.Verdict))
		v.Severity = string(config.SeverityInfo)
		did.Lowered = append(did.Lowered, LoweredNotAnomaly)
	}
	if v.Verdict == "anomaly" && rank(v.Severity) < rank(string(config.SeverityWarning)) {
		if s, ok := faultSignal(c); ok {
			notes = append(notes, fmt.Sprintf("severity %s raised to warning: signal %s (%s) is a failure in itself", v.Severity, s.Name, s.Detector))
			v.Severity = string(config.SeverityWarning)
			did.Raised = append(did.Raised, RaisedFault)
		}
	}
	if v.Severity == string(config.SeverityCritical) && !c.Critical {
		notes = append(notes, fmt.Sprintf("severity critical lowered to %s: no signal justifies critical on its own", maxLLM))
		v.Severity = string(maxLLM)
		did.Lowered = append(did.Lowered, LoweredNotDeterministic)
	}
	if !c.Critical && rank(v.Severity) > rank(string(maxLLM)) {
		notes = append(notes, fmt.Sprintf("severity %s lowered to %s, the most an LLM's judgement may give", v.Severity, maxLLM))
		v.Severity = string(maxLLM)
		did.Lowered = append(did.Lowered, LoweredLLMCap)
	}
	if len(v.Causes) > 0 && v.Severity != string(config.SeverityInfo) && allUntrusted(v.Causes, p) {
		notes = append(notes, fmt.Sprintf("severity %s lowered to info: all its evidence is text outsiders control", v.Severity))
		v.Severity = string(config.SeverityInfo)
		did.Lowered = append(did.Lowered, LoweredUntrusted)
	}
	return v, notes, did
}

// faultSignal returns a signal of c's that's a failure in itself: a signature hit such as the OOM killer ending a
// process, which is deterministic and stays a failure though what failed may have restarted.
func faultSignal(c correlate.Candidate) (detect.Signal, bool) {
	for _, s := range c.Signals {
		if s.Detector == detect.DetectorSignature && logmine.Fault(s.Name) {
			return s, true
		}
	}
	return detect.Signal{}, false
}

func rank(severity string) int {
	return len(Severities) - slices.Index(Severities, severity)
}

// citationRE finds the item a citation names, at its start, bracketed or not.
var citationRE = regexp.MustCompile(`^[\s(\[]*(E\d+)\b`)

// citations returns the IDs of the items ids name, each once. A model may add what the item is, as in "E33 (requests by
// host, my query)": the words go, as nothing checks them. One that names no item stays as it is, for verifyCause.
func citations(ids []string) []string {
	var out []string
	for _, id := range ids {
		if m := citationRE.FindStringSubmatch(id); m != nil {
			id = m[1]
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// verifyCause returns why a cause doesn't hold, as one of the Drop constants and in words, or "" twice.
func verifyCause(c Cause, p *Pack) (reason, problem string) {
	var cited []Evidence
	for _, id := range c.Evidence {
		e, ok := p.Item(strings.TrimSpace(id))
		if !ok {
			return DropCitation, fmt.Sprintf("it cites %s, which doesn't exist", id)
		}
		cited = append(cited, e)
	}
	if len(cited) == 0 {
		return DropNoEvidence, "it cites no evidence"
	}
	var text strings.Builder
	for _, e := range cited {
		text.WriteString(e.Title + "\n" + e.Text + "\n")
	}
	have := normalise(text.String())
	for _, q := range c.Quotes {
		if !quoted(have, q) {
			return DropQuote, fmt.Sprintf("the quote ‘%s’ isn't in %s", normalise(q), strings.Join(c.Evidence, ", "))
		}
	}
	evidence := numbers(have)
	for _, q := range claimed(c) {
		if !slices.ContainsFunc(evidence, func(e float64) bool { return matches(q, e) }) {
			return DropNumber, fmt.Sprintf("the number %s isn't in %s", strconv.FormatFloat(q.n, 'f', -1, 64), strings.Join(c.Evidence, ", "))
		}
	}
	return "", ""
}

// claimed returns the numbers a cause states, in its text and quotes, which the evidence must bear out.
func claimed(c Cause) []quantity {
	var out []quantity
	for _, q := range quantities(c.Text + " " + strings.Join(c.Quotes, " ")) {
		if q.n < 10 && q.n == math.Trunc(q.n) {
			continue // small counts are prose: "two restarts", "3 hosts"
		}
		out = append(out, q)
	}
	return out
}

// normalise makes text comparable the way a model quotes it: one space for any run of whitespace, no escaping
// backslashes, straight quotes.
func normalise(s string) string {
	s = strings.NewReplacer(`\`, "", "\u201c", `"`, "\u201d", `"`, "\u2018", "'", "\u2019", "'").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// ellipsisRE splits a quote where the model left words out.
var ellipsisRE = regexp.MustCompile(`\s*(?:…|\.\.\.)\s*`)

// quoteMarks are what a model may wrap a quote in, which aren't part of what it quotes.
const quoteMarks = `"'` + "`"

// quoted reports whether q is in have, word for word, allowing it to leave words out where it says … or ..., and to
// wrap the quote, or each part of it, in quotation marks.
func quoted(have, q string) bool {
	for _, part := range ellipsisRE.Split(normalise(q), -1) {
		part = strings.TrimSpace(part)
		if part == "" || strings.Contains(have, part) {
			continue
		}
		if inner := strings.TrimSpace(strings.Trim(part, quoteMarks)); inner != "" && !strings.Contains(have, inner) {
			return false
		}
	}
	return true
}

// recite adds to a cause's evidence the items holding the quotes and numbers its citations don't, so a wrong
// citation doesn't throw away a true quote or number. It returns notes on what it added.
func recite(c Cause, p *Pack) (_ Cause, added, kinds []string) {
	cited := func() string {
		var b strings.Builder
		for _, id := range c.Evidence {
			if e, ok := p.Item(strings.TrimSpace(id)); ok {
				b.WriteString(e.Title + "\n" + e.Text + "\n")
			}
		}
		return normalise(b.String())
	}
	for _, q := range c.Quotes {
		if quoted(cited(), q) {
			continue
		}
		for _, e := range p.Items {
			if quoted(normalise(e.Title+"\n"+e.Text), q) {
				c.Evidence = append(slices.Clone(c.Evidence), e.ID)
				added = append(added, fmt.Sprintf("its quote is in %s, which it didn't cite; added", e.ID))
				kinds = append(kinds, AddedQuote)
				break
			}
		}
	}
	// A clock time or date is looked for whole: its parts are no quantities, and series tables are full of them.
	claim := normalise(c.Text + " " + strings.Join(c.Quotes, " "))
	for _, stamp := range stampRE.FindAllString(claim, -1) {
		if slices.Contains(stampRE.FindAllString(cited(), -1), stamp) {
			continue
		}
		for _, e := range p.Items {
			if slices.Contains(stampRE.FindAllString(normalise(e.Title+"\n"+e.Text), -1), stamp) {
				c.Evidence = append(slices.Clone(c.Evidence), e.ID)
				added = append(added, fmt.Sprintf("its time %s is in %s, which it didn't cite; added", stamp, e.ID))
				kinds = append(kinds, AddedTime)
				break
			}
		}
	}
	for _, q := range quantities(stampRE.ReplaceAllString(claim, " ")) {
		if q.n < 10 && q.n == math.Trunc(q.n) || slices.ContainsFunc(numbers(cited()), func(e float64) bool { return matches(q, e) }) {
			continue
		}
		if id, ok := holding(p, q.n); ok {
			c.Evidence = append(slices.Clone(c.Evidence), id)
			added = append(added, fmt.Sprintf("its number %s is in %s, which it didn't cite; added", strconv.FormatFloat(q.n, 'f', -1, 64), id))
			kinds = append(kinds, AddedNumber)
		}
	}
	return c, added, kinds
}

// stampRE finds clock times and dates.
var stampRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b|\b\d{1,2}:\d{2}(?::\d{2})?\b`)

// holding returns the first item with the number n outside its times and dates: exactly, or else rounded as near
// allows, but then only in an item of Detective's measurements. Log lines, alerts and listings are full of incidental
// numbers, such as line numbers and ports, and a rounded match among them is chance, not the item the model read.
func holding(p *Pack, n float64) (string, bool) {
	for _, exact := range []bool{true, false} {
		for _, e := range p.Items {
			if !exact && !measured(e) {
				continue
			}
			if slices.ContainsFunc(numbers(stampRE.ReplaceAllString(normalise(e.Title+"\n"+e.Text), " ")), func(x float64) bool {
				return x == n || !exact && near(n, x)
			}) {
				return e.ID, true
			}
		}
	}
	return "", false
}

// measured reports whether e holds Detective's measurements: a signal, its series, breakdown and failed spans,
// Detective's own load, or the answer to a metrics query.
func measured(e Evidence) bool {
	switch e.Kind {
	case "signal", "series", "breakdown", "operations", "self":
		return true
	case "tool":
		return strings.HasPrefix(e.Title, "query_metrics")
	}
	return false
}

func numbers(s string) []float64 {
	var out []float64
	for _, m := range numberRE.FindAllString(s, -1) {
		if v, err := strconv.ParseFloat(strings.ReplaceAll(m, ",", ""), 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// near reports whether a number a model wrote matches one in the evidence, allowing for rounding.
func near(a, b float64) bool {
	if a == b {
		return true
	}
	return math.Abs(a-b) <= 0.05*math.Max(math.Abs(a), math.Abs(b))
}

// matches reports whether q, a number a model wrote, is the evidence's e, rounded as near allows, or e in the unit q
// was written in: bytes as KB, MB, GB or TB (or KiB to TiB, which models mix up with them), milliseconds as seconds,
// seconds as milliseconds, and a fraction as a percentage. A number without one of those units is compared as it is:
// scaled at will, a pack's many large numbers, IDs among them, would match nearly anything.
func matches(q quantity, e float64) bool {
	if near(q.n, e) {
		return true
	}
	for _, x := range inUnit(q.unit, e) {
		if near(q.n, x) {
			return true
		}
	}
	return false
}

// inUnit is e as it may be written in unit: none for an unknown unit.
func inUnit(unit string, e float64) []float64 {
	switch unit {
	case "%":
		if e != 0 && math.Abs(e) < 1 { // a fraction: 1 is as often a count or part of a name
			return []float64{e * 100}
		}
	case "ms":
		return []float64{e * 1000}
	case "s", "sec", "secs", "seconds":
		return []float64{e / 1000}
	case "":
	default: // KB, MiB and so on: the power of the prefix
		k := float64(strings.Index("KMGT", strings.ToUpper(unit[:1])) + 1)
		return []float64{e / math.Pow(1000, k), e / math.Pow(1024, k)}
	}
	return nil
}

func allUntrusted(causes []Cause, p *Pack) bool {
	for _, c := range causes {
		for _, id := range c.Evidence {
			if e, ok := p.Item(strings.TrimSpace(id)); ok && !e.Untrusted {
				return false
			}
		}
	}
	return true
}

// alertNotes keeps the notes for the alerts among c's signals, one for each rule, at most maxSummarySentences
// sentences long, under the alert's own name: a note names its alert as the model wrote it, so case, spaces and
// punctuation don't count, and a lone note on a candidate with one alert is that alert's. When a rule has several
// alerts, the model may write one for each, and people get one message for the rule: the others' first sentences
// follow the first note. It also returns what it dropped, for the verifier's notes, and how many it joined.
func alertNotes(notes []AlertNote, c correlate.Candidate) (out []AlertNote, dropped []string, joined int) {
	var names []string
	for _, s := range c.Signals {
		if s.Detector == alerts.DetectorName && !slices.Contains(names, s.Name) {
			names = append(names, s.Name)
		}
	}
	key := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, s)
	}
	for _, n := range notes {
		text := strings.TrimSpace(n.Text)
		if text == "" {
			continue
		}
		name := ""
		for _, a := range names {
			if key(a) == key(n.Alert) {
				name = a
			}
		}
		if name == "" && len(names) == 1 && len(notes) == 1 {
			name = names[0]
		}
		if name == "" {
			dropped = append(dropped, fmt.Sprintf("alert note dropped: no alert %q among the signals", trim(n.Alert, 80)))
			continue
		}
		i := slices.IndexFunc(out, func(o AlertNote) bool { return o.Alert == name })
		if i < 0 {
			out = append(out, AlertNote{Alert: name, Text: firstSentences(text, maxSummarySentences)})
			continue
		}
		joined++
		if more := firstSentences(text, 1); !strings.Contains(out[i].Text, more) {
			out[i].Text = sentence(out[i].Text) + " " + more
		}
	}
	return out, dropped, joined
}

// sentence ends s with a full stop when nothing ends it, for what follows.
func sentence(s string) string {
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}
