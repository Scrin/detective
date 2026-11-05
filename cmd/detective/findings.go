package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/store"
)

// openStore opens the store a running Detective keeps in data_dir. SQLite lets both use it at once.
func openStore(ctx context.Context, cfg *config.Config) (*store.Store, error) {
	return openStoreAt(ctx, cfg.DataDir)
}

func openStoreAt(ctx context.Context, dataDir string) (*store.Store, error) {
	path := filepath.Join(dataDir, "detective.db")
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no store at %s: run `detective run` first, or set data_dir", path)
	}
	return store.Open(ctx, path)
}

func runFindings(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("findings")
	configPath := configFlag(fs)
	since := fs.Duration("since", 7*24*time.Hour, "how far back to list")
	show := fs.String("show", "", "show one finding in full: its verdict, causes, evidence and what the verifier dropped")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	if *show != "" {
		return showFinding(ctx, st, *show, cfg.Location, stdout)
	}
	now := clock.Real{}.Now()
	found, err := st.Findings(ctx, now.Add(-*since), now.Add(time.Minute), 500)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		fmt.Fprintf(stdout, "No findings in the last %s.\n", *since)
		return nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTARTED\tVERDICT\tSEVERITY\tCONFIDENCE\tNOTIFIED\tFEEDBACK\tTITLE")
	for _, f := range found {
		notified := ""
		if f.Notified {
			notified = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", f.Short(), f.Start.In(cfg.Location).Format("01-02 15:04"), f.Verdict.Verdict,
			f.Verdict.Severity, f.Verdict.Confidence, notified, f.Feedback, f.Verdict.Title)
	}
	return tw.Flush()
}

func showFinding(ctx context.Context, st *store.Store, id string, loc *time.Location, w io.Writer) error {
	f, cs, err := st.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("no finding %q: `detective findings` lists them", id)
	}
	if err != nil {
		return err
	}
	v := f.Verdict
	fmt.Fprintf(w, "%s  %s\n%s, %s, %s confidence; from %s", f.Short(), v.Title, v.Verdict, v.Severity, v.Confidence, f.Start.In(loc).Format("2006-01-02 15:04"))
	if !f.End.IsZero() {
		fmt.Fprintf(w, " to %s", f.End.In(loc).Format("15:04"))
	}
	fmt.Fprintf(w, "\n\n%s\n", v.Summary)
	if len(v.Causes) > 0 {
		fmt.Fprintln(w, "\nProbable causes:")
		for _, c := range v.Causes {
			fmt.Fprintf(w, "- %s (%s)\n", c.Text, strings.Join(c.Evidence, ", "))
			for _, q := range c.Quotes {
				fmt.Fprintf(w, "    %q\n", q)
			}
		}
	}
	if len(v.NextChecks) > 0 {
		fmt.Fprintln(w, "\nNext checks:")
		for _, n := range v.NextChecks {
			fmt.Fprintf(w, "- %s\n", n)
		}
	}
	if len(f.Problems) > 0 {
		fmt.Fprintln(w, "\nThe verifier:")
		for _, p := range f.Problems {
			fmt.Fprintf(w, "- %s\n", p)
		}
	}
	if f.Feedback != "" {
		fmt.Fprintf(w, "\nFeedback: %s %s\n", f.Feedback, f.FeedbackNote)
	}
	if cs != nil && cs.Pack != nil {
		fmt.Fprintf(w, "\nEvidence (%s, %s, %d tool calls, %d requests, %d prompt tokens):\n\n%s", cs.Model, cs.Prompt, cs.ToolCalls,
			cs.Usage.Requests, cs.Usage.PromptTokens, cs.Pack.String())
	}
	return nil
}

func runFeedback(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("feedback")
	configPath := configFlag(fs)
	note := fs.String("note", "", "why, in a few words")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 || !slices.Contains(finding.Feedbacks, fs.Arg(1)) {
		return fmt.Errorf("usage: detective feedback [-note text] <finding> <%s>", strings.Join(finding.Feedbacks, "|"))
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	f, _, err := st.Finding(ctx, fs.Arg(0))
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("no finding %q: `detective findings` lists them", fs.Arg(0))
	}
	if err != nil {
		return err
	}
	if err := st.SetFeedback(ctx, f.ID, fs.Arg(1), *note, clock.Real{}.Now()); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Recorded %s on %s: %s\n", fs.Arg(1), f.Short(), f.Verdict.Title)
	return nil
}
