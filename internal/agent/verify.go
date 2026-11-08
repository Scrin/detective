package agent

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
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

// Verify checks a verdict against the evidence and the candidate, the model proposing and code disposing. It drops
// causes whose citations, quotes or numbers the evidence doesn't bear out, after adding the items holding quotes and
// numbers a cause cited from the wrong item. It caps the severity: critical only on deterministic evidence, no
// higher than maxLLM otherwise, and info when everything cited is text outsiders control. It returns what's kept and
// notes on what wasn't.
func Verify(v Verdict, p *Pack, c correlate.Candidate, maxLLM config.Severity) (Verdict, []string) {
	var notes []string
	var kept []Cause
	for i, cause := range v.Causes {
		cause, added := recite(cause, p)
		for _, a := range added {
			notes = append(notes, fmt.Sprintf("cause %d: %s", i+1, a))
		}
		if problem := verifyCause(cause, p); problem != "" {
			notes = append(notes, fmt.Sprintf("cause %d dropped: %s", i+1, problem))
			continue
		}
		kept = append(kept, cause)
	}
	v.Causes = kept

	if v.Verdict != "anomaly" && v.Severity != string(config.SeverityInfo) {
		notes = append(notes, fmt.Sprintf("severity %s lowered to info: the verdict is %s", v.Severity, v.Verdict))
		v.Severity = string(config.SeverityInfo)
	}
	if v.Severity == string(config.SeverityCritical) && !c.Critical {
		notes = append(notes, fmt.Sprintf("severity critical lowered to %s: no signal justifies critical on its own", maxLLM))
		v.Severity = string(maxLLM)
	}
	if !c.Critical && rank(v.Severity) > rank(string(maxLLM)) {
		notes = append(notes, fmt.Sprintf("severity %s lowered to %s, the most an LLM's judgement may give", v.Severity, maxLLM))
		v.Severity = string(maxLLM)
	}
	if len(v.Causes) > 0 && v.Severity != string(config.SeverityInfo) && allUntrusted(v.Causes, p) {
		notes = append(notes, fmt.Sprintf("severity %s lowered to info: all its evidence is text outsiders control", v.Severity))
		v.Severity = string(config.SeverityInfo)
	}
	return v, notes
}

func rank(severity string) int {
	return len(Severities) - slices.Index(Severities, severity)
}

// verifyCause returns why a cause doesn't hold, or "".
func verifyCause(c Cause, p *Pack) string {
	var cited []Evidence
	for _, id := range c.Evidence {
		e, ok := p.Item(strings.TrimSpace(id))
		if !ok {
			return fmt.Sprintf("it cites %s, which doesn't exist", id)
		}
		cited = append(cited, e)
	}
	if len(cited) == 0 {
		return "it cites no evidence"
	}
	var text strings.Builder
	for _, e := range cited {
		text.WriteString(e.Title + "\n" + e.Text + "\n")
	}
	have := normalise(text.String())
	for _, q := range c.Quotes {
		if !quoted(have, q) {
			return fmt.Sprintf("the quote ‘%s’ isn't in %s", normalise(q), strings.Join(c.Evidence, ", "))
		}
	}
	evidence := numbers(have)
	for _, n := range claimed(c) {
		if !slices.ContainsFunc(evidence, func(e float64) bool { return near(n, e) }) {
			return fmt.Sprintf("the number %s isn't in %s", strconv.FormatFloat(n, 'f', -1, 64), strings.Join(c.Evidence, ", "))
		}
	}
	return ""
}

// claimed returns the numbers a cause states, in its text and quotes, which the evidence must bear out.
func claimed(c Cause) []float64 {
	var out []float64
	for _, n := range numbers(c.Text + " " + strings.Join(c.Quotes, " ")) {
		if n < 10 && n == math.Trunc(n) {
			continue // small counts are prose: "two restarts", "3 hosts"
		}
		out = append(out, n)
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
func recite(c Cause, p *Pack) (Cause, []string) {
	cited := func() string {
		var b strings.Builder
		for _, id := range c.Evidence {
			if e, ok := p.Item(strings.TrimSpace(id)); ok {
				b.WriteString(e.Title + "\n" + e.Text + "\n")
			}
		}
		return normalise(b.String())
	}
	var added []string
	for _, q := range c.Quotes {
		if quoted(cited(), q) {
			continue
		}
		for _, e := range p.Items {
			if quoted(normalise(e.Title+"\n"+e.Text), q) {
				c.Evidence = append(slices.Clone(c.Evidence), e.ID)
				added = append(added, fmt.Sprintf("its quote is in %s, which it didn't cite; added", e.ID))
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
				break
			}
		}
	}
	for _, n := range numbers(stampRE.ReplaceAllString(claim, " ")) {
		if n < 10 && n == math.Trunc(n) || slices.ContainsFunc(numbers(cited()), func(e float64) bool { return near(n, e) }) {
			continue
		}
		if id, ok := holding(p, n); ok {
			c.Evidence = append(slices.Clone(c.Evidence), id)
			added = append(added, fmt.Sprintf("its number %s is in %s, which it didn't cite; added", strconv.FormatFloat(n, 'f', -1, 64), id))
		}
	}
	return c, added
}

// stampRE finds clock times and dates.
var stampRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b|\b\d{1,2}:\d{2}(?::\d{2})?\b`)

// holding returns the first item with the number n outside its times and dates, exactly or else rounded as near
// allows: an exact match is likelier to be the one the model read.
func holding(p *Pack, n float64) (string, bool) {
	for _, match := range []func(float64) bool{func(e float64) bool { return e == n }, func(e float64) bool { return near(n, e) }} {
		for _, e := range p.Items {
			if slices.ContainsFunc(numbers(stampRE.ReplaceAllString(normalise(e.Title+"\n"+e.Text), " ")), match) {
				return e.ID, true
			}
		}
	}
	return "", false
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
