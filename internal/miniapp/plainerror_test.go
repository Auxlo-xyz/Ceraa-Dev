package miniapp

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestPlainErrorTextKeepsPlainFieldErrors(t *testing.T) {
	got := plainErrorText(errors.New("timezone must be a name like Africa/Lagos, Europe/London, or Asia/Tokyo"), http.StatusBadRequest)
	if !strings.HasPrefix(got, "Timezone must be") || !strings.HasSuffix(got, ".") {
		t.Fatalf("plain field error = %q", got)
	}
}

func TestPlainErrorTextHidesRawStoreAndConfigErrors(t *testing.T) {
	for _, raw := range []string{
		"open secret store: /data/secrets.json: permission denied",
		"load config: decode config.json: unexpected EOF",
		"session store unavailable: dial tcp 127.0.0.1:1: connection refused",
		"unknown setting \"x\"",
		"boom",
	} {
		got := plainErrorText(errors.New(raw), http.StatusInternalServerError)
		if strings.Contains(got, raw) || strings.Contains(got, "/data/") || strings.Contains(got, "dial tcp") {
			t.Errorf("raw %q leaked as %q", raw, got)
		}
		if !strings.Contains(got, "nothing changed") {
			t.Errorf("fallback for %q = %q, want what did not happen", raw, got)
		}
	}
}

func TestPlainErrorTextStatusFallbacks(t *testing.T) {
	cases := map[int]string{
		http.StatusUnauthorized:       "locked",
		http.StatusNotFound:           "could not find",
		http.StatusConflict:           "changed while you were looking",
		http.StatusServiceUnavailable: "not available here",
	}
	for status, want := range cases {
		if got := plainErrorText(errors.New("store: raw"), status); !strings.Contains(got, want) {
			t.Errorf("status %d = %q, want %q", status, got, want)
		}
	}
}
