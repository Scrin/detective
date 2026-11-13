package runner

import (
	"context"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
)

// alertLinks are the links a finding's alert carries: its page in the web UI, when server.external_url is set, and
// its primary signal in Grafana's Explore, when Grafana is configured. A link that can't be made is left out.
func (r *Runner) alertLinks(ctx context.Context, f finding.Finding, now time.Time) map[string]string {
	out := map[string]string{}
	if u := r.cfg.Server.ExternalURL; u != "" {
		out[finding.FindingURL] = strings.TrimSuffix(u, "/") + "/findings/" + f.Short()
	}
	b := r.links.Builder(ctx)
	if b == nil {
		return out
	}
	// An open candidate's latest look is in memory; an ended one's is in the store.
	c, ok := r.lastSeen[f.ID]
	if !ok {
		stored, err := r.st.Candidate(ctx, f.ID)
		if err != nil {
			r.logs.notify.DebugContext(ctx, "explore link missing", "finding", f.Short(), "err", err)
			return out
		}
		c = stored.Candidate
	}
	if len(c.Signals) == 0 {
		return out
	}
	if ls := b.Signals([]detect.Signal{c.Primary()}, c.End, now)[0]; len(ls) > 0 {
		out[finding.ExploreURL] = ls[0].URL
	}
	return out
}
