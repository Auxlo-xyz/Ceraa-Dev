package telegram

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ceraa/internal/agentnote"
)

func isolateDiskWatch(t *testing.T) {
	t.Helper()
	t.Setenv("CERAA_HOME", t.TempDir())
	previous := diskUsageSource
	t.Cleanup(func() { diskUsageSource = previous })
}

func diskNotes() int {
	notes := 0
	entries, err := os.ReadDir(filepath.Join(DiskNoteTestDir()))
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() && filepath.Ext(e.Name()) == ".json" {
				notes++
			}
		}
	}
	return notes
}

// DiskNoteTestDir exposes where the guard queues notes; tests read it through
// the same path the production code writes.
func DiskNoteTestDir() string { return agentNoteDirForTest() }

func TestDiskWatchWarnsOncePerCrossing(t *testing.T) {
	isolateDiskWatch(t)
	pct := 88.0
	diskUsageSource = func(string) (float64, error) { return pct, nil }

	checkDiskThreshold(90) // below threshold: armed, no note
	if notes := diskNotes(); notes != 0 {
		t.Fatalf("%d notes below threshold, want 0", notes)
	}
	pct = 91
	checkDiskThreshold(90) // first crossing: one note
	if notes := diskNotes(); notes != 1 {
		t.Fatalf("%d notes after the first crossing, want 1", notes)
	}
	checkDiskThreshold(90) // still above: no duplicate within the gap
	if notes := diskNotes(); notes != 1 {
		t.Fatalf("%d notes while still above threshold, want 1", notes)
	}
	// Restart duplicate: a fresh state must not greet again while the
	// reminder gap has not elapsed. The state file carries that fact.
	if err := os.Remove(diskWatchStatePath()); err != nil {
		t.Fatal(err)
	}
	checkDiskThreshold(90)
	if notes := diskNotes(); notes != 1 {
		t.Fatalf("%d notes after a restart-shaped state loss, want 1", notes)
	}
}

func TestDiskWatchReArmsBelowTheBand(t *testing.T) {
	isolateDiskWatch(t)
	pct := 91.0
	diskUsageSource = func(string) (float64, error) { return pct, nil }
	checkDiskThreshold(90)
	if notes := diskNotes(); notes != 1 {
		t.Fatalf("%d notes after the first crossing, want 1", notes)
	}
	pct = 83
	// Below the re-arm band: re-armed, and the queued note is stale (the
	// problem it describes is gone), so the guard drops it rather than
	// letting the next turn spend tokens on it.
	checkDiskThreshold(90)
	if notes := diskNotes(); notes != 0 {
		t.Fatalf("%d notes while re-arming, want 0 (stale note dropped)", notes)
	}
	pct = 94
	checkDiskThreshold(90) // a real second crossing: a fresh note
	if notes := diskNotes(); notes != 1 {
		t.Fatalf("%d notes after the second crossing, want 1", notes)
	}
}

func TestDiskWatchRemindsWhileStuckHigh(t *testing.T) {
	isolateDiskWatch(t)
	pct := 93.0
	diskUsageSource = func(string) (float64, error) { return pct, nil }
	checkDiskThreshold(90)
	if notes := diskNotes(); notes != 1 {
		t.Fatalf("%d notes after the first crossing, want 1", notes)
	}
	// Age the last reminder past the gap: the device never dropped, so the
	// reminder fires again rather than being ignored into a full disk.
	state := loadDiskWatchState()
	state.LastRemindedAt = time.Now().Add(-2 * diskRemindGap)
	saveDiskWatchState(state)
	checkDiskThreshold(90)
	if notes := diskNotes(); notes != 2 {
		t.Fatalf("%d notes after the gap elapsed, want 2", notes)
	}
}

// readAgentNotes reads the queued note files the same way the runner would,
// without consuming them: the helper keeps the store intact so assertions run
// in any order.
func readAgentNotes(t *testing.T) []agentnote.Note {
	t.Helper()
	entries, err := os.ReadDir(DiskNoteTestDir())
	if err != nil {
		return nil
	}
	var notes []agentnote.Note
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(DiskNoteTestDir(), e.Name()))
		if err != nil {
			continue
		}
		var n agentnote.Note
		if json.Unmarshal(raw, &n) == nil && n.Body != "" {
			notes = append(notes, n)
		}
	}
	return notes
}

func TestDiskWatchNoteBodyNamesTheDevice(t *testing.T) {
	isolateDiskWatch(t)
	diskUsageSource = func(string) (float64, error) { return 92.4, nil }
	checkDiskThreshold(90)
	notes := readAgentNotes(t)
	if len(notes) != 1 {
		t.Fatalf("%d notes, want 1", len(notes))
	}
	if want := "The disk holding "; len(notes[0].Body) < len(want) || notes[0].Body[:len(want)] != want {
		t.Errorf("note body = %q, want it to start %q", notes[0].Body, want)
	}
	if fmt.Sprintf("%.0f%%", 92.4) != "92%" {
		t.Error("rounding assumption changed")
	}
}
