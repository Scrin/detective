package check

import (
	"fmt"
	"time"

	"github.com/Scrin/detective/internal/report"
)

// endingWithin is how close to its end a suppression rule gets a warning, so it's renewed or removed on purpose.
const endingWithin = 7 * 24 * time.Hour

// suppressRules reports each suppression rule: working, ending within a week, or ended. They aren't connections, so
// the section isn't counted as one.
func (c *Checker) suppressRules() *report.Section {
	if len(c.cfg.Suppress) == 0 {
		return nil
	}
	now := c.clock.Now()
	res := &report.Section{Name: "suppression rules", Uncounted: true}
	for _, r := range c.cfg.Suppress {
		end := r.End.In(c.cfg.Location).Format("2006-01-02 15:04")
		it := report.Item{Name: r.Name, Status: report.OK, Detail: fmt.Sprintf("%s %s until %s: %s", r.Action, r.Covers(), end, r.Reason)}
		switch left := r.End.Sub(now); {
		case left <= 0:
			it.Status, it.Detail = report.Warn, fmt.Sprintf("ended %s, so it holds nothing back", end)
			it.Hint = "renew its until if the noise it held back is still noise, or remove it"
		case left <= endingWithin:
			it.Status, it.Detail = report.Warn, fmt.Sprintf("%s %s, ends %s", r.Action, r.Covers(), end)
			it.Hint = "renew its until if the noise is still noise; otherwise let it end"
		}
		res.Add(it)
	}
	return res
}
