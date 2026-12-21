package envs

import (
	"strings"
	"testing"
)

// TestGetReadsCeraaPrefix pins the single supported prefix.
func TestGetReadsCeraaPrefix(t *testing.T) {
	t.Setenv("CERAA_MODEL", "ceraa-model")
	if got := Get("MODEL"); got != "ceraa-model" {
		t.Fatalf("Get = %q", got)
	}
	t.Setenv("CERAA_MODEL", "")
	if got := Get("MODEL"); got != "" {
		t.Fatalf("Get = %q, want empty when unset", got)
	}
}

// TestSetWritesCeraaPrefix pins that Set round-trips through Get.
func TestSetWritesCeraaPrefix(t *testing.T) {
	t.Setenv("CERAA_SETME", "")
	if err := Set("SETME", "value"); err != nil {
		t.Fatal(err)
	}
	if got := Get("SETME"); got != "value" {
		t.Fatalf("Get after Set = %q", got)
	}
}

// TestGetWithPrefersOrder pins the multi-name variant used for settings that
// also have a third-party name.
func TestGetWithPrefersOrder(t *testing.T) {
	t.Setenv("CERAA_TITLE_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	if got := GetWith("CERAA_TITLE_API_KEY", "GEMINI_API_KEY"); got != "" {
		t.Fatalf("GetWith = %q, want empty", got)
	}
	t.Setenv("GEMINI_API_KEY", "gemini")
	if got := GetWith("CERAA_TITLE_API_KEY", "GEMINI_API_KEY"); got != "gemini" {
		t.Fatalf("GetWith = %q, want the third-party fallback", got)
	}
	t.Setenv("CERAA_TITLE_API_KEY", "ceraa")
	if got := GetWith("CERAA_TITLE_API_KEY", "GEMINI_API_KEY"); got != "ceraa" {
		t.Fatalf("GetWith = %q, want the Ceraa value to win", got)
	}
}

func TestSanitizedDropsSecretsKeepsShell(t *testing.T) {
	t.Setenv("CERAA_API_KEY", "x")
	t.Setenv("TELEGRAM_BOT_TOKEN", "x")
	t.Setenv("OPENAI_API_KEY", "x")
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("CERAA_HOME", "/data/ceraa")
	t.Setenv("CERAA_SESSION_FILE", "/data/sessions")
	joined := strings.Join(Sanitized(), "\n")
	// Data locations survive: the CLI an agent shell invokes must resolve
	// the daemon's own config, store and socket, or its capability check
	// dials the wrong socket and own-session export is refused.
	for _, want := range []string{"CERAA_HOME=/data/ceraa", "CERAA_SESSION_FILE=/data/sessions"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("data location %s dropped from child env", want)
		}
	}
	for _, bad := range []string{"CERAA_API_KEY", "TELEGRAM_BOT_TOKEN", "OPENAI_API_KEY"} {
		if strings.Contains(joined, bad+"=") {
			t.Fatalf("secret %s leaked into child env", bad)
		}
	}
	if !strings.Contains(joined, "PATH=/usr/bin") {
		t.Fatal("PATH dropped")
	}
}
