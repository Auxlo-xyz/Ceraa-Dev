package coordinator

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"ceraa/harness/compaction"
	"ceraa/internal/config"
)

// The related-memory block. Every incoming user message is scored against
// the compacted summaries and durable Markdown notes, and what matches rides
// above the message as a <related-memory> block: the count, one topic line
// per match, and the pointer to recall or read for full details.
//
// Deduplication is per session in process memory: an item surfaced within
// the last memoryCooldownTurns user messages is dropped from the block, and
// a block with nothing new in it is silence. Losing the set to a restart
// costs at most one repeat block, so it is not persisted.
const (
	memoryCooldownTurns = 10
	memoryNotePrefix    = "[system note]"
)

// memoryMatcher holds the per-session dedup state and builds the block. The
// match functions are seams so tests can pin the behavior without disk stores;
// production uses compaction.MatchMemories and config.MatchNotes.
type memoryMatcher struct {
	mu          sync.Mutex
	turn        int
	seen        map[string]int
	notesDir    string
	matchFn     func(dir string, q config.MemoryQuery) []config.MemoryMatch
	noteMatchFn func(dir string, q config.MemoryQuery) []config.NoteMatch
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

	var noteMatches []config.NoteMatch
	if m.noteMatchFn != nil {
		noteMatches = m.noteMatchFn(m.notesDir, q)
	} else if m.notesDir != "" {
		noteMatches = config.MatchNotes(m.notesDir, q)
	}

	if len(matches) == 0 && len(noteMatches) == 0 {
		return ""
	}

	keptNotes := make([]config.NoteMatch, 0, len(noteMatches))
	for _, match := range noteMatches {
		key := noteSeenKey(match.Note)
		if last, ok := m.seen[key]; ok && m.turn-last < memoryCooldownTurns {
			continue
		}
		keptNotes = append(keptNotes, match)
	}

	keptMemories := make([]config.MemoryMatch, 0, len(matches))
	for _, match := range matches {
		key := memorySeenKey(match.Doc)
		if last, ok := m.seen[key]; ok && m.turn-last < memoryCooldownTurns {
			continue
		}
		keptMemories = append(keptMemories, match)
	}

	// Two entries can carry the same topic line for one session, and a block
	// that prints the line twice reads as two facts. First wins; the ranking
	// already ordered them.
	rankedMemories := keptMemories
	keptMemories = dedupMemoryMatches(keptMemories)

	// Keep the combined block bounded when both notes and session archives fit.
	if len(keptNotes) > 0 && len(keptMemories) > 2 {
		keptMemories = keptMemories[:2]
	}

	if len(keptNotes) == 0 && len(keptMemories) == 0 {
		return ""
	}

	for _, match := range keptNotes {
		m.seen[noteSeenKey(match.Note)] = m.turn
	}
	for _, match := range rankedMemories {
		m.seen[memorySeenKey(match.Doc)] = m.turn
	}
	for key, last := range m.seen {
		if m.turn-last >= 2*memoryCooldownTurns {
			delete(m.seen, key)
		}
	}

	// The block's top memory is what a bare recall call opens, so the model
	// never re-types the session id or entry number from this text. A memory
	// without an entry suggests the session's list instead.
	if len(keptMemories) > 0 {
		top := keptMemories[0]
		compaction.NoteRecallSuggestion(top.Doc.SessionID, top.Doc.EntryIndex, top.Doc.HasEntry)
	}

	lines := make([]string, 0, len(keptNotes)+len(keptMemories))
	for _, match := range keptNotes {
		ref := match.Note.Path
		if ref == "" {
			ref = match.Note.Slug
		}
		line := "- note " + ref
		if !match.Note.UpdatedAt.IsZero() {
			line += " " + formatDate(match.Note.UpdatedAt)
		}
		if match.Topic != "" {
			line += ": " + match.Topic
		}
		lines = append(lines, line)
	}
	for _, match := range keptMemories {
		line := "- session:" + match.Doc.SessionID
		if match.Doc.HasEntry {
			line += fmt.Sprintf(" [entry %d]", match.Doc.EntryIndex)
		}
		if !match.Doc.At.IsZero() {
			line += " (" + formatDate(match.Doc.At) + ")"
		}
		if match.Topic != "" {
			line += ": " + match.Topic
		}
		lines = append(lines, line)
	}

	total := len(keptNotes) + len(keptMemories)
	var header string
	switch {
	case len(keptNotes) > 0 && len(keptMemories) > 0:
		header = fmt.Sprintf("%d memories match. use recall for sessions or read for notes:", total)
	case len(keptNotes) > 0:
		noun := "note matches"
		if total == 1 {
			noun = "note match"
		}
		header = fmt.Sprintf("%d %s. use read to see full details:", total, noun)
	default:
		noun := "memories match"
		if total == 1 {
			noun = "memory match"
		}
		header = fmt.Sprintf("%d %s. use recall to see full details:", total, noun)
	}

	return "<related-memory>\n" + header + "\n" + strings.Join(lines, "\n") + "\n</related-memory>"
}

// dedupMemoryMatches drops repeat (session, topic) lines, keeping the first
// of each pair the ranking put first. A memory with no topic line never
// collides and stays.
func dedupMemoryMatches(in []config.MemoryMatch) []config.MemoryMatch {
	out := make([]config.MemoryMatch, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, match := range in {
		if match.Topic != "" {
			key := match.Doc.SessionID + "\x00" + match.Topic
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, match)
	}
	return out
}

func memorySeenKey(doc config.MemoryDoc) string {
	if doc.HasEntry {
		return fmt.Sprintf("%s/%d/%d", doc.SessionID, doc.Seq, doc.EntryIndex)
	}
	return doc.SessionID + "/" + fmt.Sprint(doc.Seq)
}

func noteSeenKey(doc config.NoteDoc) string {
	if doc.Path != "" {
		return "note:" + doc.Path
	}
	return "note:" + doc.Slug
}

func formatDate(ts time.Time) string {
	return ts.Format("2006-01-02")
}
