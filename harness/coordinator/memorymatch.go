package coordinator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/compaction"
	"ceraa/internal/config"
	"ceraa/internal/contextpack"
	"ceraa/internal/memrie"
)

// The related-memory block. Every incoming user message is scored against
// the compacted summaries and durable Markdown notes, and what matches rides
// above the message as a <related-memory> block: background in plain
// sentences, with any handle the model may need (a note path, a
// session id) after the content it belongs to.
//
// Deduplication is per session: an item surfaced within the last
// memoryCooldownTurns user messages is dropped from the block, and a block
// with nothing new in it is silence. The set is kept in process memory and
// mirrored to a sidecar beside the session store, so a restart does not
// repeat what the last process already showed.
const (
	memoryCooldownTurns = 10
	memoryNotePrefix    = "[system note]"
	// relatedMemoryBudgetChars is the hard aggregate cap on the whole
	// block: claims, notes, and memories compete for it, lowest ranked
	// lines drop first. Less context, more work is enforced here, in
	// the open, not by hoping each source stays small.
	relatedMemoryBudgetChars = 1800
)

// memoryMatcher holds the per-session dedup state and builds the block. The
// match functions are seams so tests can pin the behavior without disk stores;
// production uses compaction.MatchMemories and config.MatchNotes.
type memoryMatcher struct {
	mu           sync.Mutex
	turn         int
	epoch        int // the compaction generation the seen set belongs to
	seen         map[string]int
	statePath    string // where the seen set is mirrored; "" disables it
	dirty        bool
	notesDir     string
	matchFn      func(dir string, q config.MemoryQuery) []config.MemoryMatch
	noteMatchFn  func(dir string, q config.MemoryQuery) []config.NoteMatch
	claimMatchFn func(path string, q config.MemoryQuery) []config.ClaimMatch
	claimsFile   string
	// packsDir is the context-pack directory matched beside memory.
	// Empty disables pack loading (tests, minimal surfaces).
	packsDir    string
	packMatchFn func(query, runScope string, capChars int) contextpack.MatchResult
	// suppressSessions names sessions the <recent-sessions> block is
	// excerpting on this turn. Their memories stay out of the
	// related-memory block for that one turn: the model already has
	// their headline, and printing both is paying twice for one fact.
	// Set by the runner before blockFor, cleared after.
	suppressSessions map[string]bool
	// budgets sizes the block for the model tier. Zero value reads
	// as standard so existing callers keep current behaviour.
	budgets config.TierBudgets
}

func newMemoryMatcher() *memoryMatcher {
	return &memoryMatcher{seen: map[string]int{}}
}

// blockFor scores the query and returns the related-memory block to ride
// above the message, or "" when nothing new fits. The turn counter advances
// on every call, matched or not, so the cooldown measures real messages.
func (m *memoryMatcher) blockFor(dir string, q config.MemoryQuery) string {
	block, _ := m.blockForWithMeta(dir, q)
	return block
}

