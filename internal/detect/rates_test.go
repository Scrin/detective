package detect

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// scopeLog answers each query with its lines: n an hour of one error message per container. It records what's read.
type scopeLog struct {
	hourly map[string]map[string]int // by query, then container
	read   map[string]time.Duration  // by query, how much time was read
}

func (s *scopeLog) Lines(_ context.Context, q string, from, to time.Time, _ int) ([]query.LogLine, bool, error) {
	s.read[q] += to.Sub(from)
	var out []query.LogLine
	for at := from.Truncate(time.Minute); at.Before(to); at = at.Add(time.Minute) {
		for _, c := range slices.Sorted(maps.Keys(s.hourly[q])) {
			if !at.Before(from) && at.Minute() < s.hourly[q][c] {
				out = append(out, query.LogLine{
					T: at, Labels: map[string]string{"host": "a", "compose_project": c, "container_name": c},
					Line: fmt.Sprintf("dial tcp 192.0.2.%d: connection refused", at.Minute()),
				})
			}
		}
	}
	return out, false, nil
}

// TestRatesKeptAcrossScopes restarts the intake with other scopes than it had: the rates of those that stay are kept and
// their history isn't read again; a new scope's is, and so is one's whose query changed, without counting a line twice.
func TestRatesKeptAcrossScopes(t *testing.T) {
	const shop, db, all = `{compose_project="shop"}`, `{compose_project="db"}`, `{compose_project=~"shop|db"}`
	hourly := map[string]map[string]int{shop: {"shop": 4}, db: {"db": 7}, all: {"shop": 4, "db": 7}}
	stop := time.Date(2026, 11, 20, 12, 30, 0, 0, time.UTC)
	week, dayBefore := stop.Add(-7*24*time.Hour), stop.Add(-24*time.Hour)
	compose := inventory.NewMapping(config.Entities{Preset: "compose"})
	start := func(scopes []config.Scope, m inventory.Mapping) (*Intake, *scopeLog) {
		src := &scopeLog{hourly: hourly, read: map[string]time.Duration{}}
		return NewIntake(Settings{}, src, scopes, m), src
	}
	before, _ := start([]config.Scope{{Name: "shop", Logs: shop}}, compose)
	if err := before.Seed(t.Context(), week, stop); err != nil {
		t.Fatal(err)
	}
	snap, err := before.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	templates, known := before.State()
	// perHour is how many errors of container's the intake counted in the whole hour ago hours before the stop's.
	perHour := func(in *Intake, container string, ago int) int {
		total := 0
		for key, hours := range in.counts {
			if key[:len("a/"+container)] == "a/"+container {
				total += hours[stop.Unix()/3600-int64(ago)]
			}
		}
		return total
	}

	for name, tc := range map[string]struct {
		scopes          []config.Scope
		unread          []string
		read            map[string]time.Duration
		shopThen, dbNow int // errors an hour: the shop's five days ago, the database's an hour ago
	}{
		"the same":                 {scopes: []config.Scope{{Name: "shop", Logs: shop}}, shopThen: 4},
		"renamed":                  {scopes: []config.Scope{{Name: "web", Logs: shop}}, shopThen: 4},
		"one more":                 {scopes: []config.Scope{{Name: "shop", Logs: shop}, {Name: "db", Logs: db}}, unread: []string{"db"}, read: map[string]time.Duration{db: 24 * time.Hour}, shopThen: 4, dbNow: 7},
		"a wider query":            {scopes: []config.Scope{{Name: "shop", Logs: all}}, unread: []string{"shop"}, read: map[string]time.Duration{all: 24 * time.Hour}, shopThen: 4, dbNow: 7},
		"another in place of it":   {scopes: []config.Scope{{Name: "db", Logs: db}}, unread: []string{"db"}, read: map[string]time.Duration{db: 24 * time.Hour}, shopThen: 4, dbNow: 7},
		"two that read some twice": {scopes: []config.Scope{{Name: "shop", Logs: shop}, {Name: "all", Logs: all}}, unread: []string{"all"}, read: map[string]time.Duration{all: 24 * time.Hour}, shopThen: 4, dbNow: 7},
	} {
		t.Run(name, func(t *testing.T) {
			in, src := start(tc.scopes, compose)
			in.Restore(templates, known)
			readTo, unread, why := in.RestoreSnapshot(snap)
			if why != "" || !readTo.Equal(stop) {
				t.Fatalf("restored to %s: %q", readTo, why)
			}
			var names []string
			for _, s := range unread {
				names = append(names, s.Name)
			}
			if !slices.Equal(names, tc.unread) {
				t.Errorf("unread %v, want %v", names, tc.unread)
			}
			if err := in.SeedScopes(t.Context(), unread, dayBefore, readTo); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(src.read, tc.read) {
				t.Errorf("read %v, want %v", src.read, tc.read)
			}
			if n := perHour(in, "shop", 5*24); n != tc.shopThen {
				t.Errorf("the shop had %d errors an hour five days ago, want %d", n, tc.shopThen)
			}
			// An hour both runs read, and the one the stop cut in two.
			for _, ago := range []int{0, 1} {
				if n := perHour(in, "shop", ago); n != 4 {
					t.Errorf("the shop had %d errors %d hours ago, want 4", n, ago)
				}
				if n := perHour(in, "db", ago); n != tc.dbNow {
					t.Errorf("the database had %d errors %d hours ago, want %d", n, ago, tc.dbNow)
				}
			}
			if n := len(in.recent); n != len(in.counts) {
				t.Errorf("%d templates have recent lines, %d counts", n, len(in.counts))
			}
			// A database error that's in the history is no new one after the start.
			if err := in.Seed(t.Context(), readTo, stop); err != nil {
				t.Fatal(err)
			}
			if res := in.Evaluate(t.Context(), stop, stop.Add(2*time.Hour)); len(res.Opened) != 0 {
				t.Errorf("opened %+v", res.Opened)
			}
		})
	}

	t.Run("other entity settings", func(t *testing.T) {
		in, _ := start([]config.Scope{{Name: "shop", Logs: shop}}, inventory.NewMapping(config.Entities{Preset: "kubernetes"}))
		if _, _, why := in.RestoreSnapshot(snap); why != "the entity settings changed" || len(in.counts) != 0 {
			t.Errorf("restored %d counts: %q", len(in.counts), why)
		}
	})

	// A snapshot of a version that didn't say which queries it counted serves the same scopes only.
	t.Run("saved by an earlier version", func(t *testing.T) {
		old := snap
		if old.Data, err = encode(intakeState{ReadTo: stop, Counts: before.counts, Recent: before.recent}); err != nil {
			t.Fatal(err)
		}
		same, _ := start([]config.Scope{{Name: "shop", Logs: shop}}, compose)
		if _, unread, why := same.RestoreSnapshot(old); why != "" || len(unread) != 0 || len(same.counts) == 0 {
			t.Errorf("the same scopes: %d counts, unread %v, %q", len(same.counts), unread, why)
		}
		more, _ := start([]config.Scope{{Name: "shop", Logs: shop}, {Name: "db", Logs: db}}, compose)
		if _, _, why := more.RestoreSnapshot(old); why != "the scopes or the entity settings changed" {
			t.Errorf("other scopes: %q", why)
		}
	})

	// A template gone for longer than the rates look back, as after its scope went, isn't kept for ever.
	t.Run("long gone", func(t *testing.T) {
		late := snap
		if late.Data, err = encode(intakeState{ReadTo: stop.Add(8 * 24 * time.Hour), Counts: before.counts, Recent: before.recent}); err != nil {
			t.Fatal(err)
		}
		in, _ := start([]config.Scope{{Name: "shop", Logs: shop}}, compose)
		if _, _, why := in.RestoreSnapshot(late); why != "" || len(in.counts) != 0 || len(in.recent) != 0 {
			t.Errorf("kept %d counts and %d recent: %q", len(in.counts), len(in.recent), why)
		}
	})
}
