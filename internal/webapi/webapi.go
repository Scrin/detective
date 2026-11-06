// Package webapi serves /api from the store: findings with the case and candidate behind them, feedback, and the
// settings the web UI needs. `detective run` and `detective serve` both use it.
package webapi

import (
	"context"
	"errors"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/version"
)

// pastFindings is how many earlier findings with the same fingerprint a finding's detail lists.
const pastFindings = 10

// API implements server.API over a store.
type API struct {
	Store  *store.Store
	Clock  clock.Clock
	Config *config.Config
	// OnFeedback, when set, is called with each feedback recorded, for metrics.
	OnFeedback func(feedback string)
}

// Settings is what the web UI needs to know about the configuration.
type Settings struct {
	Version  string `json:"version"`
	Timezone string `json:"timezone"`
	// Shadow, MinSeverity and MaxPerDay decide which findings are notified, for "would notify" and the evaluation.
	Shadow      bool     `json:"shadow"`
	MinSeverity string   `json:"min_severity"`
	MaxPerDay   int      `json:"max_per_day"`
	Feedbacks   []string `json:"feedbacks"`
}

// Findings returns the findings that started within since, newest first. A finding without an end takes its
// candidate's, which findings from before Detective ended them at a restart lack.
func (a *API) Findings(ctx context.Context, since time.Duration) ([]server.Item, error) {
	now := a.Clock.Now()
	from, to := now.Add(-since), now.Add(time.Minute)
	fs, err := a.Store.Findings(ctx, from, to, 1000)
	if err != nil {
		return nil, err
	}
	ends := map[string]time.Time{}
	cs, err := a.Store.Candidates(ctx, from, to, 1000)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		ends[c.ID] = c.End
	}
	items := make([]server.Item, 0, len(fs))
	for _, f := range fs {
		if f.End.IsZero() {
			f.End = ends[f.ID]
		}
		items = append(items, a.item(f))
	}
	return items, nil
}

// Finding returns a finding by its ID or short ID, with its case, its candidate and the earlier findings with the
// same fingerprint.
func (a *API) Finding(ctx context.Context, id string) (server.Detail, error) {
	f, cs, err := a.Store.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return server.Detail{}, server.ErrNotFound
	}
	if err != nil {
		return server.Detail{}, err
	}
	d := server.Detail{Case: cs, Past: []server.Item{}}
	c, err := a.Store.Candidate(ctx, f.ID)
	switch {
	case err == nil:
		d.Candidate = c.Candidate
		if f.End.IsZero() {
			f.End = c.End
		}
	case !errors.Is(err, store.ErrNotFound):
		return server.Detail{}, err
	}
	d.Finding = a.item(f)
	past, err := a.Store.PastFindings(ctx, f.Fingerprint, f.Start, pastFindings)
	if err != nil {
		return server.Detail{}, err
	}
	for _, p := range past {
		d.Past = append(d.Past, a.item(p))
	}
	return d, nil
}

// Feedback records feedback on a finding, given by its ID or short ID.
func (a *API) Feedback(ctx context.Context, id, feedback, note string) error {
	f, _, err := a.Store.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return server.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := a.Store.SetFeedback(ctx, f.ID, feedback, note, a.Clock.Now()); err != nil {
		return err
	}
	if a.OnFeedback != nil {
		a.OnFeedback(feedback)
	}
	return nil
}

// Settings returns what the web UI needs to know about the configuration.
func (a *API) Settings() any {
	n := a.Config.Notify
	return Settings{
		Version:     version.String(),
		Timezone:    a.Config.Location.String(),
		Shadow:      n.Shadow,
		MinSeverity: string(n.Alertmanager.MinSeverity),
		MaxPerDay:   n.Alertmanager.MaxPerDay,
		Feedbacks:   finding.Feedbacks,
	}
}

func (a *API) item(f finding.Finding) server.Item {
	return server.Item{Finding: f, ShortID: f.Short(), WouldNotify: f.Notifiable(a.Config.Notify.Alertmanager.MinSeverity)}
}
