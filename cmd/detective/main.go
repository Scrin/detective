// Command detective finds anomalies in an LGTM stack and reports the few that matter.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "time/tzdata" // the configured timezone must load in images without zoneinfo

	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/memlimit"
	"github.com/Scrin/detective/internal/version"
)

const defaultConfigPath = "detective.yaml"

type command struct {
	name    string
	summary string
	run     func(ctx context.Context, args []string, stdout io.Writer) error
}

var commands = []command{
	{"run", "watch the stack: detect, correlate, store and annotate", runRun},
	{"healthcheck", "ask a running Detective whether it's healthy (for container health checks)", runHealthcheck},
	{"check", "connect to every configured backend and report what works", runCheck},
	{"discover", "list entities and suggest an entities config", runDiscover},
	{"probe", "test the LLM endpoint's features and limits", runProbe},
	{"backtest", "run the detectors over history and report what they find", runBacktest},
	{"investigate", "ask the LLM what happened to something over a time window", runInvestigate},
	{"findings", "list findings, or show one in full with its evidence", runFindings},
	{"feedback", "record whether a finding was useful, noise or the wrong cause", runFeedback},
	{"rules", "list the suppression rules with what each held back, and the rules feedback suggests", runRules},
	{"eval", "judge labelled findings again with other models or prompts, and score them against the labels", runEval},
	{"metricml", "replay learned models of metric series over history, and report what they would have flagged", runMetricML},
	{"serve", "serve the API and web UI over a store, without watching anything", runServe},
	{"inject", "push a synthetic shop's telemetry with faults to an OTLP endpoint, for demos and tests", runInject},
	{"version", "print the version", runVersion},
}

// errFailed means the command ran and reported failures; it sets a non-zero exit status without more output.
var errFailed = errors.New("failed")

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	logLevel = levelFlag{w: stderr}
	setCLILog(stderr, logging.LevelWarn)
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		usage(stderr)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	for _, c := range commands {
		if c.name != args[0] {
			continue
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		version.SetCommand(c.name)
		// The soft memory limit, from GOMEMLIMIT, the container's limit or the machine's memory: every command reads
		// series, the backtests and replays most of all.
		memlimit.Set()
		err := c.run(ctx, args[1:], stdout)
		switch {
		case err == nil:
			return 0
		case errors.Is(err, flag.ErrHelp):
			return 0
		case errors.Is(err, errFailed):
			return 1
		}
		fmt.Fprintf(stderr, "detective %s: %v\n", c.name, err)
		return 1
	}
	fmt.Fprintf(stderr, "detective: unknown command %q\n\n", args[0])
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprintf(w, "Usage: detective <command> [flags]\n\nCommands:\n")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-10s %s\n", c.name, c.summary)
	}
	fmt.Fprintf(w, "\nRun 'detective <command> -h' for a command's flags.\n")
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("detective "+name, flag.ContinueOnError)
	fs.Var(&logLevel, "log-level", "trace, debug, info, notice, warn, error or critical (default: log.level for run and serve, warn for the rest)")
	return fs
}

// logLevel is -log-level, which every command takes. Setting it sets the other commands' logger at once; run and
// serve read it to override log.level.
var logLevel levelFlag

type levelFlag struct {
	name string
	w    io.Writer
}

func (f *levelFlag) String() string { return f.name }

func (f *levelFlag) Set(s string) error {
	l, err := logging.ParseLevel(s)
	if err != nil {
		return err
	}
	f.name = s
	setCLILog(f.w, l)
	return nil
}

// setCLILog logs text at level to w, for the commands other than run and serve.
func setCLILog(w io.Writer, level slog.Level) {
	log, _, _ := logging.New(logging.Options{Writer: w, Format: "text", Levels: logging.Levels{Level: level}})
	slog.SetDefault(log)
}

// serviceLog returns run's and serve's logger: the config's levels and format, with -log-level over log.level.
func serviceLog(cfg *config.Config, w io.Writer) (*slog.Logger, *logging.Controller, error) {
	levels, err := cfg.Log.Levels()
	if err != nil {
		return nil, nil, fmt.Errorf("log: %w", err)
	}
	if logLevel.name != "" {
		if levels.Level, err = logging.ParseLevel(logLevel.name); err != nil {
			return nil, nil, err
		}
	}
	return logging.New(logging.Options{Writer: w, Format: cfg.Log.Format, Levels: levels})
}

// component returns the default logger for a component, for the commands that build Detective's parts themselves.
func component(name string) *slog.Logger { return slog.Default().With("component", name) }

func configFlag(fs *flag.FlagSet) *string {
	return fs.String("config", defaultConfigPath, "configuration file")
}

func loadConfig(path string) (*config.Config, error) {
	return config.Load(path)
}

func modelDuration(d time.Duration) model.Duration { return model.Duration(d) }

func runVersion(_ context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, err := fmt.Fprintf(stdout, "detective %s\n", version.String())
	return err
}
