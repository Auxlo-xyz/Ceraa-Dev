package telegram

import (
	"path/filepath"

	"ceraa/internal/paths"
)

// agentNoteDirForTest is where agent notes queue, resolved the way the
// production code resolves it. Tests use it to count queued notes.
func agentNoteDirForTest() string {
	return filepath.Join(paths.DataDir(), "agent-notes")
}
