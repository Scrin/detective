package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/loki"
	"github.com/Scrin/detective/internal/source/prom"
	"github.com/Scrin/detective/internal/source/tempo"
)

// labelFlags collects repeated -entity label=value flags.
type labelFlags map[string]string

func (l labelFlags) String() string { return fmt.Sprint(map[string]string(l)) }

func (l labelFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" || val == "" {
		return fmt.Errorf("%q isn't label=value", v)
	}
	l[k] = val
	return nil
}

var _ flag.Value = labelFlags{}

func runInvestigate(ctx context.Context, args []string, stdout io.Writer) (err error) {
	fs := newFlagSet("investigate")
	configPath := configFlag(fs)
	entity := labelFlags{}
	fs.Var(entity, "entity", "label=value naming what to look at, such as host=web1 or container_name=api; repeatable")
	fromFlag := fs.String("from", "", "start, as 2006-01-02 15:04 or RFC 3339 (default: an hour before -to)")
	toFlag := fs.String("to", "", "end (default: now)")
	rounds := fs.Int("rounds", 5, "rounds of tool calls the LLM may make")
	verbose := fs.Bool("v", false, "also print the evidence the LLM saw and gathered")
	if err := fs.Parse(args); err != nil {
		return err
	}
	question := strings.Join(fs.Args(), " ")
	if question == "" {
		return errors.New(`usage: detective investigate [-entity label=value] [-from time] [-to time] "question"`)
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, end := traceCommand(ctx, cfg, "investigate")
	defer func() { end(err) }()
	if cfg.LLM == nil {
		return errors.New("investigate needs an llm section in the config")
	}
	now := clock.Real{}.Now()
	to, err := parseWhen(*toFlag, now, cfg.Location)
	if err != nil {
		return fmt.Errorf("-to: %w", err)
	}
	from, err := parseWhen(*fromFlag, to.Add(-time.Hour), cfg.Location)
	if err != nil {
		return fmt.Errorf("-from: %w", err)
	}
	if !from.Before(to) {
		return errors.New("-from must be before -to")
	}

	eps, err := conn.Build(cfg)
	if err != nil {
		return fmt.Errorf("%w (run `detective check` for details)", err)
	}
	pc, err := prom.New(eps.Prometheus)
	if err != nil {
		return err
	}
	metrics := query.NewMetrics(pc, 4)
	metrics.Log = component(logging.Query)
	sources := detect.Sources{Metrics: metrics}
	tools := &agent.Tools{Sources: sources, Scopes: cfg.Scopes, Now: func() time.Time { return to }, Location: cfg.Location}
	if eps.Loki != nil {
		logs := query.NewLogs(loki.New(eps.Loki))
		logs.Log = component(logging.Query)
		sources.Logs, tools.Lines = logs, logs
		tools.Sources = sources
	}
	if eps.Tempo != nil {
		tools.Tempo = tempo.New(eps.Tempo)
	}
	if now.Sub(to) < 10*time.Minute {
		for _, ep := range eps.Alertmanagers {
			tools.Alertmanagers = append(tools.Alertmanagers, alertmanager.New(ep))
		}
	}
	red, err := redact.ForConfig(cfg)
	if err != nil {
		return err
	}
	tools.Redact = red
	card := ""
	if cfg.SystemCard != "" {
		b, err := os.ReadFile(cfg.SystemCard)
		if err != nil {
			return err
		}
		card = string(b)
	}
	client, err := llm.New(cfg.LLM, clock.Real{})
	if err != nil {
		return err
	}
	client.Log = component(logging.LLM)

	pack := &agent.Pack{}
	desc := "everything"
	if len(entity) > 0 {
		desc = entity.String()
	}
	pack.Add(red, "question", "what to look at", fmt.Sprintf("%s, from %s to %s", desc,
		from.In(cfg.Location).Format("2006-01-02 15:04"), to.In(cfg.Location).Format("2006-01-02 15:04 MST")), false)
	if err := addKnown(ctx, cfg, pack, red, entity, from, to); err != nil {
		fmt.Fprintf(os.Stderr, "not using what Detective stored: %v\n", err)
	}
	fmt.Fprintf(os.Stderr, "investigating with %s, up to %d rounds of tools\n", cfg.LLM.Model, *rounds)
	triager := agent.NewTriager(client, cfg.LLM, tools, red, card)
	triager.Log = component(logging.Triage)
	cs, err := triager.Investigate(ctx, question, pack, *rounds)
	if err != nil {
		return err
	}
	v := cs.Verdict
	fmt.Fprintf(stdout, "%s\n(%s, %s confidence)\n\n%s\n", v.Title, v.Verdict, v.Confidence, v.Summary)
	if len(v.Causes) > 0 {
		fmt.Fprintln(stdout, "\nBecause:")
		for _, c := range v.Causes {
			fmt.Fprintf(stdout, "- %s (%s)\n", c.Text, strings.Join(c.Evidence, ", "))
		}
	}
	if len(v.NextChecks) > 0 {
		fmt.Fprintln(stdout, "\nNext:")
		for _, n := range v.NextChecks {
			fmt.Fprintf(stdout, "- %s\n", n)
		}
	}
	for _, p := range cs.Problems {
		fmt.Fprintf(stdout, "\nThe verifier: %s", p)
	}
	fmt.Fprintf(stdout, "\n(%d tool calls, %d requests, %d prompt tokens)\n", cs.ToolCalls, cs.Usage.Requests, cs.Usage.PromptTokens)
	if *verbose {
		fmt.Fprintf(stdout, "\nEvidence:\n\n%s", pack.String())
	}
	return nil
}

// addKnown adds what Detective stored about the window: candidates on the entity, and their findings.
func addKnown(ctx context.Context, cfg *config.Config, p *agent.Pack, red *redact.Redactor, entity labelFlags, from, to time.Time) error {
	loc := cfg.Location
	st, err := openStore(ctx, cfg, "investigate")
	if err != nil {
		return err
	}
	defer st.Close()
	cands, err := st.Candidates(ctx, from.Add(-24*time.Hour), to, 200)
	if err != nil {
		return err
	}
	found := 0
	for _, c := range cands {
		if !c.End.IsZero() && c.End.Before(from) || !matches(c.Candidate, entity) {
			continue
		}
		found++
		var lines []string
		for _, s := range c.Signals {
			lines = append(lines, fmt.Sprintf("%s: %s", s.Start.In(loc).Format("15:04"), s.Summary))
		}
		p.Add(red, "candidate", c.Title, strings.Join(lines, "\n"), false)
		if f, _, err := st.Finding(ctx, c.ID); err == nil {
			p.Add(red, "finding", f.Verdict.Title, fmt.Sprintf("%s, %s: %s", f.Verdict.Verdict, f.Verdict.Severity, f.Verdict.Summary), false)
		}
	}
	if found == 0 {
		p.Add(red, "note", "nothing raised", "Detective raised no candidate on this in the window.", false)
	}
	return nil
}

func matches(c correlate.Candidate, entity labelFlags) bool {
	if len(entity) == 0 {
		return true
	}
	for _, s := range c.Signals {
		for _, r := range []inventory.Ref{s.Entity.Scope, s.Entity.Group, s.Entity.Workload} {
			if v, ok := entity[r.Label]; ok && v == r.Value {
				return true
			}
		}
	}
	return false
}

// parseWhen reads a time as RFC 3339, "2006-01-02 15:04" or a date, in loc, or returns def for "".
func parseWhen(s string, def time.Time, loc *time.Location) (time.Time, error) {
	if s == "" {
		return def, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", time.DateOnly} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q isn't a time such as 2026-11-05 14:30 or RFC 3339", s)
}
