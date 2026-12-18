package logger

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/redact"
)

// A Bot API network failure quotes the request URL, and the URL carries the
// bot token whole. The log must never contain it, registered or not.
func TestLogRedactsBotTokenFromNetworkError(t *testing.T) {
	redact.ResetLiterals()
	t.Cleanup(redact.ResetLiterals)
	token := "123456789:AAFakeTokenValueForTestOnly1234567"
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "ceraa.log")
	l, err := Initialize(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// Unregistered: the credential pattern alone must catch it.
	uerr := &url.Error{Op: "Post", URL: "https://api.telegram.org/bot" + token + "/getUpdates", Err: fmt.Errorf("dial tcp: i/o timeout")}
	l.Warn("poll failed: " + uerr.Error())
	// Registered literal: a provider key with no vendor shape.
	redact.RegisterLiteral("plain-provider-key-value")
	l.Error("provider echoed plain-provider-key-value back")
	l.Flush()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), token) {
		t.Fatalf("bot token in log:\n%s", data)
	}
	if strings.Contains(string(data), "plain-provider-key-value") {
		t.Fatalf("registered literal in log:\n%s", data)
	}
	if !strings.Contains(string(data), "getUpdates") {
		t.Fatalf("log lost the diagnosable context:\n%s", data)
	}
}

func TestLogFilePermissionsTightened(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ceraa.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Initialize(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log perm = %o, want 600", perm)
	}
	dinfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dinfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("log dir perm = %o, want 700", perm)
	}
}

func TestLogRotationCapsSize(t *testing.T) {
	t.Setenv("CERAA_LOG_MAX_BYTES", "300")
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa.log")
	l, err := Initialize(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 40; i++ {
		l.Info(fmt.Sprintf("line %d padding padding padding", i))
	}
	l.Flush()
	for _, suffix := range []string{"", ".1", ".2", ".3"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatalf("missing rotated file %q: %v", suffix, err)
		}
		if info.Size() > 600 {
			t.Fatalf("%s size %d exceeds rotation cap slack", path+suffix, info.Size())
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s perm = %o, want 600", path+suffix, perm)
		}
	}
	if _, err := os.Stat(path + ".4"); !os.IsNotExist(err) {
		t.Fatal("rotation kept more than 3 backups")
	}
}
