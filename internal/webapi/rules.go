package webapi

import (
	"context"
	"math"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/suppress"
)

// Rules returns the suppression rules with what each held back in the last days, and the rules people's feedback
// suggests; see server.API.
func (a *API) Rules(ctx context.Context) (any, error) {
	return RulesReport(ctx, a.Store, a.Config, a.Clock.Now())
}

// RulesReport builds the rules' report from the store's last suppress.SuggestDays at now, for the API and the CLI.
func RulesReport(ctx context.Context, st *store.Store, cfg *config.Config, now time.Time) (suppress.Report, error) {
	from, to := now.AddDate(0, 0, -suppress.SuggestDays), now.Add(time.Minute)
	found, err := st.Findings(ctx, from, to, math.MaxInt32)
	if err != nil {
		return suppress.Report{}, err
	}
	rows, err := st.Candidates(ctx, from, to, math.MaxInt32)
	if err != nil {
		return suppress.Report{}, err
	}
	cands := make([]correlate.Candidate, len(rows))
	for i, r := range rows {
		cands[i] = r.Candidate
	}
	return suppress.Suggest(cfg.Suppress, found, cands, now, cfg.Location), nil
}
