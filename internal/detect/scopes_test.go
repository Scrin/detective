package detect_test

import (
	"slices"
	"testing"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
)

func TestScopeSignals(t *testing.T) {
	sigs := detect.ScopeSignals([]config.Scope{
		{Name: "shop", Logs: `{app="shop"}`},
		{Name: "shop-errors", Logs: `{app="shop"} |~ "(?i)error"`},
	})
	all, errs := sigs[0], sigs[1]
	if all.Direction != config.DirectionBoth || !slices.Contains(all.Detectors, config.DetectorAbsence) {
		t.Errorf("a scope of whole streams: direction %q, detectors %q, want both ways and absence", all.Direction, all.Detectors)
	}
	// Errors that stop, or that come seldom, are good news.
	if errs.Direction != config.DirectionUp || slices.Contains(errs.Detectors, config.DetectorAbsence) {
		t.Errorf("a scope of error lines: direction %q, detectors %q, want up, without absence", errs.Direction, errs.Detectors)
	}
	if want := `sum by (<by>) (rate({app="shop"} |~ "(?i)error"[<window>]))`; errs.LogQL != want || errs.Name != "log_volume_shop_errors" {
		t.Errorf("signal %s = %s, want %s", errs.Name, errs.LogQL, want)
	}
}
