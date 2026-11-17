package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/Scrin/detective/internal/store"
)

const storeUsage = "usage: detective store copy -from <detective.db> [-replace]: copies the SQLite store of an earlier " +
	"Detective into the store store.url names"

// runStore runs a store subcommand. There's one: copy, from SQLite, where Detective kept its store before.
func runStore(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "copy" {
		return errors.New(storeUsage)
	}
	fs := newFlagSet("store copy")
	configPath := configFlag(fs)
	from := fs.String("from", "", "the SQLite store: detective.db from an earlier Detective's data_dir, copied while it was stopped")
	replace := fs.Bool("replace", false, "empty the store first, such as one a Detective already started on")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *from == "" || fs.NArg() > 0 {
		return errors.New(storeUsage)
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if cfg.Store.URL == "" {
		return errors.New("store copy copies into Detective's store: set store.url in the config")
	}
	st, err := store.New(cfg.Store, "store copy")
	if err != nil {
		return err
	}
	defer st.Close()
	started := time.Now()
	rep, err := st.CopyFromSQLite(ctx, *from, *replace)
	if err != nil {
		return err
	}
	host, database, _ := st.Target()
	fmt.Fprintf(stdout, "Copied %s into the store %s on %s in %s:\n\n", *from, database, host, time.Since(started).Round(time.Millisecond))
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "table\trows")
	for _, t := range []string{"candidates", "findings", "judgements", "templates", "known_templates", "classifications", "cursors", "snapshots"} {
		line := fmt.Sprintf("%s\t%d", t, rep.Rows[t])
		if n := rep.Skipped[t]; n > 0 {
			line += fmt.Sprintf("\t(%d left out: the same key as another once cleaned of invalid text)", n)
		}
		fmt.Fprintln(tw, line)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if !rep.Evaluated.IsZero() {
		fmt.Fprintf(stdout, "\nIt had evaluated up to %s; Detective carries on from there.\n", rep.Evaluated.UTC().Format(time.RFC3339))
	}
	fmt.Fprintln(stdout, "Give Detective the signals and scopes of the one the store came from, so it starts from the copied history.")
	return nil
}
