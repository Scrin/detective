package runner

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/tracing"
)

// readLogHistory has the log intake learn its templates' usual rates before it evaluates. The first start reads a week.
// A later one goes on from the rates the run before it saved, so it reads only what that run hadn't: every scope since
// its stop, and the last day of the scopes that are new or whose query changed. Without saved rates it can use, it
// reads the last day of every scope.
func (r *Runner) readLogHistory(ctx context.Context, now time.Time, first bool) error {
	from := now.Add(-laterSeed)
	var unread []config.Scope
	if first {
		from = now.Add(-firstSeed)
	} else {
		snaps, err := r.st.Snapshots(ctx, detect.IntakeSnapshot)
		if err != nil {
			return err
		}
		var snap detect.Snapshot
		if len(snaps) > 0 {
			snap = snaps[0]
		}
		readTo, fresh, why := r.intake.RestoreSnapshot(snap)
		if why != "" {
			r.logs.intake.InfoContext(ctx, "log rates not restored", "reason", why)
		} else {
			from, unread = later(from, readTo), fresh
			r.logs.intake.InfoContext(ctx, "log rates restored", "read_to", readTo.UTC())
		}
	}
	r.logs.intake.InfoContext(ctx, "reading log history to learn templates and their rates", "hours", now.Sub(from).Hours(), "scopes", len(r.cfg.Scopes),
		"new_or_changed", scopeNames(unread))
	started := time.Now()
	ctx, span := tracing.Start(ctx, "read log history", trace.WithAttributes(attribute.Float64("detective.hours", now.Sub(from).Hours()),
		attribute.StringSlice("detective.scopes.new_or_changed", scopeNames(unread))))
	var err error
	if len(unread) > 0 {
		err = r.intake.SeedScopes(ctx, unread, now.Add(-laterSeed), from)
	}
	if err == nil {
		err = r.intake.Seed(ctx, from, now.Add(-time.Duration(r.cfg.Detect.Lag)))
	}
	span.SetAttributes(tracing.Lines.Int(r.intake.Lines), tracing.Templates.Int(r.intake.Templates()))
	tracing.End(span, &err)
	if err != nil {
		return err
	}
	r.logs.intake.InfoContext(ctx, "log history read", "lines", r.intake.Lines, "templates", r.intake.Templates(), "duration", time.Since(started).Round(time.Second))
	return nil
}

func scopeNames(scopes []config.Scope) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		out = append(out, s.Name)
	}
	return out
}
