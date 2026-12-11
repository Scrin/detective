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

// TestAfterAlerts: a candidate whose alerts were in it by its first triage is judged then; one an alert joined later
// is judged the settle after the last alert started, as the live loop judges it again, with the signals added since.
func TestAfterAlerts(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	mem := detect.Signal{ID: "mem", Detector: "deviation", Start: t0}
	cpu := detect.Signal{ID: "cpu", Detector: "deviation", Start: t0.Add(2 * time.Minute)}
	early := detect.Signal{ID: "alert/A/a", Detector: "alert", Name: "A", Start: t0.Add(time.Minute)}
	late := detect.Signal{ID: "alert/B/b", Detector: "alert", Name: "B", Start: t0.Add(40 * time.Minute)}
	disk := detect.Signal{ID: "disk", Detector: "deviation", Start: t0.Add(41 * time.Minute)}

	if at, again := afterAlerts(correlate.Candidate{Start: t0, Signals: []detect.Signal{mem, early, cpu}}); !at.IsZero() || again != nil {
		t.Errorf("alerts in by the first triage: %v %v", at, again)
	}
	at, again := afterAlerts(correlate.Candidate{Start: t0, Signals: []detect.Signal{mem, early, cpu, late, disk}})
	if want := t0.Add(43 * time.Minute); !at.Equal(want) || again == nil {
		t.Fatalf("an alert joining later: %v %v, want %v", at, again, want)
	}
	if !again.Since.Equal(t0.Add(replaySettle)) || !slices.Equal(again.Added, []string{"alert/B/b", "disk"}) {
		t.Errorf("again: %+v", again)
	}
	ended := correlate.Candidate{Start: t0, End: t0.Add(41 * time.Minute), Signals: []detect.Signal{mem, late}}
	if at, _ := afterAlerts(ended); !at.Equal(ended.End) {
		t.Errorf("ended before the settle: %v", at)
	}
}
