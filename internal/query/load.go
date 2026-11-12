package query

import (
	"context"
	"maps"
	"sort"
	"sync"
	"time"
)

// Load counts Detective's own requests to its backends minute by minute, and when it started and finished reading
// the history it starts with, so triage can tell load Detective caused from load others did. It keeps Keep of it,
// in memory: it knows this process only.
type Load struct {
	keep time.Duration

	mu           sync.Mutex
	minutes      map[int64]*Minute
	started      time.Time
	ready        time.Time
	oldestMinute int64
}

// Minute is a minute's requests, by backend.
type Minute struct {
	At       time.Time
	Backends map[string]Tally
}

// Tally counts one backend's requests in a minute.
type Tally struct {
	Requests int
	// Lines counts the log lines the requests read.
	Lines int
	// Busy sums how long the requests took; requests that ran at once each count.
	Busy   time.Duration
	Errors int
}

// LoadView is what Load knows about a span of time.
type LoadView struct {
	// Started is when this process started; Ready, when it finished reading its history, zero while it hasn't.
	Started, Ready time.Time
	// Since is the oldest minute with requests that Load still keeps.
	Since time.Time
	// Minutes are the minutes with requests, oldest first.
	Minutes []Minute
}

// NewLoad returns a Load that keeps keep of minutes.
func NewLoad(keep time.Duration) *Load {
	return &Load{keep: keep, minutes: map[int64]*Minute{}}
}

// Start records when this process started.
func (l *Load) Start(t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = t
}

// Ready records when this process finished reading its history: the end of its start.
func (l *Load) Ready(t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ready.IsZero() {
		l.ready = t
	}
}

// Observe counts a request. It's an Observer.
func (l *Load) Observe(_ context.Context, r Request) {
	minute := r.At.Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.minutes[minute]
	if m == nil {
		m = &Minute{At: time.Unix(minute*60, 0), Backends: map[string]Tally{}}
		l.minutes[minute] = m
		l.forget(minute)
	}
	t := m.Backends[r.Backend]
	t.Requests++
	t.Busy += r.Took
	if r.Kind == "logs" {
		t.Lines += r.Results
	}
	if r.Err != nil {
		t.Errors++
	}
	m.Backends[r.Backend] = t
}

// forget drops the minutes older than keep before now, a minute.
func (l *Load) forget(now int64) {
	oldest := now - int64(l.keep/time.Minute)
	if l.oldestMinute >= oldest {
		return
	}
	for k := range l.minutes {
		if k < oldest {
			delete(l.minutes, k)
		}
	}
	l.oldestMinute = oldest
}

// View returns what Load knows from `from` up to and including `to`.
func (l *Load) View(from, to time.Time) LoadView {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := LoadView{Started: l.started, Ready: l.ready}
	for k, m := range l.minutes {
		if k >= from.Unix()/60 && k <= to.Unix()/60 {
			v.Minutes = append(v.Minutes, Minute{At: m.At, Backends: maps.Clone(m.Backends)})
		}
		if v.Since.IsZero() || m.At.Before(v.Since) {
			v.Since = m.At
		}
	}
	sort.Slice(v.Minutes, func(i, j int) bool { return v.Minutes[i].At.Before(v.Minutes[j].At) })
	return v
}
