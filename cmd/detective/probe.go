package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/report"
)

func runProbe(ctx context.Context, args []string, stdout io.Writer) (err error) {
	fs := newFlagSet("probe")
	configPath := configFlag(fs)
	model := fs.String("model", "", "probe only this model (default: model and classify_model from the config)")
	burst := fs.Int("burst", 0, "after probing and a minute's wait, send up to this many requests back to back to find the real rate limit (spends quota)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, end := traceCommand(ctx, cfg, "probe")
	defer func() { end(err) }()
	if cfg.LLM == nil {
		return errors.New("the config has no llm section")
	}
	client, err := llm.New(cfg.LLM, clock.Real{})
	if err != nil {
		return err
	}
	client.Log = component(logging.LLM)
	models := cfg.LLM.Models()
	if *model != "" {
		models = []string{*model}
	}

	rep := &report.Report{Noun: "model"}
	var results []*llm.ProbeResult
	for _, m := range models {
		fmt.Fprintf(os.Stderr, "probing %s: up to %d requests%s\n", m, llm.ProbeRequests, pacingNote(cfg.LLM.RequestsPerMinute, llm.ProbeRequests))
		r := client.Probe(ctx, m)
		results = append(results, r)
		rep.Sections = append(rep.Sections, r.Section)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if *burst > 0 {
		fmt.Fprintf(os.Stderr, "waiting a minute for the probe's requests to leave the rate-limit window\n")
		if err := (clock.Real{}).Sleep(ctx, rateLimitWindow); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "measuring the rate limit: up to %d requests back to back\n", *burst)
		sec := &report.Section{Name: "rate limit", URL: cfg.LLM.BaseURL, Uncounted: true}
		sec.Add(client.Burst(ctx, models[0], *burst))
		rep.Sections = append(rep.Sections, sec)
	}
	if err := rep.WriteText(stdout); err != nil {
		return err
	}
	writeSuggestion(stdout, results)
	if failed, _ := rep.Counts(); failed > 0 {
		return errFailed
	}
	return nil
}

// rateLimitWindow is the window providers usually count requests over.
const rateLimitWindow = 61 * time.Second

func pacingNote(perMinute float64, requests int) string {
	if perMinute <= 0 {
		return ""
	}
	d := time.Duration(float64(requests-1) * float64(time.Minute) / perMinute)
	return fmt.Sprintf(", paced at %g a minute (at least %s; thinking models take longer)", perMinute, d.Round(time.Second))
}

// writeSuggestion prints llm settings every probed model works with.
func writeSuggestion(w io.Writer, results []*llm.ProbeResult) {
	if len(results) == 0 {
		return
	}
	f := config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema}
	rank := map[string]int{config.ResponseFormatNone: 0, config.ResponseFormatJSONObject: 1, config.ResponseFormatJSONSchema: 2}
	for _, r := range results {
		if r.Features.Tools != config.ToolsNative {
			f.Tools = config.ToolsPrompt
		}
		if rank[r.Features.ResponseFormat] < rank[f.ResponseFormat] {
			f.ResponseFormat = r.Features.ResponseFormat
		}
	}
	fmt.Fprintf(w, "\nSuggested llm settings:\n  features: { tools: %s, response_format: %s }\n", f.Tools, f.ResponseFormat)
	var thinkers []string
	for _, r := range results {
		if r.ThinkingOff != nil {
			thinkers = append(thinkers, r.Section.Name)
		}
	}
	switch len(thinkers) {
	case 0:
		return
	case 1:
		fmt.Fprintf(w, "  # %s thinks by default. This turns thinking off for every request:\n", thinkers[0])
	default:
		fmt.Fprintf(w, "  # %s think by default. This turns thinking off for every request:\n", strings.Join(thinkers, " and "))
	}
	fmt.Fprintf(w, "  # extra_body: { chat_template_kwargs: { enable_thinking: false } }\n")
}
