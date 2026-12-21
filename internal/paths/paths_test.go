package paths

import (
	"os"
	"path/filepath"
	"testing"
)

// Config lives in the data directory and nowhere else: CERAA_HOME pins
// it, XDG_CONFIG_HOME and the working directory are never consulted.
// The pre-consolidation candidate list read $HOME/.config/ceraa even
// under a pinned CERAA_HOME, so a second install beside the first was
// silently mixed with it.
func TestConfigFileIsTheOnlyLocation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got := ConfigFile(); got != filepath.Join(dir, "config.json") {
		t.Errorf("ConfigFile = %q, want the pinned data dir", got)
	}
	t.Setenv("CERAA_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ConfigFile(), filepath.Join(home, ".config", DirName, "config.json"); got != want {
		t.Errorf("ConfigFile = %q, want %q (XDG must not relocate it)", got, want)
	}
}

// Uploads must not land in /tmp: it is wiped on reboot, which silently deleted
// saved documents and every extraction done from them. The override exists so
// tests never touch the live files directory.
func TestFilesDirHonoursTheOverride(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "files")
	t.Setenv("CERAA_FILES_DIR", dir)
	if got := FilesDir(); got != dir {
		t.Fatalf("FilesDir() = %q, want the override %q", got, dir)
	}
}

func TestFilesDirNeverPointsAtTmp(t *testing.T) {
	t.Setenv("CERAA_FILES_DIR", "")
	if got := FilesDir(); got == filepath.Join(os.TempDir(), "ceraa-uploads") {
		t.Fatal("FilesDir() still points at the wiped-on-reboot /tmp location")
	}
}
