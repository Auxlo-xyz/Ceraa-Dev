package sessiondb

// migrate.go pulls the leftover runtime JSON stores into faze in one pass at
// daemon start. Each store also self-imports on first use through DocLoad,
// so this only clears the files nothing has touched yet and keeps the
// sessions directory free of JSON state the moment the bot boots.

import (
	"os"
	"path/filepath"
	"strings"
)

// MigrateDocs imports the legacy JSON documents beside the sessions and under
// the data dir: the Telegram dedup journal, per-session goal and
// compaction-archive sidecars, the compiled instruction cache, the browser
// session and the evaluation store. The identity each store derives its key
// from is matched exactly, so this writes to the same documents the stores
// read. Best effort: a file it cannot read is left for the store's own
// lazy import.
func MigrateDocs(sessionsDir, dataDir, evalPath string) {
	if docsDisabled.Load() || sessionsDir == "" {
		return
	}
	inbox := filepath.Join(sessionsDir, "inbox.json")
	_, _, _ = DocLoad(DocName("telegram/inbox", inbox), inbox)
	if entries, err := os.ReadDir(sessionsDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			switch {
			case strings.HasSuffix(name, ".goal.json"):
				id := strings.TrimSuffix(name, ".goal.json")
				_, _, _ = DocLoad(DocName("goal", sessionsDir)+"/"+id, filepath.Join(sessionsDir, name))
			case strings.HasSuffix(name, ".memory.json"), strings.HasSuffix(name, ".compacted.json"):
				// The memory sidecar was renamed from .compacted.json: import it
				// under the memory document name either way, and rename the file
				// so the directory converges on one spelling.
				id := strings.TrimSuffix(strings.TrimSuffix(name, ".memory.json"), ".compacted.json")
				if name != id+".memory.json" {
					if rerr := os.Rename(filepath.Join(sessionsDir, name), filepath.Join(sessionsDir, id+".memory.json")); rerr == nil {
						name = id + ".memory.json"
					}
				}
				_, _, _ = DocLoad(DocName("memory", sessionsDir)+"/"+id, filepath.Join(sessionsDir, name))
			}
		}
	}
	instrDir := filepath.Join(dataDir, "instructions")
	if entries, err := os.ReadDir(instrDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".json") {
				continue
			}
			_, _, _ = DocLoad("instructions/"+strings.TrimSuffix(name, ".json"), filepath.Join(instrDir, name))
		}
	}
	oastDir := filepath.Join(dataDir, "oast")
	_, _, _ = DocLoad(DocName("oast", oastDir), filepath.Join(oastDir, "session.json"))
	if evalPath != "" {
		_, _, _ = DocLoad(DocName("evaluations", evalPath), evalPath)
	}
}
