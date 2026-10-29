package telegram

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMTProtoUploadNoCredential(t *testing.T) {
	oldID, oldHash := bakedAPIID, bakedAPIHash
	defer func() { bakedAPIID, bakedAPIHash = oldID, oldHash }()

	bakedAPIID, bakedAPIHash = "", ""
	os.Unsetenv("CERAA_TG_API_ID")
	os.Unsetenv("CERAA_TG_API_HASH")

	if _, _, ok := mtprotoCredentials(); ok {
		t.Fatal("expected no credential to resolve")
	}
	if err := mtprotoUpload("token", 123, "missing.bin", "missing.bin", ""); !errors.Is(err, errMTProtoUnavailable) {
		t.Fatalf("want errMTProtoUnavailable, got %v", err)
	}
}

func TestMTProtoPeerTarget(t *testing.T) {
	cases := []struct {
		chatID    int64
		kind      string
		id        int64
	}{
		{7598252261, "user", 7598252261},
		{483920, "user", 483920},
		{-483920, "chat", 483920},
		{-1001234567890, "channel", 1234567890},
		{-1009000000001, "channel", 9000000001},
	}
	for _, tc := range cases {
		kind, id := mtprotoPeerTarget(tc.chatID)
		if kind != tc.kind || id != tc.id {
			t.Errorf("mtprotoPeerTarget(%d) = (%q, %d), want (%q, %d)", tc.chatID, kind, id, tc.kind, tc.id)
		}
	}
}

func TestMTProtoMimeType(t *testing.T) {
	dir := t.TempDir()
	// The extension table mime.TypeByExtension consults is environment
	// dependent on Linux, so only the deterministic outcomes are asserted:
	// an unknown extension falls back to the generic stream type, and any
	// system-resolved type loses its charset parameter.
	unknown := filepath.Join(dir, "noext")
	if err := os.WriteFile(unknown, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mtprotoMimeType(unknown); got != "application/octet-stream" {
		t.Errorf("mtprotoMimeType(noext) = %q, want application/octet-stream", got)
	}
	known := filepath.Join(dir, "report.pdf")
	if err := os.WriteFile(known, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mtprotoMimeType(known); got == "" || strings.Contains(got, ";") {
		t.Errorf("mtprotoMimeType(report.pdf) = %q, want a type without a charset parameter", got)
	}
}
