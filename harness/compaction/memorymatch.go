package compaction

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/sessiondb"
)

// The memory matcher's corpus loader. MatchMemories scores a query against
// every archived entry: the fold's memory text at the higher field weight,
// and a compact extract of the discarded chat (user turns, tool names,
// commands, paths) at a lower one, since the nouns a short follow-up names
// often live in what was thrown away. The built index is cached per
// sessions dir and invalidated on the archive documents' mtimes, so a
// steady conversation pays only the query, sub-millisecond work, with a
// rebuild, tens of milliseconds over a few megabytes of memories, only
// when an archive actually changed.

type memoryCacheEntry struct {
	stamps map[string]time.Time
	index  *config.MemoryIndex
}

var (
	memoryCacheMu sync.Mutex
	memoryCache   = map[string]memoryCacheEntry{}
)

// memoryStamps reads the archive documents' mtimes, the cheap invalidation
// signal. A document that fails to report reads as zero, so its first real
// write always looks like a change.
func memoryStamps(dir string) (map[string]time.Time, []string) {
	ids, err := sessiondb.DocList("archive", dir)
	if err != nil || len(ids) == 0 {
		return nil, nil
	}
	base := sessiondb.DocName("archive", dir)
	stamps := make(map[string]time.Time, len(ids))
	for _, id := range ids {
		mt, err := sessiondb.DocMtime(base + "/" + id)
		if err != nil {
			mt = time.Time{}
		}
		stamps[id] = mt
	}
	return stamps, ids
}

// MatchMemories scores the query against every archived memory. Nil when
// the session store keeps no archives (docs disabled, nothing compacted).
func MatchMemories(dir string, q config.MemoryQuery) []config.MemoryMatch {
	stamps, ids := memoryStamps(dir)
	if stamps == nil {
		return nil
	}
	memoryCacheMu.Lock()
	cached, ok := memoryCache[dir]
	memoryCacheMu.Unlock()
	if ok && sameMemoryStamps(cached.stamps, stamps) {
		if cached.index == nil {
			return nil
		}
		return cached.index.Match(q)
	}

	// Rebuild outside the lock: two concurrent rebuilds are harmless, and
	// the readers behind them wait one extra query rather than each other.
	var docs []config.MemoryDoc
	for _, id := range ids {
		af, ok, err := ReadArchive(dir, id)
		if err != nil || !ok {
			continue
		}
		for _, entry := range af.Entries {
			memory := strings.TrimSpace(stripMemoryBoilerplate(entry.Memory))
			if memory == "" {
				continue
			}
			docs = append(docs, config.MemoryDoc{
				SessionID: id,
				Seq:       entry.Seq,
				At:        entry.At,
				Memory:    memory,
				Discarded: discardedExtract(entry.Discarded),
			})
		}
	}
	var index *config.MemoryIndex
	if len(docs) > 0 {
		index = config.BuildMemoryIndex(docs)
	}
	memoryCacheMu.Lock()
	memoryCache[dir] = memoryCacheEntry{stamps: stamps, index: index}
	memoryCacheMu.Unlock()
	if index == nil {
		return nil
	}
	return index.Match(q)
}

func sameMemoryStamps(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for id, at := range a {
		if ob, ok := b[id]; !ok || !ob.Equal(at) {
			return false
		}
	}
	return true
}

// memoryBoilerplatePrefixes are the compaction prompt's own instruction
// lines, which occasionally leak into a stored memory. Indexed as-is they
// pollute the term statistics with prompt text rather than content, so
// they are dropped before a memory enters the index.
var memoryBoilerplatePrefixes = []string{
	"record what you need to remember",
	"current task: write this memory",
	"reply with the memory and nothing else",
}

// stripMemoryBoilerplate drops those prompt lines from a stored memory.
func stripMemoryBoilerplate(memory string) string {
	if memory == "" {
		return memory
	}
	lines := strings.Split(memory, "\n")
	kept := make([]string, 0, len(lines))
	dropped := false
	for _, line := range lines {
		low := strings.ToLower(strings.TrimSpace(line))
		match := false
		for _, prefix := range memoryBoilerplatePrefixes {
			if strings.HasPrefix(low, prefix) {
				match = true
				break
			}
		}
		if match {
			dropped = true
			continue
		}
		kept = append(kept, line)
	}
	if !dropped {
		return memory
	}
	return strings.Join(kept, "\n")
}

// The discarded extract's caps: a long single turn or value still
// contributes, but nothing dominates the field.
const (
	discardedTurnMax    = 240
	discardedValueMax   = 160
	discardedExtractMax = 4096
)

// discardedArgKeys are the tool arguments that name what was acted on.
var discardedArgKeys = map[string]bool{
	"command": true, "cmd": true, "dir": true, "file": true,
	"path": true, "pattern": true, "query": true, "url": true,
}

// discardedExtract condenses the chat a fold dropped away into the text the
// matcher indexes: the user's turns plus the nouns of what was done (tool
// names, commands, paths), stripped of assistant prose, tool chatter and
// harness notes. It is a recall aid at the lower field weight, not a
// transcript.
func discardedExtract(msgs []sessionstore.Message) string {
	var b strings.Builder
	add := func(text string, max int) {
		if b.Len() >= discardedExtractMax {
			return
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" {
			return
		}
		if runes := []rune(text); len(runes) > max {
			text = string(runes[:max])
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	for _, msg := range msgs {
		if b.Len() >= discardedExtractMax {
			break
		}
		switch {
		case msg.Role == llm.RoleUser:
			text := strings.TrimSpace(msg.Content)
			if strings.HasPrefix(text, "[system note]") {
				continue
			}
			add(text, discardedTurnMax)
		case msg.Role == llm.RoleAssistant:
			for _, call := range msg.ToolCalls {
				if b.Len() >= discardedExtractMax {
					break
				}
				add(call.Name, discardedValueMax)
				args := map[string]any{}
				if err := json.Unmarshal([]byte(call.Args), &args); err == nil {
					for key, raw := range args {
						if !discardedArgKeys[key] {
							continue
						}
						if text, ok := raw.(string); ok {
							add(text, discardedValueMax)
						}
					}
				}
			}
		case msg.Role == llm.RoleTool:
			add(msg.ToolName, discardedValueMax)
		}
	}
	return b.String()
}
