// Package envs reads Ceraa settings from the environment.
//
// One prefix, no compatibility shim: CERAA_ is the only supported name. The
// lookup is not cached, so changing a variable takes effect without a restart,
// and a per-call read costs nothing next to the network call it configures.
package envs

import (
	"os"
	"strings"
)

// Prefix is the variable prefix for every Ceraa setting.
const Prefix = "CERAA_"

// Get returns the value of a Ceraa setting by its suffix, e.g. Get("API_KEY")
// reads CERAA_API_KEY.
func Get(name string) string {
	return os.Getenv(Prefix + name)
}

// GetWith returns the value of the first non-empty variable among the supplied
// full names, in order. Used for settings that also have a third-party name,
// such as GEMINI_API_KEY.
func GetWith(names ...string) string {
	for _, name := range names {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return ""
}

// Set writes a Ceraa setting.
func Set(name, value string) error {
	return os.Setenv(Prefix+name, value)
}

// Sanitized returns an allowlisted child environment: PATH, HOME, locale,
// terminal and toolchain path variables survive; provider keys, bot tokens,
// bridge credentials and every other secret-shaped variable are dropped, so
// a shell command cannot read the daemon's credentials out of its own env.
// Explicit per-command injection (run_command_with_secret) is appended by
// the caller after this and is unaffected. The go build cache is pointed
// at container-local scratch. The bot itself may run
// under GODEBUG=gctrace=1 for memory diagnostics; a child shell that inherits
// it makes every Go binary it launches print gc traces into tool output,
// which once buried real payloads under ten truncated 8 kb results in a row.
// One diagnostic var in the parent is not worth that in children.
//
// GOCACHE gets pinned to /tmp/gocache because the bot rebuilds itself in
// place, and go's default cache lives under $HOME: on a deployment whose
// home IS a small persistent volume (the Railway box, HOME=/ceraa-data) the
// default put a 175 MB go-build cache on that volume, which filled it to
// 100% twice in one day (2026-12-04). /tmp dies with the container instead,
// and an explicit GOCACHE in the environment still wins.
var childEnvAllow = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"LANG": true, "TERM": true, "TZ": true, "TMPDIR": true, "PWD": true,
	"HOSTNAME": true, "EDITOR": true, "VISUAL": true, "PAGER": true,
	"GOPATH": true, "GOROOT": true, "GOCACHE": true, "GOMODCACHE": true,
	"CARGO_HOME": true, "RUSTUP_HOME": true, "JAVA_HOME": true,
	"NODE_PATH": true, "VIRTUAL_ENV": true, "CONDA_PREFIX": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"CERAA_WORKSPACE_ROOT": true, "CERAA_FILES_DIR": true,
	"CERAA_ALLOWED_ROOTS": true,
	// Data locations, not secrets: without these the CLI an agent shell
	// invokes resolves a different data dir, dials a socket that is not
	// the daemon's, and its capability check fails for its own session.
	"CERAA_HOME": true, "CERAA_SESSION_FILE": true,
}

func Sanitized() []string {
	var kept []string
	hasGoCache := false
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !childEnvAllow[name] && !strings.HasPrefix(name, "LC_") && !strings.HasPrefix(name, "XDG_") {
			continue
		}
		if name == "GOCACHE" {
			hasGoCache = true
		}
		kept = append(kept, kv)
	}
	if !hasGoCache {
		kept = append(kept, "GOCACHE=/tmp/gocache")
	}
	return kept
}
