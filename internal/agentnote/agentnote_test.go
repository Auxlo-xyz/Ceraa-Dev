package agentnote

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ceraa/internal/paths"
)

func isolateDataDir(t *testing.T) {
	t.Helper()
	previous := os.Getenv("CERAA_HOME")
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Cleanup(func() { _ = os.Setenv("CERAA_HOME", previous) })
}

func TestWriteAndDrain(t *testing.T) {
	isolateDataDir(t)
	if err := Write("disk", "disk at 91%"); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Second note written later must come back first-in-first-out.
	time.Sleep(2 * time.Millisecond)
	if err := Write("update", "updated to v1.1.8"); err != nil {
		t.Fatalf("write: %v", err)
	}
	notes := Drain()
	if len(notes) != 2 {
		t.Fatalf("got %d notes, want 2", len(notes))
	}
	if notes[0].Kind != "disk" || notes[1].Kind != "update" {
		t.Fatalf("order wrong: %s then %s", notes[0].Kind, notes[1].Kind)
	}
	if notes[0].Body != "disk at 91%" {
		t.Fatalf("body wrong: %q", notes[0].Body)
	}
	if again := Drain(); len(again) != 0 {
		t.Fatalf("drain is not consuming: %d left", len(again))
	}
}

func TestDrainConsumesGarbage(t *testing.T) {
	isolateDataDir(t)
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Dir(), "1-bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Dir(), "2-empty.json"), []byte(`{"kind":"x","body":"  "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if notes := Drain(); len(notes) != 0 {
		t.Fatalf("got %d notes, want 0", len(notes))
	}
	entries, err := os.ReadDir(Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("garbage survived: %d entries", len(entries))
	}
}

func TestDrainCaps(t *testing.T) {
	isolateDataDir(t)
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < DrainLimit+5; i++ {
		if err := os.WriteFile(filepath.Join(Dir(), fmt.Sprintf("%d-disk.json", i)), []byte(`{"kind":"disk","body":"n"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if notes := Drain(); len(notes) != DrainLimit {
		t.Fatalf("got %d notes, want cap %d", len(notes), DrainLimit)
	}
	if entries, _ := os.ReadDir(Dir()); len(entries) != 0 {
		t.Fatalf("cap left %d files behind", len(entries))
	}
}

func TestWriteRejectsEmptyAndPathKinds(t *testing.T) {
	isolateDataDir(t)
	if err := Write("disk", "  "); err == nil {
		t.Fatal("empty body accepted")
	}
	if err := Write("a/b", "x"); err == nil {
		t.Fatal("path kind accepted")
	}
}

var _ = paths.DataDir
var _ = filepath.Join