// blockForWithMeta is blockFor plus the claim metadata the Memrie
// shadow classifier needs. The metadata rides out of band: the block
// itself no longer carries claim ids or types for the classifier to
// parse back out of model-facing text.
func (m *memoryMatcher) blockForWithMeta(dir string, q config.MemoryQuery) (string, []memrie.HitMeta) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn++
	if path := memorySeenPath(dir, q.CurrentSession); path != "" && path != m.statePath {
		m.statePath = path
		m.loadSeen()
	}
	if epoch := compaction.MemoryEpoch(dir, q.CurrentSession); epoch != m.epoch {
		// A compaction since the last block: what was shown before it rode in
		// messages that are now folded away, so suppression starts over. This
		// is what ties the dedup to the compaction span rather than to the
		// session, which can run for days.
		m.epoch = epoch
		m.seen = map[string]int{}
		m.dirty = true
	}
	if m.matchFn == nil {
		m.matchFn = compaction.MatchMemories
	}
	// The ledger rides the query so the weight lands inside Match, before its
	// sort and cap: a demoted entry must lose its slot, not just its order.
	q.Usage = compaction.LoadUsage(dir)
	budgets := m.budgets
	if budgets.RelatedChars <= 0 {
		budgets = config.BudgetsForTier(config.TierStandard)
	}
	memQ := q
	memQ.MaxMatches = budgets.MaxMemories
	matches := m.matchFn(dir, memQ)

	var noteMatches []config.NoteMatch
	if m.noteMatchFn != nil {
		noteQ := q
		noteQ.MaxMatches = budgets.MaxNotes
		noteMatches = m.noteMatchFn(m.notesDir, noteQ)
	} else if m.notesDir != "" {
		noteQ := q
		noteQ.MaxMatches = budgets.MaxNotes
		noteMatches = config.MatchNotes(m.notesDir, noteQ)
	}

	var claimMatches []config.ClaimMatch
	if m.claimMatchFn != nil {
		claimQ := q
		claimQ.MaxMatches = budgets.MaxClaims
		claimMatches = m.claimMatchFn(m.claimsFile, claimQ)
	} else if m.claimsFile != "" {
		claimQ := q
		claimQ.MaxMatches = budgets.MaxClaims
		claimMatches = config.MatchClaims(m.claimsFile, claimQ)
	}

	if len(matches) == 0 && len(noteMatches) == 0 && len(claimMatches) == 0 {
		m.persistSeen()
		return "", nil
	}

	// Suppression lasts one compaction epoch, not a fixed number of turns: a
	// session can run for days, and aging a key back in after ten turns would
	// re-show it over and over. A compaction folds the block away with its
	// messages, which is exactly when re-showing it is useful again.
	keptNotes := make([]config.NoteMatch, 0, len(noteMatches))
	for _, match := range noteMatches {
		if _, ok := m.seen[noteSeenKey(match.Note)]; ok {
			continue
		}
		keptNotes = append(keptNotes, match)
	}

	keptClaims := make([]config.ClaimMatch, 0, len(claimMatches))
	for _, match := range claimMatches {
		if _, ok := m.seen[claimSeenKey(match)]; ok {
			continue
		}
		keptClaims = append(keptClaims, match)
	}

	keptMemories := make([]config.MemoryMatch, 0, len(matches))
	for _, match := range matches {
		if m.suppressSessions[match.Doc.SessionID] {
			continue
		}
		key := memorySeenKey(match.Doc)
		if _, ok := m.seen[key]; ok {
			continue
		}
		keptMemories = append(keptMemories, match)
	}

	// Two entries can carry the same topic line for one session, and a block
	// that prints the line twice reads as two facts. First wins; the ranking
	// already ordered them.
	rankedMemories := keptMemories
	keptMemories = dedupMemoryMatches(keptMemories)

	if len(keptClaims) > budgets.MaxClaims {
		keptClaims = keptClaims[:budgets.MaxClaims]
	}
	if len(keptNotes) > budgets.MaxNotes {
		keptNotes = keptNotes[:budgets.MaxNotes]
	}
	if len(keptMemories) > budgets.MaxMemories {
		keptMemories = keptMemories[:budgets.MaxMemories]
	}

	// Keep the combined block bounded when several sources fit: claims
	// are the densest facts, so memories yield slots first.
	if (len(keptNotes) > 0 || len(keptClaims) > 0) && len(keptMemories) > 2 {
		keptMemories = keptMemories[:2]
	}
	if len(keptClaims) > 0 && len(keptMemories) > 1 && len(keptNotes) > 0 {
		keptMemories = keptMemories[:1]
	}

	if len(keptNotes) == 0 && len(keptMemories) == 0 && len(keptClaims) == 0 {
		m.persistSeen()
		return "", nil
	}

	for _, match := range keptNotes {
		m.seen[noteSeenKey(match.Note)] = m.turn
		m.dirty = true
	}
	for _, match := range keptClaims {
		m.seen[claimSeenKey(match)] = m.turn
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

	// What the block showed is what the ledger counts: a later open can only
	// credit a key that was actually injected.
	shownKeys := make([]string, 0, len(keptNotes)+len(keptMemories)+len(keptClaims))
	for _, match := range keptClaims {
		shownKeys = append(shownKeys, config.ClaimUsageKey(match.Claim))
	}
	for _, match := range keptNotes {
		shownKeys = append(shownKeys, noteSeenKey(match.Note))
	}
	for _, match := range keptMemories {
		shownKeys = append(shownKeys, memorySeenKey(match.Doc))
	}
	compaction.RecordMemoryInjected(dir, shownKeys, m.turn)

	// The block's top memory is what a bare recall call opens, so the model
	// never re-types the session id or entry number from this text. A memory
	// without an entry suggests the session's list instead.
	if len(keptMemories) > 0 {
		top := keptMemories[0]
		// Keyed by the session this block rides in, so a bare recall
		// there opens this match and a bare recall anywhere else cannot.
		compaction.NoteRecallSuggestion(q.CurrentSession, top.Doc.SessionID, top.Doc.EntryIndex, top.Doc.HasEntry)
	}

	// Plain sentences, content first. No claim ids, types, matched
	// terms, or count: those made personal knowledge read as rows.
	// A note path or session id rides after its content, because
	// the model may still need the handle to read or recall more.
	type relatedLine struct {
		text string
		meta *memrie.HitMeta
	}
	lines := make([]relatedLine, 0, len(keptNotes)+len(keptMemories)+len(keptClaims))
	for _, match := range keptClaims {
		line := "- " + config.PlainSentence(match.Claim.Text)
		status := "active"
		if match.Undetermined {
			// Certain-answer discipline at the surface: conflicting
			// equal-trust versions are shown as not settled, with
			// every version, never as one settled fact.
			line = "- " + config.UnsettledSentence(match.Claim.Text, match.Claim.Conflicts)
			status = "undetermined"
		}
		meta := memrie.HitMeta{ID: match.Claim.ID, Kind: string(match.Claim.Type), Status: status}
		lines = append(lines, relatedLine{text: line, meta: &meta})
	}
	for _, match := range keptNotes {
		ref := match.Note.Path
		if ref == "" {
			ref = match.Note.Slug
		}
		handle := "from a saved note: " + ref
		if !match.Note.UpdatedAt.IsZero() {
			handle = "from a note dated " + formatDate(match.Note.UpdatedAt) + ": " + ref
		}
		line := "- A saved note may help here (" + handle + ")."
		if match.Topic != "" {
			line = "- " + config.PlainSentence(match.Topic) + " (" + strings.ToUpper(handle[:1]) + handle[1:] + ".)"
		}
		lines = append(lines, relatedLine{text: line})
	}
	for i, match := range keptMemories {
		handle := "session " + match.Doc.SessionID
		if match.Doc.HasEntry {
			handle += ", entry " + strconv.Itoa(match.Doc.EntryIndex)
		}
		when := ""
		if !match.Doc.At.IsZero() {
			when = " on " + formatDate(match.Doc.At)
		}
		line := "- An earlier conversation" + when + " may help here (from " + handle + ")."
		if match.Topic != "" {
			line = "- " + config.PlainSentence(match.Topic) + " (From an earlier conversation" + when + "; " + handle + ".)"
		}
		lines = append(lines, relatedLine{text: line})
		// The top match carries its excerpt: the one entry the block is
		// pointing at anyway, shown inline so judging it costs no round trip.
		if i == 0 && match.Snippet != "" {
			lines = append(lines, relatedLine{text: "  > " + match.Snippet})
		}
	}

	// Aggregate budget: drop lowest ranked lines (the tail) until the
	// block fits. Claims and notes rank ahead of memories in line order,
	// so memory lines and the top snippet yield first.
	joined := func() string {
		texts := make([]string, len(lines))
		for i, line := range lines {
			texts[i] = line.text
		}
		return strings.Join(texts, "\n")
	}
	for len(lines) > 1 && len(config.RelatedMemoryHeader)+len(joined()) > budgets.RelatedChars {
		lines = lines[:len(lines)-1]
	}
	var meta []memrie.HitMeta
	for _, line := range lines {
		if line.meta != nil {
			meta = append(meta, *line.meta)
		}
	}
	return "<related-memory>\n" + config.RelatedMemoryHeader + "\n" + joined() + "\n</related-memory>", meta
}

