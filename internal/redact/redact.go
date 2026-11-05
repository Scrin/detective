// Package redact masks what mustn't reach the LLM. Secrets are always replaced. IPs, emails and patterns of the
// user's own are replaced with stable placeholders such as ip_3fa1, so the model can still tell that two lines name
// the same client without learning who it is.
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
)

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
	key   []byte
	masks []Mask
	ip    bool
	email bool
}

// New returns a redactor that, besides secrets, masks the named built-ins (ip, email) and the patterns given. Its
// placeholders are keyed with a random key, so they're stable for the redactor's life and can't be reversed by
// hashing guesses.
func New(builtins []string, patterns map[string]string) (*Redactor, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	r := &Redactor{key: key, ip: slices.Contains(builtins, "ip"), email: slices.Contains(builtins, "email")}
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

// ForScopes returns a redactor with every scope's masks: what the LLM sees mixes scopes, so a mask declared for one
// applies to all.
func ForScopes(scopes []config.Scope) (*Redactor, error) {
	var builtins []string
	patterns := map[string]string{}
	for _, sc := range scopes {
		for _, m := range sc.Mask {
			if !slices.Contains(builtins, m) {
				builtins = append(builtins, m)
			}
		}
		maps.Copy(patterns, sc.MaskPatterns)
	}
	return New(builtins, patterns)
}

// String returns s with secrets replaced and personal data masked.
func (r *Redactor) String(s string) string {
	for _, sec := range secrets {
		s = sec.re.ReplaceAllString(s, sec.with)
	}
	if r == nil {
		return s
	}
	// The user's patterns go first: one such as a Matrix ID can contain a host name or address of its own.
	for _, m := range r.masks {
		s = m.Pattern.ReplaceAllStringFunc(s, func(v string) string { return r.placeholder(m.Name, v) })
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

func (r *Redactor) placeholder(name, value string) string {
	h := hmac.New(sha256.New, r.key)
	_, _ = h.Write([]byte(name + "\x00" + value))
	return name + "_" + hex.EncodeToString(h.Sum(nil)[:2])
}
