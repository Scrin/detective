// Package redact masks what mustn't reach the LLM. Secrets are always replaced. IPs, emails, URLs, patterns of the
// user's own and the values of the labels named are replaced with stable placeholders such as ip_3fa1, so the model
// can still tell that two lines name the same client, link or sensor without learning who or what it is.
package redact

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Scrin/detective/internal/config"
)

// secretKey is a key that names a secret, with its separator, as group 1.
const secretKey = `(?i)(\b[\w.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key)["']?\s*[=:]\s*)` //nolint:gosec // a pattern that finds secrets, not one

// secrets are replaced outright. The replacement keeps what names the secret, such as the header or key.
var secrets = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), Secret},
	{regexp.MustCompile(`(?i)(\bAuthorization["']?\s*[:=]\s*["']?(?:Bearer\s+|Basic\s+|Token\s+)?)[A-Za-z0-9._~+/=-]{8,}`), "${1}" + Secret},
	{regexp.MustCompile(`(\b(?:Bearer|Basic)\s+)[A-Za-z0-9._~+/=-]{16,}`), "${1}" + Secret},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), Secret},
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`), "${1}" + Secret + "@"},
	{regexp.MustCompile(secretKey + `"[^"]*"`), "${1}\"" + Secret + "\""},
	{regexp.MustCompile(secretKey + `'[^']*'`), "${1}'" + Secret + "'"},
	{regexp.MustCompile(secretKey + `[^\s,;&"']+`), "${1}" + Secret},
	{regexp.MustCompile(`\b(?:sk|pk|rk)-[A-Za-z0-9_-]{20,}`), Secret},
	{regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}|\bgithub_pat_[A-Za-z0-9_]{30,}`), Secret},
	{regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}|\bglsa_[A-Za-z0-9]{32}_[0-9a-f]{8}`), Secret},
	{regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`), Secret},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), Secret},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), Secret},
	{regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`), Secret},
}

// Secret is what a secret is replaced with.
const Secret = "<redacted>"