// claimSeenKey keys cooldown on the claim plus its conflict set, so a
// claim shown settled re-shows once when it becomes undetermined.
func claimSeenKey(match config.ClaimMatch) string {
	key := config.ClaimUsageKey(match.Claim)
	if match.Undetermined {
		key += ":undetermined:" + strings.Join(match.Claim.Conflicts, ",")
	}
	return key
}

// contextPackBudgetChars caps matched business context per turn,
// beside the related-memory budget. Sections load only on match;
// nothing here is standing context.
const contextPackBudgetChars = contextpack.DefaultMatchCap

// packBlockFor returns the matched context-pack block for this turn,
// or "". Dedup shares the related-memory epoch set: a section shown
// this epoch stays out until compaction folds it away.
func (m *memoryMatcher) packBlockFor(q config.MemoryQuery) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	matchFn := m.packMatchFn
	if matchFn == nil {
		if m.packsDir == "" {
			return ""
		}
		svc := &contextpack.Service{Dir: m.packsDir}
		matchFn = svc.Match
	}
	packBudget := m.budgets.PackChars
	if packBudget <= 0 {
		packBudget = contextPackBudgetChars
	}
	result := matchFn(q.Primary+" "+q.Secondary, q.PrivacyScope, packBudget)
	if result.Block == "" || len(result.Sections) == 0 {
		return ""
	}
	fresh := false
	for _, sec := range result.Sections {
		key := "pack:" + sec.PackID + "/" + sec.Kind + "/" + sec.Title
		if _, ok := m.seen[key]; !ok {
			fresh = true
		}
		if prev, ok := m.seen[key]; !ok || prev != m.turn {
			m.seen[key] = m.turn
			m.dirty = true
		}
	}
	m.persistSeen()
	if !fresh {
		return ""
	}
	return result.Block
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

