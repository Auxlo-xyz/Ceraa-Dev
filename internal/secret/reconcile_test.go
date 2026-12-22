package secret

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/paths"
	"ceraa/internal/sessiondb"
)

// resetStoreState isolates one reconciliation test: a fresh data
// directory, no cached session database handle from an earlier test,
// and no default store or absent marker carried over.
func resetStoreState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	t.Setenv("CERAA_SESSION_FILE", "")
	t.Setenv("CERAA_FAZE_DIR", "")
	reset := func() {
		mu.Lock()
		defaultStore = nil
		absentStore = false
		mu.Unlock()
		_ = sessiondb.Close()
	}
	reset()
	t.Cleanup(reset)
	return dir
}

func writeRandomKey(t *testing.T, path string) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatal(err)
	}
	return key
}

func asideFiles(t *testing.T, dir, prefix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix+".bak-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// Doctor on a fresh install must create nothing: no key at either
// location, and the lazy Lookup path must not mint one either.
func TestDoctorOnFreshInstallCreatesNoKey(t *testing.T) {
	dir := resetStoreState(t)
	present, err := InitDefaultIfPresent()
	if err != nil {
		t.Fatal(err)
	}
	if present {
		t.Fatal("fresh install reported a present store")
	}
	if _, ok := Lookup("anything"); ok {
		t.Fatal("lookup on absent store returned a value")
	}
	for _, path := range []string{paths.SecretKeyPath(), filepath.Join(dir, "secret.key"), filepath.Join(dir, "faze-secrets")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s exists after doctor on a fresh install (err=%v)", path, err)
		}
	}
}

// Doctor, then start, then doctor: one key at the current path only,
// and doctor reads the store the daemon wrote.
func TestDoctorThenStartThenDoctorOneKey(t *testing.T) {
	dir := resetStoreState(t)
	if _, err := InitDefaultIfPresent(); err != nil {
		t.Fatal(err)
	}
	if err := InitDefault(); err != nil {
		t.Fatal(err)
	}
	if err := SetUser("house_key", "value-123"); err != nil {
		t.Fatal(err)
	}
	present, err := InitDefaultIfPresent()
	if err != nil || !present {
		t.Fatalf("doctor after start: present=%v err=%v", present, err)
	}
	if got, err := Get("house_key"); err != nil || got != "value-123" {
		t.Fatalf("doctor read %q, %v; want the daemon's stored value", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secret.key")); !os.IsNotExist(err) {
		t.Errorf("legacy key exists (err=%v); want current path only", err)
	}
}

// The fresh-install conflict the old doctor created: legacy key and
// empty legacy store beside a different current key. Boot recovers
// by setting the empty legacy side aside, deleting nothing.
func TestConflictEmptyLegacySideRecovers(t *testing.T) {
	dir := resetStoreState(t)
	// Old doctor: legacy init mints the legacy key and store.
	if err := Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
	// Daemon minted its own current key before hitting the conflict.
	writeRandomKey(t, paths.SecretKeyPath())

	if err := InitDefault(); err != nil {
		t.Fatalf("boot with empty legacy side refused: %v", err)
	}
	if err := SetUser("after_recovery", "ok"); err != nil {
		t.Fatal(err)
	}
	if got, err := Get("after_recovery"); err != nil || got != "ok" {
		t.Fatalf("get after recovery = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secret.key")); !os.IsNotExist(err) {
		t.Errorf("legacy key still in place (err=%v)", err)
	}
	if asides := asideFiles(t, dir, "secret.key"); len(asides) != 1 {
		t.Errorf("legacy key asides = %v, want exactly one renamed copy", asides)
	}
}

// The mirror conflict: the legacy store holds entries and the
// current side is an empty stray mint. The legacy key is adopted
// and its entries import, so the secret still decrypts.
func TestConflictEmptyCurrentSideAdoptsLegacy(t *testing.T) {
	dir := resetStoreState(t)
	if err := Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
	if err := SetUser("legacy_secret", "sealed-by-legacy"); err != nil {
		t.Fatal(err)
	}
	legacyKey, err := os.ReadFile(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	writeRandomKey(t, paths.SecretKeyPath())

	if err := InitDefault(); err != nil {
		t.Fatalf("boot with empty current side refused: %v", err)
	}
	if got, err := Get("legacy_secret"); err != nil || got != "sealed-by-legacy" {
		t.Fatalf("imported legacy secret = %q, %v", got, err)
	}
	currentKey, err := os.ReadFile(paths.SecretKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(currentKey, legacyKey) {
		t.Error("current key is not the adopted legacy key")
	}
	if asides := asideFiles(t, filepath.Dir(paths.SecretKeyPath()), "secret.key"); len(asides) != 1 {
		t.Errorf("stray current key asides = %v, want one", asides)
	}
}

// Both sides populated: boot still refuses, the error names both
// paths and both counts with a recovery move, and nothing moves.
func TestConflictBothPopulatedRefusesActionably(t *testing.T) {
	dir := resetStoreState(t)
	if err := InitDefault(); err != nil {
		t.Fatal(err)
	}
	if err := SetUser("current_secret", "current"); err != nil {
		t.Fatal(err)
	}
	// A populated legacy store beside it, sealed by a different key.
	if err := Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
	if err := SetUser("legacy_secret", "legacy"); err != nil {
		t.Fatal(err)
	}

	err := InitDefault()
	if err == nil {
		t.Fatal("boot with two populated keys succeeded; want refusal")
	}
	for _, want := range []string{filepath.Join(dir, "secret.key"), paths.SecretKeyPath(), "1 entries", "mv "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not contain %q", err, want)
		}
	}
	for _, path := range []string{filepath.Join(dir, "secret.key"), paths.SecretKeyPath()} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("key %s moved or deleted on refusal: %v", path, err)
		}
	}
}
