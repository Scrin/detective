package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/links"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/runner"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/version"
	"github.com/Scrin/detective/internal/webapi"
	"github.com/Scrin/detective/internal/webui"
)

// runServe serves the API, and the web UI when it's turned on, over a store without watching anything: for
// developing the UI against real data, and for browsing a copy of a store. Feedback given here goes into that store.
func runServe(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("serve")
	configPath := configFlag(fs)
	storeURL := fs.String("store", "", "the store's connection string, such as a copy's (default: store.url from the config)")
	listen := fs.String("listen", "", "the address to listen on (default: server.listen from the config)")
	webUI := fs.Bool("web-ui", false, "serve the web UI, as server.web_ui does")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if *storeURL != "" {
		cfg.Store.URL = *storeURL
	}
	if *listen != "" {
		cfg.Server.Listen = *listen
	}
	cfg.Server.WebUI = cfg.Server.WebUI || *webUI
	// Logs go to stderr, so stdout keeps the lines for the person running it.
	log, levels, err := serviceLog(cfg, os.Stderr)
	if err != nil {
		return err
	}
	slog.SetDefault(log)
	st, err := openStore(ctx, cfg, "serve")
	if err != nil {
		return err
	}
	defer st.Close()

	clk := clock.Real{}
	status := runner.Status{Version: version.String(), Started: clk.Now(), Phase: "serve: showing a store, not watching", Annotations: "off: detective serve"}
	if t, ok, err := st.Cursor(ctx, "evaluated"); err == nil && ok {
		status.EvaluatedUpTo = t
	}
	serverLog := log.With("component", logging.Server)
	resolver, err := links.NewResolver(cfg, clk, serverLog)
	if err != nil {
		return err
	}
	api := &webapi.API{Store: st, Clock: clk, Config: cfg, Log: serverLog, Levels: levels, Links: resolver}
	reg := prometheus.NewRegistry()
	tp := startTracing(ctx, cfg, "serve", reg)
	defer stopTracing(tp)
	srv, err := server.New(cfg.Server, reg, func() error { return nil }, func() any { return status }, api, webui.Handler(), serverLog)
	if err != nil {
		return err
	}
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("server.listen: %w", err)
	}
	// Find where links into Grafana open now, to log it; a failure is tried again when links are needed.
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	resolver.Builder(lctx)
	cancel()
	host, database, user := st.Target()
	fmt.Fprintf(stdout, "Serving the store %s on %s as %s, on %s. Ctrl-C stops.\n", database, host, user, srv.Addr())
	if cfg.Server.WebUI {
		how, _ := cfg.Server.WebUIAccess()
		fmt.Fprintf(stdout, "The web UI is on, protected by %s.\n", how)
	}
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
