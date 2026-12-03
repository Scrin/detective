package redact

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// The values of masked labels are masked wherever they're written, not only beside their label's name: a home
// automation entity's friendly name turns up in log lines as free text, in JSON inside JSON, after a colon, in forms
// no list of forms covers. Detective learns the values from the series it sees (Learn, LearnLabels), and String
// replaces each where it stands as words of its own, the longest where several start at one place. A value that's a
// single plain word, such as Sun or Backup, is masked beside its label's name only: anywhere, it would mask the
// ordinary word in every other service's logs, as the day in a timestamp.

const (
	// minKnown is the shortest value masked wherever it's written: a shorter one, such as "on", would mask ordinary
	// words. It's still masked beside its label's name.
	minKnown = 3
	// maxKnown is the most values kept of each label, so a label with a value for every request can't fill memory.
	maxKnown = 10000
)

// knownValues are the values learned, and their index, made again once one is learned.
type knownValues struct {
	mu     sync.Mutex
	values map[string]map[string]bool // by label
	stale  atomic.Bool
	index  atomic.Pointer[knownIndex]
}

// knownIndex finds the known values by their first word, the longest first.
type knownIndex map[string][]knownValue

type knownValue struct{ label, value string }

// plainWord reports whether v is a single word of letters only, which could as well be an ordinary word: a name
// with a space, a digit or punctuation, such as Living Room Lamp, Pixel 8 or light.hall, is specific enough to mask
// wherever it's written.
func plainWord(v string) bool {
	return strings.IndexFunc(v, func(r rune) bool { return !unicode.IsLetter(r) }) < 0
}

// isWord reports whether r is part of a word, as values are matched as words of their own.
func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// firstWord is the word v starts with; "" when it starts with something else.
func firstWord(v string) string {
	end := strings.IndexFunc(v, func(r rune) bool { return !isWord(r) })
	if end < 0 {
		return v
	}
	return v[:end]
}

// Learn has r mask label's values wherever they're written, as well as beside the label's name: values it masks the
// label in, learnt from the series Detective sees. A value that's a single plain word (plainWord), shorter than
// minKnown, or starting with anything but a letter, digit or underscore, is masked beside the label's name only. It's
// safe to call while r is in use, and returns how many values were new.
func (r *Redactor) Learn(label string, values ...string) int {
	if r == nil || r.labels == nil {
		return 0
	}
	if _, masked := r.labels.jobs[label]; !masked {
		return 0
	}
	k := &r.known
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.values == nil {
		k.values = map[string]map[string]bool{}
	}
	vs := k.values[label]
	if vs == nil {
		vs = map[string]bool{}
		k.values[label] = vs
	}
	n := 0
	for _, v := range values {
		if vs[v] || len(vs) >= maxKnown || utf8.RuneCountInString(v) < minKnown || firstWord(v) == "" || plainWord(v) {
			continue
		}
		vs[v] = true
		n++
	}
	if n > 0 {
		k.stale.Store(true)
	}
	return n
}

// LearnLabels learns the values of a series' labels that r masks in the series' job: a label masked in every job, or
// in the job the series has.
func (r *Redactor) LearnLabels(labels map[string]string) int {
	if r == nil || r.labels == nil {
		return 0
	}
	n := 0
	for name, jobs := range r.labels.jobs {
		if v, ok := labels[name]; ok && (len(jobs) == 0 || slices.Contains(jobs, labels["job"])) {
			n += r.Learn(name, v)
		}
	}
	return n
}

// Known returns how many values of each label r has learnt.
func (r *Redactor) Known() map[string]int {
	out := map[string]int{}
	if r == nil {
		return out
	}
	r.known.mu.Lock()
	defer r.known.mu.Unlock()
	for label, vs := range r.known.values {
		out[label] = len(vs)
	}
	return out
}

// knownIndex returns the index of the values learnt, made again when one was learnt since.
func (k *knownValues) knownIndex() knownIndex {
	if k.stale.Load() {
		k.mu.Lock()
		if k.stale.Load() {
			idx := knownIndex{}
			for label, vs := range k.values {
				for v := range vs {
					w := firstWord(v)
					idx[w] = append(idx[w], knownValue{label, v})
				}
			}
			for _, kvs := range idx {
				slices.SortFunc(kvs, func(a, b knownValue) int {
					if d := len(b.value) - len(a.value); d != 0 {
						return d
					}
					return strings.Compare(a.value+"\x00"+a.label, b.value+"\x00"+b.label)
				})
			}
			k.index.Store(&idx)
			k.stale.Store(false)
		}
		k.mu.Unlock()
	}
	if idx := k.index.Load(); idx != nil {
		return *idx
	}
	return nil
}

// maskKnown returns s with each known value that stands as words of its own replaced by its placeholder.
func (r *Redactor) maskKnown(s string) string {
	idx := r.known.knownIndex()
	if len(idx) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	wordAt := func(i int) bool {
		if i >= len(s) {
			return false
		}
		c, _ := utf8.DecodeRuneInString(s[i:])
		return isWord(c)
	}
	for i := 0; i < len(s); {
		c, size := utf8.DecodeRuneInString(s[i:])
		if !isWord(c) {
			i += size
			continue
		}
		end := i + len(firstWord(s[i:]))
		next := end
		for _, kv := range idx[s[i:end]] {
			if strings.HasPrefix(s[i:], kv.value) && !wordAt(i+len(kv.value)) {
				b.WriteString(s[last:i])
				b.WriteString(r.placeholder(kv.label, kv.value))
				last, next = i+len(kv.value), i+len(kv.value)
				break
			}
		}
		i = next
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}
