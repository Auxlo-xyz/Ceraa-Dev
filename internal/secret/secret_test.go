package secret

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestInitAndSetGetDelete(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "secret.key")
	secretFile := filepath.Join(dir, "secrets.json")

	// Override default paths for test
	// Override HOME for any future tests, though we use explicit paths
	t.Setenv("HOME", dir)

	if err := Init(keyFile, secretFile); err != nil {
		t.Fatal(err)
	}

	// Set a secret
	if err := Set("test-key", "sk-12345678901234567890"); err != nil {
		t.Fatal(err)
	}

	// Get the secret
	val, err := Get("test-key")
	if err != nil {
		t.Fatal(err)
	}
	if val != "sk-12345678901234567890" {
		t.Errorf("expected secret value, got %q", val)
	}

	// Verify it's not stored in plaintext, wherever the store keeps it
	plaintext := readStoreBytes(t, filepath.Join(dir, "faze-secrets"))
	if containsPlaintext(plaintext, "sk-12345678901234567890") {
		t.Error("secret stored in plaintext")
	}

	// List should show the key
	names := List()
	if len(names) != 1 || names[0] != "test-key" {
		t.Errorf("expected [test-key], got %v", names)
	}

	// Delete
	if err := Delete("test-key"); err != nil {
		t.Fatal(err)
	}

	// Verify deleted
	_, err = Get("test-key")
	if err == nil {
		t.Error("expected error after delete")
	}
}

func TestEmptyStore(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "secret.key")
	secretFile := filepath.Join(dir, "secrets.json")

	t.Setenv("HOME", dir)

	if err := Init(keyFile, secretFile); err != nil {
		t.Fatal(err)
	}

	_, err := Get("nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent secret")
	}

	names := List()
	if len(names) != 0 {
		t.Errorf("expected empty list, got %v", names)
	}
}

func readStoreBytes(t *testing.T, dir string) string {
	t.Helper()
	var buf []byte
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		buf = append(buf, data...)
		return nil
	})
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	return string(buf)
}

func containsPlaintext(s, secret string) bool {
	for i := 0; i <= len(s)-len(secret); i++ {
		if s[i:i+len(secret)] == secret {
			return true
		}
	}
	return false
}

// TestConcurrentWritersDoNotLoseAnEntry is the guard for two surfaces touching
// the same map. Without a lock this either loses a write or the runtime ends the
// process on a concurrent map access, and the second is the one a reader notices.
func TestConcurrentWritersDoNotLoseAnEntry(t *testing.T) {
	dir := t.TempDir()
	if err := Init(filepath.Join(dir, "key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}

	const writers = 16
	const perWriter = 24
	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				name := fmt.Sprintf("k-%d-%d", w, i)
				if err := Set(name, "v"); err != nil {
					errs <- err
					return
				}
				if _, err := Get(name); err != nil {
					errs <- err
					return
				}
				List()
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	got := List()
	if len(got) != writers*perWriter {
		t.Fatalf("stored %d names, want %d: a concurrent write was lost", len(got), writers*perWriter)
	}
}

// The dashboard validates names client-side against this list, so the list
// must be the truth rather than a copy quoted in the page.
func TestReservedPrefixesAreExposedForValidation(t *testing.T) {
	prefixes := ReservedPrefixes()
	if len(prefixes) == 0 {
		t.Fatal("no reserved prefixes exposed")
	}
	for _, prefix := range prefixes {
		if !IsInternal(prefix + "anything") {
			t.Errorf("exposed prefix %q does not match IsInternal", prefix)
		}
	}
}

// A key file that already exists with loose permissions is tightened on load:
// this key decrypts every stored secret, so a group- or world-readable copy is
// the whole store in someone else's hands.
func TestAnExistingKeyFileIsTightened(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "secret.key")
	if err := os.WriteFile(keyFile, []byte("kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateKey(keyFile); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("key file is %o after load, want no group or other bits", perm)
	}
}
