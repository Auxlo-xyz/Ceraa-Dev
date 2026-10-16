package whatsapp

import (
	"path/filepath"
	"strconv"
	"strings"

	"ceraa/internal/envs"
	"ceraa/internal/paths"
)

// Config carries the Ceraa chat settings. Every value comes from the
// environment; there is no config file section for this package.
type Config struct {
	// Enabled gates Connect. False by default so a stray install never
	// dials out on its own.
	Enabled bool
	// DBFile overrides the session database path. Empty means the default
	// under the Ceraa data dir.
	DBFile string
	// AllowJIDs is the owner allow-list. See Allowed for the empty case.
	AllowJIDs []string
}

// LoadConfig reads the CERAA_WHATSAPP_* variables.
func LoadConfig() Config {
	enabled := false
	if raw := strings.TrimSpace(envs.Get("WHATSAPP_ENABLED")); raw != "" {
		if ok, err := strconv.ParseBool(raw); err == nil {
			enabled = ok
		}
	}
	return Config{
		Enabled:   enabled,
		DBFile:    strings.TrimSpace(envs.Get("WHATSAPP_DB_FILE")),
		AllowJIDs: parseAllowList(envs.Get("WHATSAPP_ALLOW_JIDS")),
	}
}

// DBPath resolves the session database file. The env override wins;
// otherwise it is whatsapp.db inside the Ceraa data dir. A relative
// override resolves against the data dir, not the working directory.
func (c Config) DBPath() string {
	if c.DBFile == "" {
		return filepath.Join(paths.DataDir(), "whatsapp.db")
	}
	if filepath.IsAbs(c.DBFile) {
		return c.DBFile
	}
	return filepath.Join(paths.DataDir(), c.DBFile)
}

// Allowed reports whether senderJID may use the bridge. An empty
// allow-list means owner-only mode: only the paired device owner
// (selfJID) passes and every other sender is rejected. The transport
// itself does not filter; the bridge layer calls this per message.
func (c Config) Allowed(senderJID, selfJID string) bool {
	if len(c.AllowJIDs) == 0 {
		return normalizeJID(senderJID) == normalizeJID(selfJID)
	}
	want := normalizeJID(senderJID)
	for _, entry := range c.AllowJIDs {
		if normalizeJID(entry) == want {
			return true
		}
	}
	return false
}

// parseAllowList splits the comma-separated env value, dropping blanks.
func parseAllowList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// normalizeJID folds a JID to user@server so a device suffix never
// decides an allow-list comparison.
func normalizeJID(raw string) string {
	raw = strings.TrimSpace(raw)
	if at := strings.LastIndex(raw, "@"); at >= 0 {
		user := raw[:at]
		if dot := strings.Index(user, "."); dot >= 0 {
			user = user[:dot]
		}
		return user + raw[at:]
	}
	return raw
}