var (
	emailRE = regexp.MustCompile(`[\w.+-]+@[\w-]+(?:\.[\w-]+)+`)
	// ipRE finds candidates; each is checked with net.ParseIP, so times such as 10:30:00 are left alone.
	ipRE = regexp.MustCompile(`(?i)\b(?:\d{1,3}\.){3}\d{1,3}\b|(?:\b[0-9a-f]{1,4}|)(?::[0-9a-f]{0,4}){2,7}(?:\b|$)`)
	// urlRE finds a URL by its scheme and the slashes after it: written plainly, JSON-escaped as in http:\/\/, or
	// percent-encoded as a link inside another URL's query, which ends at the query's next &. A URL ends at a space,
	// a quote or an angle bracket.
	urlRE = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*(?:://|:\\/\\/)[^\s"'<>` + "`" + `]+|\b[a-z][a-z0-9+.-]*%3a%2f%2f[^\s"'<>&` + "`" + `]+`)
)

// urlEnd is what ends a URL written in text but isn't part of it: sentence punctuation, and an escape before a
// closing quote.
const urlEnd = `.,;:!?\`

// unitTypes are systemd unit suffixes, which look like a domain after an instance name's @.
var unitTypes = map[string]bool{
	"service": true, "socket": true, "target": true, "mount": true, "automount": true, "timer": true, "slice": true,
	"scope": true, "path": true, "device": true, "swap": true,
}

// Mask is a pattern whose matches are replaced with stable placeholders named after it.
type Mask struct {
	Name    string
	Pattern *regexp.Regexp
}

// Redactor masks secrets and the configured personal data.
type Redactor struct {
	key    []byte
	masks  []Mask
	labels *labelMask
	known  knownValues
	ip     bool
	email  bool
	url    bool
	// Counted, when set, is told about each value masked: secret, ip, email, url, or a pattern's name. Redactors
	// are used at once from several goroutines, so it must be safe for that.
	Counted func(mask string)
}

// New returns a redactor that, besides secrets, masks the named built-ins (ip, email, url) and the patterns given. Its
// placeholders are keyed with a random key, so they're stable for the redactor's life and can't be reversed by
// hashing guesses.
func New(builtins []string, patterns map[string]string) (*Redactor, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	r := &Redactor{
		key: key, ip: slices.Contains(builtins, "ip"), email: slices.Contains(builtins, "email"), url: slices.Contains(builtins, "url"),
	}
	names := make([]string, 0, len(patterns))
	for name := range patterns {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		re, err := regexp.Compile(patterns[name])
		if err != nil {
			return nil, err
		}
		r.masks = append(r.masks, Mask{Name: name, Pattern: re})
	}
	return r, nil
}

// MaskLabels has r mask the values of the labels in jobs wherever they're written, as a selector or a list of labels
// writes them, or as JSON keys: a label such as a home automation entity's friendly name, which may name a person or
// a place. Each label is masked in the jobs given, and in every job without any. The job is the job label beside the
// value, in the same braces or else on the same line; a value the text gives no job for is masked. It returns r.
func (r *Redactor) MaskLabels(jobs map[string][]string) *Redactor {
	r.labels = newLabelMask(jobs)
	return r
}

// Label returns value as the LLM may see it as the label name's in job ("" when it isn't known): its placeholder when
// r masks the label there, as it is otherwise. It's for text that lists a label's values without naming the label at
// each, such as a breakdown by it.
func (r *Redactor) Label(job, name, value string) string {
	if r == nil || r.labels == nil || value == "" || !r.labels.masks(name, job) {
		return value
	}
	return r.placeholder(name, value)
}

// ForConfig returns a redactor with redact's masks and every scope's: what the LLM sees mixes scopes, so a mask
// declared for one applies to all.
func ForConfig(cfg *config.Config) (*Redactor, error) {
	builtins := slices.Clone(cfg.Redact.Mask)
	for _, sc := range cfg.Scopes {
		for _, m := range sc.Mask {
			if !slices.Contains(builtins, m) {
				builtins = append(builtins, m)
			}
		}
	}
	r, err := New(builtins, Patterns(cfg))
	if err != nil {
		return nil, err
	}
	return r.MaskLabels(cfg.Redact.LabelJobs()), nil
}

// Patterns returns the masks of your own, redact's and every scope's, by placeholder name: what ForConfig masks
// besides the built-in ones, and what the trace detector reduces names and messages by.
func Patterns(cfg *config.Config) map[string]string {
	patterns := map[string]string{}
	maps.Copy(patterns, cfg.Redact.MaskPatterns)
	for _, sc := range cfg.Scopes {
		maps.Copy(patterns, sc.MaskPatterns)
	}
	return patterns
}

// Secrets returns s with the secrets replaced, and nothing else: for text kept outside the LLM's path, such as a log
// signal's examples, which shouldn't carry a secret Detective can recognise.
func Secrets(s string) string { return (*Redactor)(nil).String(s) }

// String returns s with secrets replaced and personal data masked.
func (r *Redactor) String(s string) string {
	var counted func(string)
	if r != nil {
		counted = r.Counted
	}
	for _, sec := range secrets {
		s = replaceAll(sec.re, s, sec.with, counted)
	}
	if r == nil {
		return s
	}
	// Label values go first, each whole, though one may hold an address or match a pattern of the user's: those
	// learnt wherever they're written, then any beside their label's name.
	if r.labels != nil {
		s = r.maskKnown(s)
		s = r.labels.mask(s, r.placeholder)
	}
	// The user's patterns go next: one such as a Matrix ID can contain a host name or address of its own.
	for _, m := range r.masks {
		s = m.Pattern.ReplaceAllStringFunc(s, func(v string) string { return r.placeholder(m.Name, v) })
	}
	// URLs before emails and IPs, so a link holding an address becomes one placeholder.
	if r.url {
		s = urlRE.ReplaceAllStringFunc(s, func(v string) string {
			u, rest := splitURLEnd(v)
			return r.placeholder("url", u) + rest
		})
	}
	if r.email {
		s = emailRE.ReplaceAllStringFunc(s, func(v string) string {
			if unitTypes[v[strings.LastIndex(v, ".")+1:]] {
				return v // a systemd unit such as user@1000.service
			}
			return r.placeholder("email", v)
		})
	}
	if r.ip {
		s = ipRE.ReplaceAllStringFunc(s, func(v string) string {
			if net.ParseIP(strings.Trim(v, ":")) == nil && net.ParseIP(v) == nil {
				return v
			}
			return r.placeholder("ip", v)
		})
	}
	return s
}

// Strings redacts each of ss.
func (r *Redactor) Strings(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = r.String(s)
	}
	return out
}

// splitURLEnd splits what urlRE matched into the URL and what follows it in the text: trailing punctuation, and
// closing brackets the URL doesn't open, as in "(see https://example.com/a)".
func splitURLEnd(v string) (url, rest string) {
	end := len(v)
	for end > 0 {
		c := v[end-1]
		open, isClose := map[byte]byte{')': '(', ']': '[', '}': '{'}[c]
		switch {
		case strings.IndexByte(urlEnd, c) >= 0:
		case isClose && strings.Count(v[:end], string(open)) < strings.Count(v[:end], string(c)):
		default:
			return v[:end], v[end:]
		}
		end--
	}
	return v[:end], v[end:]
}

// replaceAll is re.ReplaceAllString(s, with), telling counted, when set, about each match as a secret. Each
// replacement is expanded from the match as found in s: matching the pattern again on the match alone could fail
// where it looks at what's around it, as \b does, and leave the secret in.
func replaceAll(re *regexp.Regexp, s, with string, counted func(string)) string {
	matches := re.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b []byte
	last := 0
	for _, m := range matches {
		b = append(b, s[last:m[0]]...)
		b = re.ExpandString(b, with, s, m)
		last = m[1]
		if counted != nil {
			counted("secret")
		}
	}
	return string(append(b, s[last:]...))
}

func (r *Redactor) placeholder(name, value string) string {
	if r.Counted != nil {
		r.Counted(name)
	}
	h := hmac.New(sha256.New, r.key)
	_, _ = h.Write([]byte(name + "\x00" + value))
	return name + "_" + hex.EncodeToString(h.Sum(nil)[:2])
}
