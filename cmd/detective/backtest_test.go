package main

import (
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
)

// TestAlertsIn: each replayed alert is listed with the candidate it took part in and the other detectors' signals in
// it, alone when there are none, and with no candidate when it took part in none.
func TestAlertsIn(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	disk := detect.Signal{ID: "disk", Detector: "saturation", Name: "disk", Start: t0}
	full := detect.Signal{ID: "alert/DiskFull/a", Detector: "alert", Name: "DiskFull", Start: t0.Add(time.Hour)}
	late := detect.Signal{ID: "alert/BackupLate/b", Detector: "alert", Name: "BackupLate", Start: t0.Add(2 * time.Hour)}
	storm := detect.Signal{ID: "alert/Unreachable/c", Detector: "alert", Name: "Unreachable", Start: t0.Add(3 * time.Hour), JoinOnly: true}
	cands := []correlate.Candidate{
		{ID: "c1", Title: "disk filling", Signals: []detect.Signal{disk, full}},
		{ID: "c2", Title: "backup late", Signals: []detect.Signal{late}},
	}
	got := alertsIn([]detect.Signal{disk, full, late, storm}, cands)
	if len(got) != 3 {
		t.Fatalf("alerts: %+v", got)
	}
	if got[0].Candidate != "c1" || !slices.Equal(got[0].With, []string{"saturation disk"}) {
		t.Errorf("with Detective's signals: %+v", got[0])
	}
	if got[1].Candidate != "c2" || len(got[1].With) != 0 {
		t.Errorf("alone: %+v", got[1])
	}
	if got[2].Candidate != "" {
		t.Errorf("only joining, nothing to join: %+v", got[2])
	}
}
