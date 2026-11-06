package main

import (
	"context"
	"fmt"
	"io"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/inventory"
)

func runDiscover(ctx context.Context, args []string, stdout io.Writer) (err error) {
	fs := newFlagSet("discover")
	configPath := configFlag(fs)
	list := fs.Bool("list", false, "list every entity found")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, end := traceCommand(ctx, cfg, "discover")
	defer func() { end(err) }()
	eps, err := conn.Build(cfg)
	if err != nil {
		return fmt.Errorf("%w (run `detective check` for details)", err)
	}
	src, err := inventory.NewSources(eps)
	if err != nil {
		return err
	}
	d, err := inventory.Discover(ctx, src, clock.Real{}.Now())
	if err != nil {
		return err
	}
	if err := d.Report.WriteText(stdout); err != nil {
		return err
	}
	if *list {
		fmt.Fprintln(stdout)
		if err := d.WriteEntities(stdout); err != nil {
			return err
		}
	}
	fmt.Fprintln(stdout, "\nSuggested configuration:")
	if cfg.Entities.Preset != "" && cfg.Entities.Preset != d.Preset {
		fmt.Fprintf(stdout, "# The config uses preset %s.\n", cfg.Entities.Preset)
	}
	return d.WriteConfig(stdout)
}
