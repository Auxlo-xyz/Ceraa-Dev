package coordinator

import (
	"fmt"
	"strings"
	"sync"

	"ceraa/harness/compaction"
	"ceraa/internal/config"
)

// The related-memory block. Every incoming user message is scored against
// the compacted summaries, and what matches rides above the message as a
// <related-memory> note: the count, one topic line per memory, and the
// pointer to recall for the details. The matcher is deterministic lexical
// scoring over a cached index, so the check adds no latency worth noticing.
//
// Deduplication is per session in process memory: a memory surfaced within
// the last memoryCooldownTurns user messages is dropped from the block, and
// a block with nothing new in it is silence. Losing the set to a restart
// costs at most one repeat block, so it is not persisted.

const (
	memoryCooldownTurns = 10
	memoryNotePrefix    = "[system note]"
)

// memoryMatcher holds the per-session dedup state and builds the block. The
// match function is a seam so tests can pin the behavior without a faze
// store; production uses compaction.MatchMemories.
type memoryMatcher struct {
	mu      sync.Mutex
	turn    int
	seen    map[string]int
	matchFn func(dir string, q config.MemoryQuery) []config.MemoryMatch
}

func newMemoryMatcher() *memoryMatcher {
	return &memoryMatcher{seen: map[string]int{}}
}

// blockFor scores the query and returns the related-memory block to ride
// above the message, or "" when nothing new fits. The turn counter advances
// on every call, matched or not, so the cooldown measures real messages.
func (m *memoryMatcher) blockFor(dir string, q config.MemoryQuery) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn++
	if m.matchFn == nil {
		m.matchFn = compaction.MatchMemories
	}
	matches := m.matchFn(dir, q)
	if len(matches) == 0 {
		return ""
	}
	kept := make([]config.MemoryMatch, 0, len(matches))
	for _, match := range matches {
		key := match.Doc.SessionID + "/" + fmt.Sprint(match.Doc.Seq)
		if match.Doc.HasEntry {
			key = fmt.Sprintf("%s/%d/%d", match.Doc.SessionID, match.Doc.Seq, match.Doc.EntryIndex)
		}
		if last, ok := m.seen[key]; ok && m.turn-last < memoryCooldownTurns {
			continue
		}
		m.seen[key] = m.turn
		kept = append(kept, match)
	}
	if len(kept) == 0 {
		return ""
	}
	for key, last := range m.seen {
		if m.turn-last >= 2*memoryCooldownTurns {
			delete(m.seen, key)
		}
	}
	lines := make([]string, 0, len(kept))
	for _, match := range kept {
		line := "- " + match.Doc.SessionID
		if !match.Doc.At.IsZero() {
			line += " " + match.Doc.At.Format("2006-01-02")
		}
		if match.Topic != "" {
			line += ": " + match.Topic
		}
		if match.Doc.HasEntry {
			line += fmt.Sprintf(" (entry %d)", match.Doc.EntryIndex)
		}
		lines = append(lines, line)
	}
	noun := "memories match"
	if len(kept) == 1 {
		noun = "memory match"
	}
	return "<related-memory>\n" +
		fmt.Sprintf("%d %s. use recall to see full details:", len(kept), noun) + "\n" +
		strings.Join(lines, "\n") + "\n</related-memory>"
}
