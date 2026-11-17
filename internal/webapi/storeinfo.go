package webapi

import (
	"context"
	"math"
	"time"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
)

// storeDays is how far back the store's per-signal counts reach, for the Status page's table of signals.
const storeDays = 7

// StoreInfo is what the store holds: the database server's version and the database's size, each table's size and
// rows, and the snapshots a restart starts from; and, for the Status page's table of signals, the candidates each
// signal took part in over the last Days days, with the feedback their findings got.
type StoreInfo struct {
	Server    string           `json:"server"`
	Database  int64            `json:"database_bytes"`
	Bytes     map[string]int64 `json:"bytes"`
	Rows      map[string]int   `json:"rows"`
	Snapshots map[string]int64 `json:"snapshots"`
	Days      int              `json:"days"`
	Signals   []Source         `json:"signals"`
}

// StoreInfo returns what the store holds, and what each signal took part in lately.
func (a *API) StoreInfo(ctx context.Context) (any, error) {
	st, err := a.Store.Stats(ctx)
	if err != nil {
		return nil, err
	}
	now := a.Clock.Now()
	from, to := now.AddDate(0, 0, -storeDays), now.Add(time.Minute)
	cands, err := a.Store.Candidates(ctx, from, to, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	fs, err := a.Store.Findings(ctx, from, to, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	findings := make(map[string]finding.Finding, len(fs))
	for _, f := range fs {
		findings[f.ID] = f
	}
	started := make([]correlate.Candidate, 0, len(cands))
	for _, c := range cands {
		started = append(started, c.Candidate)
	}
	signals, _ := sources(started, findings, a.Config.Notify.Alertmanager.MinSeverity)
	return StoreInfo{Server: st.Server, Database: st.Database, Bytes: st.Bytes, Rows: st.Rows, Snapshots: st.Snapshots, Days: storeDays, Signals: top(signals, 0)}, nil
}
