package main

import (
	"flag"
	"fmt"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
)

// replayFlags are the flags of the commands that replay history against the backends: how much of the backends'
// time the replay may take, and where it keeps what it reads.
type replayFlags struct {
	pace  *float64
	cache *string
}

// addReplayFlags adds -pace, and -cache when withCache.
func addReplayFlags(fs *flag.FlagSet, withCache bool) replayFlags {
	f := replayFlags{pace: fs.Float64("pace", query.DefaultShare,
		"the most of each backend's time the replay's queries take: after each request it waits to keep their share under this, longer when the backend slows down, "+
			"and it backs off when the backend fails or refuses for load; 1 doesn't wait")}
	if withCache {
		f.cache = fs.String("cache", "",
			"keep what the replay reads in this directory, so a later replay of the same period reads it from there and asks the backends nothing; "+
				"ranges that ended less than an hour before the replay aren't kept")
	}
	return f
}

// check reports a flag out of range, before anything connects.
func (f replayFlags) check() error {
	if *f.pace <= 0 || *f.pace > 1 {
		return fmt.Errorf("-pace must be above 0 and at most 1, such as 0.5, got %g", *f.pace)
	}
	return nil
}

// apply paces m, l and t, any of which may be nil, and gives them the cache, for the backends in eps.
func (f replayFlags) apply(eps *conn.Endpoints, m *query.Metrics, l *query.Logs, t *query.Traces) error {
	log := component(logging.Query)
	if m != nil {
		m.Pace = &query.Pace{Share: *f.pace, Log: log}
	}
	if l != nil {
		l.Pace = &query.Pace{Share: *f.pace, Log: log}
	}
	if t != nil {
		t.Pace = &query.Pace{Share: *f.pace, Log: log}
	}
	if f.cache == nil || *f.cache == "" {
		return nil
	}
	settled := clock.Real{}.Now().Add(-query.CacheSettle)
	var err error
	if m != nil && eps.Prometheus != nil {
		if m.Cache, err = query.NewCache(*f.cache, eps.Prometheus.Base.String(), settled); err != nil {
			return err
		}
	}
	if l != nil && eps.Loki != nil {
		if l.Cache, err = query.NewCache(*f.cache, eps.Loki.Base.String(), settled); err != nil {
			return err
		}
	}
	if t != nil && eps.Tempo != nil {
		if t.Cache, err = query.NewCache(*f.cache, eps.Tempo.Base.String(), settled); err != nil {
			return err
		}
	}
	return nil
}

// paceSummary adds what the pacing and the cache did to load, the replay's requests, when load isn't nil, and
// returns a line saying so for the progress output, empty when there's nothing to say.
func paceSummary(load *queryLoad, m *query.Metrics, l *query.Logs, t *query.Traces) string {
	var paused time.Duration
	var hits int64
	add := func(backend string, p *query.Pace, c *query.Cache) {
		if p.Paused() == 0 && c.Hits() == 0 {
			return
		}
		if load != nil {
			b := load.backend(backend)
			b.Paused, b.Cached = p.Paused(), c.Hits()
		}
		paused += p.Paused()
		hits += c.Hits()
	}
	if m != nil {
		add(query.BackendPrometheus, m.Pace, m.Cache)
	}
	if l != nil {
		add(query.BackendLoki, l.Pace, l.Cache)
	}
	if t != nil {
		add(query.BackendTempo, t.Pace, t.Cache)
	}
	if paused == 0 && hits == 0 {
		return ""
	}
	return fmt.Sprintf("paced: %s of pauses between requests; %d requests answered from -cache", paused.Round(time.Second), hits)
}
