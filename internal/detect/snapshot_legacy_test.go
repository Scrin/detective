package detect

import (
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/inventory"
)

// TestLegacyFingerprints: snapshots v0.4 and earlier saved, fingerprinted over the whole entity mapping, are still
// taken up while the settings are the same, a watch's and the intake's alike, so the start after the narrower
// fingerprints came doesn't read every history again; they're past the fingerprint check, to their data.
func TestLegacyFingerprints(t *testing.T) {
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	set := Settings{HistoryStep: time.Minute, BaselineDays: 7}
	w := newWatch(config.Signal{Name: "load", PromQL: "load"}, mapping, set)
	if w.legacyFingerprint() == w.fingerprint() {
		t.Fatal("the two fingerprints are the same: the test proves nothing")
	}
	snap := Snapshot{Name: BaselinePrefix + "load", Fingerprint: w.legacyFingerprint(), Until: now, Data: []byte("not a snapshot")}
	if why := w.restore(snap, now); why == "the signal's query or the history settings changed" {
		t.Errorf("a watch's snapshot with the old fingerprint: %q", why)
	}
	snap.Fingerprint = "something else"
	if why := w.restore(snap, now); why != "the signal's query or the history settings changed" {
		t.Errorf("a watch's snapshot with another fingerprint: %q", why)
	}

	in := NewIntake(set, nil, []config.Scope{{Name: "all", Logs: `{host="a"}`}}, mapping)
	isnap := Snapshot{Name: IntakeSnapshot, Fingerprint: in.legacyFingerprint(), Until: now, Data: []byte("not a snapshot")}
	if _, why := in.RestoreSnapshot(isnap); why == "the scopes or the entity settings changed" {
		t.Errorf("the intake's snapshot with the old fingerprint: %q", why)
	}
}
