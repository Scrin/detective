package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/inject"
)

// runInject pushes a synthetic shop's logs, metrics and traces to an OTLP/HTTP endpoint, with faults, for demos and
// integration tests against grafana/otel-lgtm.
func runInject(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("inject")
	otlp := fs.String("otlp", "http://127.0.0.1:4318", "OTLP/HTTP endpoint")
	backfill := fs.Duration("backfill", 0, "push this much log history first; Loki takes logs up to a week old")
	faults := fs.Bool("faults", false, "end with the faults: a full disk on db and a new connection error in checkout")
	continuous := fs.Bool("continuous", false, "keep pushing live, with the faults for 5 minutes every -fault-every")
	every := fs.Duration("every", 10*time.Second, "how often to push in -continuous")
	faultEvery := fs.Duration("fault-every", 30*time.Minute, "how often the faults come in -continuous")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p := &inject.Pusher{URL: *otlp}
	clk := clock.Real{}
	now := clk.Now()
	if *backfill > 0 {
		for from := now.Add(-*backfill); from.Before(now); from = from.Add(10 * time.Minute) {
			to := from.Add(10 * time.Minute)
			if to.After(now) {
				to = now
			}
			if err := p.Logs(ctx, inject.Lines(inject.Shop, from, to)); err != nil {
				return fmt.Errorf("backfill: %w", err)
			}
		}
		fmt.Fprintf(stdout, "pushed %s of log history\n", *backfill)
	}
	if err := push(ctx, p, now.Add(-*every), now, *faults); err != nil {
		return err
	}
	if *faults {
		fmt.Fprintln(stdout, "pushed the faults")
	}
	for *continuous {
		last := now
		if err := clk.Sleep(ctx, *every); err != nil {
			return nil //nolint:nilerr // stopping is how continuous mode ends
		}
		now = clk.Now()
		fault := now.Sub(now.Truncate(*faultEvery)) < 5*time.Minute
		if err := push(ctx, p, last, now, fault); err != nil {
			fmt.Fprintf(stdout, "push: %v\n", err)
		}
	}
	return nil
}

// push sends the lines from `from` up to `to`, the metrics and a trace at `to`, and the fault lines when fault is set.
func push(ctx context.Context, p *inject.Pusher, from, to time.Time, fault bool) error {
	lines := inject.Lines(inject.Shop, from, to)
	if fault {
		for i := range inject.Shop {
			s := &inject.Shop[i]
			for j, l := range inject.Faults[s.Name] {
				lines = append(lines, inject.LogLine{Service: s, T: to.Add(-time.Duration(j+1) * time.Second), Line: l})
			}
		}
	}
	if err := p.Logs(ctx, lines); err != nil {
		return err
	}
	if err := p.Metrics(ctx, inject.Shop, to, fault); err != nil {
		return err
	}
	return p.Spans(ctx, inject.Shop, to, fault)
}
