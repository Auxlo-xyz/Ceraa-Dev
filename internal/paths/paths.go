// Package paths resolves Ceraa's on-disk locations.
//
// The layout is fixed: $HOME/.config/ceraa for config, the encrypted credential
// store, sessions, memory, and the log; $HOME/ceraa/workspace as the
// default workspace root. CERAA_HOME overrides the data directory.
//
// XDG_CONFIG_HOME is never consulted: it is routinely set to unrelated
// directories, so honouring it would silently relocate a live install's
// data. The data directory is the whole truth.
package paths

import (
	"ceraa/internal/envs"
	"os"
	"path/filepath"
	"strings"
)

// AppName is the product name, used in user-facing text.
const AppName = "Ceraa"

// DirName is the on-disk directory name. It is lowercase by convention, so it is
// kept separate from AppName: joining AppName would create ".config/Ceraa".
const DirName = "ceraa"

// DataDir returns the directory holding config, secrets, sessions, and logs.
// CERAA_HOME, when set, is the data directory itself (the final directory),
// not a home root to join .config/ceraa onto.
func DataDir() string {
	if override := envs.Raw("CERAA_HOME"); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".config", DirName)
}

// SessionDir returns the session store root: CERAA_SESSION_FILE when set,
// else <data dir>/sessions. This is the one resolver every consumer
// shares (config default, session database, dev tools), so the store has
// exactly one home.
func SessionDir() string {
	if dir := strings.TrimSpace(envs.Raw("CERAA_SESSION_FILE")); dir != "" {
		return dir
	}
	return filepath.Join(DataDir(), "sessions")
}

// SecretKeyPath is the encryption key beside the database it protects,
// inside the one session root.
func SecretKeyPath() string {
	return filepath.Join(SessionDir(), "secret.key")
}

// SnapshotDir is where file-edit undo snapshots live: ephemeral-adjacent
// state under the session root's .state prefix.
func SnapshotDir(sessionDir string) string {
	return filepath.Join(sessionDir, ".state", "snapshots")
}

// SocketName is the daemon's local socket file name under the session dir.
const SocketName = "session.sock"

// SocketPath returns the daemon's session socket, beside the database it
// serves, so the socket and the store share one root.
func SocketPath() string { return filepath.Join(SessionDir(), SocketName) }

// DefaultWorkspaceRoot returns the fallback workspace root, derived from the
// installed binary's parent directory when it is unambiguous.
func DefaultWorkspaceRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "workspace"
	}
	return filepath.Join(home, DirName, "workspace")
}

// FilesDir is where Telegram uploads land: photos, documents, voice notes.
//
// It used to be /tmp/ceraa-uploads, and /tmp is wiped on reboot, so saved
// documents silently vanished along with every extraction done from them. It
// then moved to <repo>/files, which put user uploads inside the source tree
// the bot is forbidden to write to. Production pins CERAA_FILES_DIR to
// /workspace/ceraa/files, which is data, not source, and the override is what
// tests use to stay hermetic. The exe-anchored fallback below is for shell
// and dev use only, and must never become the live bot's location again.
func FilesDir() string {
	if override := envs.Raw("CERAA_FILES_DIR"); override != "" {
		return override
	}
	if exe, err := os.Executable(); err == nil {
		if dir := filepath.Dir(exe); filepath.Base(dir) == "bin" {
			return filepath.Join(filepath.Dir(dir), "files")
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	return filepath.Join(cwd, "files")
}

// ConfigFile is the one place config.json is read from and written to.
//
// There is exactly one, and it is anchored to the data directory rather than to
// the environment or the working directory. The previous candidate list ended in
// "./ceraa.json", so the same binary read a different file depending on where it
// was launched from: the bot runs with its working directory pinned to the repo
// and a shell run read whatever sat next to it. Nothing warned, because reading a
// file that does not exist is not an error.
func ConfigFile() string { return filepath.Join(DataDir(), "config.json") }
