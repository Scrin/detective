package main

import (
	"context"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/otlp"
)

// startTracing sets up the tracing cfg or the OTEL_* variables ask for, for a command other than run, which fails
// to start without it. A command carries on untraced when its tracing can't be set up, and says why.
func startTracing(ctx context.Context, cfg *config.Config, command string, reg prometheus.Registerer) *otlp.Provider {
	log := component(logging.Tracing)
	settings, err := otlp.Resolve(cfg, os.Getenv)
	if err == nil {
		var tp *otlp.Provider
		if tp, err = otlp.Setup(ctx, settings, otlp.Options{Registerer: reg, Log: log, Command: command}); err == nil {
			return tp
		}
	}
	log.Warn("tracing off", "err", err)
	return nil
}

// stopTracing sends the spans still queued, waiting a few seconds at most.
func stopTracing(tp *otlp.Provider) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tp.Shutdown(ctx); err != nil {
		component(logging.Tracing).Warn("spans not sent at exit", "err", err)
	}
}

// traceCommand traces a run of command, a CLI command that works and exits, as one trace; for development, such as
// a backtest's whole run. Call end with the command's error when it's done.
func traceCommand(ctx context.Context, cfg *config.Config, command string) (context.Context, func(err error)) {
	tp := startTracing(ctx, cfg, command, nil)
	ctx, span := tracing.Start(ctx, command)
	return ctx, func(err error) {
		tracing.Fail(span, err)
		span.End()
		stopTracing(tp)
	}
}
