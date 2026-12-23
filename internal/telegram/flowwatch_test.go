package telegram

import (
	"strings"
	"testing"
)

func TestSignInFailureTextIsOnePlainLine(t *testing.T) {
	cases := []struct{ message, want string }{
		{"device code expired at https://example.invalid/token", "link expired"},
		{"access_denied: user rejected the request", "was not approved"},
		{"could not save login: open /data/secrets.json: permission denied", "could not save it here"},
		{"could not reach the login server: dial tcp: no such host", "could not reach Codex"},
		{"provider exploded with code 418 and a stack trace", "did not work"},
	}
	for _, c := range cases {
		got := signInFailureText("Codex", c.message)
		if !strings.Contains(got, c.want) {
			t.Errorf("%q = %q, want %q", c.message, got, c.want)
		}
		for _, raw := range []string{"example.invalid", "/data/", "dial tcp", "418", "access_denied"} {
			if strings.Contains(got, raw) {
				t.Errorf("%q leaked raw %q in %q", c.message, raw, got)
			}
		}
	}
}
