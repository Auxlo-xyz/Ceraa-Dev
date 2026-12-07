package coordinator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
// Deduplication is per session: an item surfaced within the last
// memoryCooldownTurns user messages is dropped from the block, and a block
// with nothing new in it is silence. The set is kept in process memory and
// mirrored to a sidecar beside the session store, so a restart does not
// repeat what the last process already showed.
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
	statePath   string // where the cooldown set is mirrored; "" disables it
	dirty       bool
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
	if path := memorySeenPath(dir, q.CurrentSession); path != "" && path != m.statePath {
		m.statePath = path
		m.loadSeen()
	}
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
		m.persistSeen()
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
		m.persistSeen()
		return ""
	}

	for _, match := range keptNotes {
		m.seen[noteSeenKey(match.Note)] = m.turn
		m.dirty = true
	}
	// Only what the block shows goes on cooldown, plus repeats of a shown
	// topic: a memory dropped by the cap was never read, and hiding it for
	// ten turns would be silent censorship. Duplicates share a printed line,
	// so they cool down with it.
	shown := make(map[string]bool, len(keptMemories))
	shownTopics := make(map[string]bool, len(keptMemories))
	for _, match := range keptMemories {
		shown[memorySeenKey(match.Doc)] = true
		if match.Topic != "" {
			shownTopics[memoryTopicKey(match.Doc, match.Topic)] = true
		}
	}
	for _, match := range rankedMemories {
		key := memorySeenKey(match.Doc)
		dup := match.Topic != "" && shownTopics[memoryTopicKey(match.Doc, match.Topic)]
		if shown[key] || dup {
			m.seen[key] = m.turn
			m.dirty = true
		}
	}
	m.persistSeen()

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

// memoryTopicKey identifies the line a memory prints, so a duplicate can
// share its cooldown with the entry that was actually shown.
func memoryTopicKey(doc config.MemoryDoc, topic string) string {
	return doc.SessionID + "\x00" + topic
}

// memorySeenPath is the cooldown sidecar for a session, named by a hash so
// an id with separators cannot escape the store directory. Empty when there
// is no session to key on.
func memorySeenPath(dir, sessionID string) string {
	if dir == "" || sessionID == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(sessionID))
	return filepath.Join(dir, ".state", ".memory-seen-"+hex.EncodeToString(hash[:])+".json")
}

// loadSeen restores the remaining cooldown of each key as turns, so the
// countdown survives a restart even though turn numbers do not.
func (m *memoryMatcher) loadSeen() {
	if m.statePath == "" {
		return
	}
	data, err := os.ReadFile(m.statePath)
	if err != nil {
		// Pre-unification location beside the sessions: read it once and
		// let the next save mirror it under .state/.
		legacy := filepath.Join(filepath.Dir(filepath.Dir(m.statePath)), filepath.Base(m.statePath))
		data, err = os.ReadFile(legacy)
		if err != nil {
			return
		}
	}
	var remaining map[string]int
	if json.Unmarshal(data, &remaining) != nil {
		return
	}
	for key, left := range remaining {
		if left <= 0 || left > memoryCooldownTurns {
			continue
		}
		m.seen[key] = m.turn - (memoryCooldownTurns - left)
	}
}

// saveSeen mirrors the keys still cooling down. Best effort: losing it costs
// at most one repeated block.
// persistSeen mirrors the cooldown countdown on every turn, shown block
// or not. Persisting only on shown blocks froze the remaining count at
// its last shown value across restarts, so suppression could outlive
// the turns that should have aged it out.
func (m *memoryMatcher) persistSeen() {
	for key, last := range m.seen {
		if m.turn-last >= 2*memoryCooldownTurns {
			delete(m.seen, key)
		}
	}
	m.dirty = true
	m.saveSeen()
}

func (m *memoryMatcher) saveSeen() {
	if m.statePath == "" || !m.dirty {
		return
	}
	remaining := make(map[string]int, len(m.seen))
	for key, last := range m.seen {
		if left := memoryCooldownTurns - (m.turn - last); left > 0 {
			remaining[key] = left
		}
	}
	data, err := json.Marshal(remaining)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(m.statePath), 0o755)
	if os.WriteFile(m.statePath, data, 0o600) == nil {
		m.dirty = false
	}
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
