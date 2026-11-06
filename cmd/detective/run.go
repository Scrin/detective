package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/runner"
)

// runRun runs Detective. It logs JSON to stdout, including why it couldn't start, so log collectors get a level
// and an error rather than a bare line on stderr.
func runRun(ctx context.Context, args []string, _ io.Writer) error {
	fs := newFlagSet("run")
	configPath := configFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		// Without a config there's no log format to follow: JSON, as run writes by default.
		log, _, _ := logging.New(logging.Options{Writer: os.Stdout, Levels: logging.Levels{Level: logging.LevelInfo}})
		log.With("component", logging.Runner).Log(ctx, logging.LevelCritical, "can't start", "err", err)
		return errFailed
	}
	log, levels, err := serviceLog(cfg, os.Stdout)
	if err != nil {
		return err
	}
	slog.SetDefault(log)
	if err := runner.Run(ctx, cfg, log, levels); err != nil {
		return errFailed // the runner logged it, at CRITICAL
	}
	return nil
}

// runHealthcheck asks a running Detective whether it's healthy, for container health checks: the image has no curl.
func runHealthcheck(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("healthcheck")
	configPath := configFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(cfg.Server.Listen)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scheme, client := "http", http.DefaultClient
	if cfg.Server.TLS != nil {
		// The certificate names the server's public name, not the loopback address this asks, and nothing leaves
		// the host: skipping verification here is safe.
		scheme = "https"
		client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // see above
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, port)+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	fmt.Fprint(stdout, string(body))
	if resp.StatusCode != http.StatusOK {
		return errFailed
	}
	return nil
}