// memorySeenFile is the sidecar shape: the compaction epoch the set belongs
// to and the turn each key was last shown. Presence within an epoch is what
// suppresses a repeat; the turn is kept for the legacy countdown only.
type memorySeenFile struct {
	Epoch int            `json:"epoch"`
	Seen  map[string]int `json:"seen,omitempty"`
}

// loadSeen restores the keys already shown in this epoch. The earlier shape
// was a bare map of remaining cooldown turns; it is converted once with the
// current turn as the clock.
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
		m.dirty = true
	}
	var state memorySeenFile
	if err := json.Unmarshal(data, &state); err != nil {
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
		return
	}
	m.epoch = state.Epoch
	for key, turn := range state.Seen {
		m.seen[key] = turn
	}
}

// persistSeen mirrors the shown set when it changed. Within an epoch
// nothing is pruned: suppression is the epoch's whole lifetime, and
// the set is reset when the epoch advances. Best effort: losing it
// costs at most one repeated block. It used to mark the set dirty
// unconditionally, which rewrote the sidecar on every message even
// when nothing matched; mutation sites set dirty themselves.
func (m *memoryMatcher) persistSeen() {
	m.saveSeen()
}

func (m *memoryMatcher) saveSeen() {
	if m.statePath == "" || !m.dirty {
		return
	}
	data, err := json.Marshal(memorySeenFile{Epoch: m.epoch, Seen: m.seen})
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(m.statePath), 0o700)
	if os.WriteFile(m.statePath, data, 0o600) == nil {
		m.dirty = false
	}
}

func memorySeenKey(doc config.MemoryDoc) string { return config.MemoryUsageKey(doc) }

func noteSeenKey(doc config.NoteDoc) string { return config.NoteUsageKey(doc) }

func formatDate(ts time.Time) string {
	return ts.Format("2006-01-02")
}
