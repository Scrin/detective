package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/suppress"
	"github.com/Scrin/detective/internal/webapi"
)

func runRules(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFlagSet("rules")
	configPath := configFlag(fs)
	suggest := fs.Bool("suggest", false, "print only the suggested rules, as YAML to add under suppress: in the config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, cfg, "rules")
	if err != nil {
		return err
	}
	defer st.Close()
	rep, err := webapi.RulesReport(ctx, st, cfg, clock.Real{}.Now())
	if err != nil {
		return err
	}
	if *suggest {
		if len(rep.Suggestions) == 0 {
			fmt.Fprintf(stdout, "# No suggestions: no problem has %d findings marked noise and none useful or of the wrong cause in the last %d days.\n", suppress.SuggestAt, rep.Days)
			return nil
		}
		fmt.Fprintln(stdout, "suppress:")
		for _, s := range rep.Suggestions {
			fmt.Fprint(stdout, s.YAML)
		}
		return nil
	}
	writeRules(stdout, rep)
	return nil
}

// writeRules prints the rules with what each held back, the suggestions with their evidence and YAML, and the problems
// one more noise label would suggest a rule for.
func writeRules(w io.Writer, rep suppress.Report) {
	if len(rep.Rules) == 0 {
		fmt.Fprintln(w, "No suppression rules in the config.")
	} else {
		fmt.Fprintf(w, "Rules, and what each held back in the last %d days:\n", rep.Days)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  NAME\tSTATE\tACTION\tUNTIL\tHELD BACK\tQUIETED\tCOVERS")
		for _, r := range rep.Rules {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%d\t%d\t%s\n", r.Name, r.State, r.Action, r.Until, r.Candidates, r.Quieted, r.Covers)
		}
		_ = tw.Flush()
	}
	if len(rep.Suggestions) == 0 {
		fmt.Fprintf(w, "\nNo suggestions: no problem has %d findings marked noise and none useful or of the wrong cause in the last %d days.\n", suppress.SuggestAt, rep.Days)
	}
	for _, s := range rep.Suggestions {
		fmt.Fprintf(w, "\nSuggested for %q, %s:\n", s.Title, s.Action)
		for _, r := range s.Rules {
			fmt.Fprintf(w, "  %s: %s\n", r.Name, r.Covers)
		}
		if slices.ContainsFunc(s.Rules, func(r suppress.SuggestedRule) bool { return r.Alongside }) {
			fmt.Fprintln(w, "  Other signals joined its candidates, and a candidate is held back only when a rule matches every signal of it. Their rules are alongside rules: they hold a signal back only next to another rule's, never alone, and don't mark it as known noise for triage.")
		}
		if len(s.Existing) > 0 {
			fmt.Fprintf(w, "  With %s, configured already.\n", strings.Join(s.Existing, ", "))
		}
		if s.Critical > 0 {
			fmt.Fprintf(w, "  Critical candidates among them: %d. A rule holds a critical candidate back only with critical: true, which this leaves out; add it only if you mean it.\n", s.Critical)
		}
		fmt.Fprintln(w, "  Findings:")
		for _, f := range s.Findings {
			note := ""
			if f.Note != "" {
				note = ": " + f.Note
			}
			fmt.Fprintf(w, "    %s  %s  %s  %s%s\n", f.ShortID, f.Verdict, cmp.Or(f.Feedback, "not reviewed"), f.Title, note)
		}
		fmt.Fprintf(w, "\n%s", indent(s.YAML, "    "))
	}
	if len(rep.Almost) > 0 {
		fmt.Fprintln(w, "\nOne more noise label suggests a rule for:")
		for _, a := range rep.Almost {
			fmt.Fprintf(w, "  %s  %s\n", a.ShortID, a.Title)
		}
	}
}

func indent(s, by string) string {
	lines := strings.SplitAfter(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = by + l
		}
	}
	return strings.Join(lines, "")
}
