package secret

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLookupRoundTrip covers the lazy path surfaces take when nobody upstream
// called Init: Ensure opens the standard store under a temporary HOME, Set
// stores, Lookup resolves, Delete clears.
func TestLookupRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dataDir := filepath.Join(home, ".config", "ceraa")
	t.Setenv("CERAA_HOME", dataDir)
	t.Setenv("CERAA_SESSION_FILE", filepath.Join(dataDir, "sessions"))
	t.Setenv("CERAA_FAZE_DIR", "")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := Ensure(); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := Set("test.api_key", "s3cret-value"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	value, ok := Lookup("test.api_key")
	if !ok || value != "s3cret-value" {
		t.Fatalf("Lookup = %q, %v, want the stored value", value, ok)
	}
	if _, ok := Lookup("test.missing"); ok {
		t.Fatal("Lookup(missing) = ok, want unresolved")
	}
	if err := Delete("test.api_key"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := Lookup("test.api_key"); ok {
		t.Fatal("Lookup after Delete = ok, want unresolved")
	}
}
