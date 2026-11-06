package main

import (
	"context"
	"fmt"
	"io"

	"github.com/Scrin/detective/internal/check"
	"github.com/Scrin/detective/internal/clock"
)

func runCheck(ctx context.Context, args []string, stdout io.Writer) (err error) {
	fs := newFlagSet("check")
	configPath := configFlag(fs)
	output := fs.String("output", "text", "output format: text or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *output != "text" && *output != "json" {
		return fmt.Errorf("unknown output format %q", *output)
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	ctx, end := traceCommand(ctx, cfg, "check")
	defer func() { end(err) }()
	rep := check.New(cfg, clock.Real{}).Run(ctx)
	if len(rep.Sections) == 0 {
		return fmt.Errorf("%s configures no connections", *configPath)
	}
	if *output == "json" {
		err = rep.WriteJSON(stdout)
	} else {
		err = rep.WriteText(stdout)
	}
	if err != nil {
		return err
	}
	if failed, _ := rep.Counts(); failed > 0 {
		return errFailed
	}
	return nil
}
