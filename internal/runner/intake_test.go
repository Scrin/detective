package runner

import (
	"context"
	"log/slog"
	"maps"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// logHistory is a Loki with a line a minute in every stream. It counts how much time of each query's lines is read.
type logHistory map[string]time.Duration

func (h logHistory) Lines(_ context.Context, q string, from, to time.Time, _ int) ([]query.LogLine, bool, error) {
	h[q] += to.Sub(from)
	var out []query.LogLine
	for at := from; at.Before(to); at = at.Add(time.Minute) {
		out = append(out, query.LogLine{T: at, Labels: map[string]string{"host": q}, Line: "connection refused"})
	}
	return out, false, nil
}

// TestReadLogHistory starts four times: first reading a week, then only what came since the stop, then that and the day
// of a scope that's new, and last, with the entity settings changed, the day of every scope.
func TestReadLogHistory(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const day = 24 * time.Hour
	shop, db := config.Scope{Name: "shop", Logs: "shop"}, config.Scope{Name: "db", Logs: "db"}
	now := time.Date(2026, 11, 20, 12, 30, 0, 0, time.UTC)
	lag := config.DefaultLag
	for i, tc := range []struct {
		scopes []config.Scope
		preset string
		read   logHistory
	}{
		{scopes: []config.Scope{shop}, preset: "compose", read: logHistory{"shop": 7*day - lag}},
		{scopes: []config.Scope{shop}, preset: "compose", read: logHistory{"shop": 10 * time.Minute}},
		{scopes: []config.Scope{shop, db}, preset: "compose", read: logHistory{"shop": 10 * time.Minute, "db": day - lag}},
		{scopes: []config.Scope{shop, db}, preset: "kubernetes", read: logHistory{"shop": day - lag, "db": day - lag}},
	} {
		cfg := config.Default()
		cfg.Scopes = tc.scopes
		r := &Runner{cfg: &cfg, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), clk: clock.NewManual(now), st: st, m: newMetrics(prometheus.NewRegistry())}
		read := logHistory{}
		r.intake = detect.NewIntake(detect.Settings{}, nil, tc.scopes, inventory.NewMapping(config.Entities{Preset: tc.preset}))
		r.intake.History = read
		templates, known, err := st.Templates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r.intake.Restore(templates, known)
		if err := r.readLogHistory(ctx, now, len(templates) == 0); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(read, tc.read) {
			t.Errorf("start %d read %v, want %v", i+1, read, tc.read)
		}
		r.saveState(ctx)
		now = now.Add(10 * time.Minute)
	}
}
