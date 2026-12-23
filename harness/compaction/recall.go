package compaction

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// recallHits caps one search: a pattern that matches the whole log is a denial
// of detail, not information, and the way back is narrowing the pattern.
const recallHits = 20

// recallOpenChars caps one opened entry. It matches the runner's tool result
// cap, so an opened head neither re-spools nor re-trims on its way back.
const recallOpenChars = 12000

// ReadMemory loads a session's retained compactions, oldest first. It reports
// whether an memory exists at all, so a caller can tell "nothing was ever
// stored" from "the memory failed to decode". Memories live in the faze
// document store, keyed beside the compactor's own writes; a legacy JSON
// sidecar on disk is only an import source.
func ReadMemory(dir, sessionID string) (MemoryFile, bool, error) {
	var memory MemoryFile
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return memory, false, nil
	}
	raw, loaded, err := loadMemoryDoc(dir, sessionID)
	if err != nil {
		return memory, false, err
	}
	if !loaded {
		return memory, false, nil
	}
	if err := json.Unmarshal(raw, &memory); err != nil {
		return memory, false, err
	}
	return memory, true, nil
}

// SearchMemory finds pattern in a session's retained compactions: memories
// and discarded messages, newest entry first. Each hit names its entry number
// for OpenMemory and carries the matching lines with their roles. Entries and
// hits are both capped.
//
// The memory was written redacted, so reading it is no more exposing than
// reading the session it came from. What it is not is current: an entry is a
// photograph of a conversation as it was, and the repo may have moved since.
//
// memoryGuide names the sessions that do have memories when this one has
// none of its own. A fresh session searching its own history dead-ends on
// "nothing stored" unless it is told the memories exist elsewhere and how
// to reach them, which is the difference between one failed call and a
// corrected retry.
// entryPrivacy resolves a stored entry's effective privacy: its own
// stamp, else the session's stamp for legacy entries, else owner. A
// legacy group fold stays group-private through its session stamp
// instead of defaulting into the owner's memory.
func entryPrivacy(dir, sessionID, stamped string) string {
	if stamped != "" {
		return stamped
	}
	if store := storeForDir(dir); store != nil && store.Exists(sessionID) {
		if sess, err := store.Load(sessionID); err == nil && sess.Scope != "" {
			return sess.Scope
		}
	}
	return config.PrivacyOwner
}

// sessionVisible reports whether any entry of a session is visible from
// runScope, for list and guide surfaces that name sessions.
func sessionVisible(dir, sessionID, runScope string) bool {
	if idx, ok := readMemoryIndex(dir, sessionID); ok && len(idx.Entries) > 0 {
		for _, e := range idx.Entries {
			if config.PrivacyVisible(runScope, entryPrivacy(dir, sessionID, e.Privacy)) {
				return true
			}
		}
		return false
	}
	if memory, exists, err := ReadMemory(dir, sessionID); err == nil && exists {
		for _, e := range memory.Entries {
			if config.PrivacyVisible(runScope, entryPrivacy(dir, sessionID, e.Privacy)) {
				return true
			}
		}
		return false
	}
	// No stored memory: the live session's stamp decides.
	return config.PrivacyVisible(runScope, entryPrivacy(dir, sessionID, ""))
}

func memoryGuide(dir, sessionID string) string {
	return memoryGuideScoped(dir, sessionID, config.PrivacyOwner)
}

func memoryGuideScoped(dir, sessionID, runScope string) string {
	ids, err := memoryDocIDs(dir)
	if err != nil {
		return ""
	}
	var others []string
	for _, id := range ids {
		if id != sessionID && sessionVisible(dir, id, runScope) {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return ""
	}
	return fmt.Sprintf(" No memory here, but these sessions have one: %s. Pass session:\"all\" to search them all, or session:\"<id>\" to search or open one.", strings.Join(others, ", "))
}

// RecallOptions narrows one memory search. The cap exists so a broad
// pattern cannot flood the model, but newest-first plus a fixed cap has its
// own failure: in an memory of a hundred folds, twenty common-term hits in
// the newest entries mask the older ones for good. The options are the way
// back - narrow by entry, by speaker, or skip past the hits already seen.
type RecallOptions struct {
	// AfterSeq and BeforeSeq bound the entries searched by their sequence
	// number: only entries with Seq > AfterSeq and Seq < BeforeSeq. Zero
	// means no bound on that side. They mirror the seq every hit line
	// carries, so a caller can page an memory end to end.
	AfterSeq  int
	BeforeSeq int
	// Role filters the hits to one speaker: "user", "assistant", or "tool".
	// It matches the rendered role tag, so "user" also catches "[user tool
	// call]" lines and "tool" catches "[tool result]" ones. Empty means no
	// filter. "user" also admits memory lines: the directives a fold recorded
	// from the user live in the memory text, and a filter that hid them would
	// make the only place stored user text survives unreachable. "memory"
	// selects memory lines on their own tag.
	Role string
	// Skip drops the first Skip hits before counting the recallHits shown,
	// which is pagination: skip:20 after a full page reads the next one.
	Skip int
	// PrivacyScope is the asking run's privacy scope. Entries outside
	// it are invisible. Empty reads as owner; unresolved surfaces pass
	// config.PrivacyNone.
	PrivacyScope string
}

func (o RecallOptions) roleMatches(line string) bool {
	if o.Role == "" {
		return true
	}
	return strings.HasPrefix(line, "["+o.Role)
}

// memoryMatches says whether a memory line passes the role filter. Memory
// lines carry the fold's own tag rather than a speaker's, so they fail
// roleMatches for every role - and the user's directives a fold recorded
// live in them, which is why "user" admits them. "memory" selects them by
// their tag; empty admits everything.
func (o RecallOptions) memoryMatches() bool {
	switch o.Role {
	case "", "memory", "user":
		return true
	}
	return false
}

func SearchMemory(dir, sessionID, pattern string, opts RecallOptions) (string, error) {
	memory, exists, err := ReadMemory(dir, sessionID)
	if err != nil {
		return "", err
	}
	if !exists || len(memory.Entries) == 0 {
		if out, found, err := SearchUncompacted(dir, sessionID, pattern, opts); err != nil || found {
			return out, err
		}
		return "No compactions stored for this session." + memoryGuideScoped(dir, sessionID, opts.PrivacyScope), nil
	}
	expr, err := regexp.Compile("(?i:" + pattern + ")")
	if err != nil {
		return "", fmt.Errorf("bad pattern %q: %v", pattern, err)
	}
	var b strings.Builder
	hits := 0
	skipped := 0
	full := false
	for e := len(memory.Entries) - 1; e >= 0 && !full; e-- {
		entry := memory.Entries[e]
		if !config.PrivacyVisible(opts.PrivacyScope, entryPrivacy(dir, sessionID, entry.Privacy)) {
			continue
		}
		if opts.AfterSeq > 0 && entry.Seq <= opts.AfterSeq {
			continue
		}
		if opts.BeforeSeq > 0 && entry.Seq >= opts.BeforeSeq {
			continue
		}
		day := entry.At.Format(time.DateOnly)
		scanTextLines(entry.Memory, func(line string) bool {
			if !expr.MatchString(line) || !opts.memoryMatches() {
				return true
			}
			if skipped < opts.Skip {
				skipped++
				return true
			}
			fmt.Fprintf(&b, "entry %d (memory, seq %d, %s): %s\n", e, entry.Seq, day, truncateRecallLine(line))
			hits++
			if hits >= recallHits {
				full = true
				return false
			}
			return true
		})
		if full {
			break
		}
		for _, m := range entry.archivedMessages() {
			if full {
				break
			}
			scanMessageLines(m, func(line string) bool {
				if !expr.MatchString(line) || !opts.roleMatches(line) {
					return true
				}
				if skipped < opts.Skip {
					skipped++
					return true
				}
				fmt.Fprintf(&b, "entry %d (seq %d, %s): %s\n", e, entry.Seq, day, truncateRecallLine(line))
				hits++
				if hits >= recallHits {
					full = true
					return false
				}
				return true
			})
		}
	}
	if hits == 0 && skipped == 0 {
		return "Nothing in the saved history matches that.", nil
	}
	if hits == 0 {
		return "There are no more matches past that point.", nil
	}
	if full {
		fmt.Fprintf(&b, "Showing matches %d to %d. Ask for the next page with skip set to %d, or narrow the search.", opts.Skip+1, opts.Skip+hits, opts.Skip+hits)
	}
	return strings.TrimSpace(b.String()), nil
}

// OpenMemory renders one retained entry whole: its memory, then its
// discarded messages oldest first, capped. Entry numbers count from zero at
// the oldest retained, and search results name the number to open. An entry
// whose head was dropped for size says so instead of showing a partial head
// that looks whole.
func OpenMemory(dir, sessionID string, entry int) (string, error) {
	return OpenMemoryScoped(dir, sessionID, entry, config.PrivacyOwner)
}

// OpenMemoryScoped is OpenMemory bounded to entries visible from
// runScope. An entry outside the scope reads as absent.
func OpenMemoryScoped(dir, sessionID string, entry int, runScope string) (string, error) {
	memory, exists, err := ReadMemory(dir, sessionID)
	if err != nil {
		return "", err
	}
	if !exists || len(memory.Entries) == 0 {
		if out, found, err := OpenUncompactedScoped(dir, sessionID, runScope); err != nil || found {
			return out, err
		}
		return "Nothing has been summarised and saved for this conversation yet." + memoryGuideScoped(dir, sessionID, runScope), nil
	}
	if entry < 0 || entry >= len(memory.Entries) {
		return "", fmt.Errorf("no entry %d: the memory holds %d", entry, len(memory.Entries))
	}
	e := memory.Entries[entry]
	if !config.PrivacyVisible(runScope, entryPrivacy(dir, sessionID, e.Privacy)) {
		return "", fmt.Errorf("no entry %d: the memory holds %d", entry, len(memory.Entries))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "entry %d (seq %d, %s):\n%s\n", entry, e.Seq, e.At.Format(time.DateOnly), e.Memory)
	if e.Truncated {
		b.WriteString("The older messages were too large to keep, so the summary above is all that remains of them.")
		return b.String(), nil
	}
	capped := false
	for _, m := range e.archivedMessages() {
		if capped {
			break
		}
		scanMessageLines(m, func(line string) bool {
			b.WriteString(line)
			b.WriteByte('\n')
			if b.Len() >= recallOpenChars {
				b.WriteString("That is as much as fits here. Search for the part you need instead of opening the whole thing.")
				capped = true
				return false
			}
			return true
		})
	}
	return strings.TrimSpace(b.String()), nil
}

// scanTextLines iterates newline-delimited lines of s without allocating a
// backing slice.
func scanTextLines(s string, yield func(string) bool) bool {
	for {
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			return yield(s)
		}
		if !yield(s[:nl]) {
			return false
		}
		s = s[nl+1:]
	}
}

// scanMessageLines streams one stored message's searchable lines without
// allocating intermediate line slices. Roles travel with their lines, because a
// match without its speaker is a quote without attribution, and tool results
// travel whole: matching happens here, and the cap is applied by the caller
// that prints.
func scanMessageLines(m sessionstore.Message, yield func(string) bool) bool {
	role := string(m.Role)
	if role == "" {
		role = "message"
	}
	if strings.TrimSpace(m.Content) != "" {
		stopped := !scanTextLines(m.Content, func(line string) bool {
			if strings.TrimSpace(line) == "" {
				return true
			}
			return yield("[" + role + "] " + line)
		})
		if stopped {
			return false
		}
	}
	for _, call := range m.AllToolCalls() {
		if call.Name != "" {
			if !yield("[" + role + " tool call] " + call.Name + "(" + call.Args + ")") {
				return false
			}
		}
	}
	if strings.TrimSpace(m.ToolResult) != "" {
		return scanTextLines(m.ToolResult, func(line string) bool {
			if strings.TrimSpace(line) == "" {
				return true
			}
			return yield("[tool result] " + line)
		})
	}
	return true
}

func truncateRecallLine(line string) string {
	const max = 300
	trimmed := strings.TrimSpace(line)
	if len(trimmed) <= max {
		return trimmed
	}
	if i := strings.LastIndex(trimmed[:max], " "); i > 0 {
		return trimmed[:i] + "..."
	}
	return trimmed[:max] + "..."
}

// memorySuffix separates a session id from its memory sidecar file name.
const memorySuffix = ".memory.json"

// legacyMemorySuffix is the sidecar name before the rename. Files still on
// disk under it are read, and imported or renamed at boot.
const legacyMemorySuffix = ".compacted.json"

// memoryDay renders an entry's day, with a fallback for an entry written
// without a timestamp.
func memoryDay(at time.Time) string {
	if at.IsZero() {
		return "unknown date"
	}
	return at.Format(time.DateOnly)
}

type memorySummary struct {
	id      string
	count   int
	firstAt time.Time
	lastAt  time.Time
}

func memorySessionIDs(dir string) []string {
	// The faze store is the home; legacy sidecars on disk are merged in so a
	// not-yet-imported file is still listable.
	seen := map[string]struct{}{}
	if listed, err := memoryDocIDs(dir); err == nil {
		for _, id := range listed {
			seen[id] = struct{}{}
		}
	}
	if listing, err := os.ReadDir(dir); err == nil {
		for _, item := range listing {
			name := item.Name()
			if item.IsDir() {
				continue
			}
			for _, suffix := range []string{memorySuffix, legacyMemorySuffix} {
				if strings.HasSuffix(name, suffix) {
					if id := strings.TrimSuffix(name, suffix); !sessionstore.IsSubagentID(id) {
						seen[id] = struct{}{}
					}
				}
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids
}

type memoryMetaOnly struct {
	Entries []struct {
		At      time.Time `json:"at"`
		Privacy string    `json:"privacy,omitempty"`
	} `json:"entries"`
}

func loadMemorySummary(dir, id string) (memorySummary, bool) {
	return loadMemorySummaryScoped(dir, id, config.PrivacyOwner)
}

func loadMemorySummaryScoped(dir, id, runScope string) (memorySummary, bool) {
	if idx, ok := readMemoryIndex(dir, id); ok {
		var firstAt, lastAt time.Time
		count := 0
		for _, e := range idx.Entries {
			if !config.PrivacyVisible(runScope, entryPrivacy(dir, id, e.Privacy)) {
				continue
			}
			if count == 0 {
				firstAt = e.At
			}
			lastAt = e.At
			count++
		}
		if count == 0 {
			return memorySummary{}, false
		}
		return memorySummary{id: id, count: count, firstAt: firstAt, lastAt: lastAt}, true
	}
	raw, loaded, err := loadMemoryDoc(dir, id)
	if err != nil || !loaded {
		return memorySummary{}, false
	}
	var meta memoryMetaOnly
	if err := json.Unmarshal(raw, &meta); err != nil || len(meta.Entries) == 0 {
		return memorySummary{}, false
	}
	var firstAt, lastAt time.Time
	count := 0
	for _, e := range meta.Entries {
		if !config.PrivacyVisible(runScope, entryPrivacy(dir, id, e.Privacy)) {
			continue
		}
		if count == 0 {
			firstAt = e.At
		}
		lastAt = e.At
		count++
	}
	if count == 0 {
		return memorySummary{}, false
	}
	return memorySummary{id: id, count: count, firstAt: firstAt, lastAt: lastAt}, true
}

func memorySummariesNewestFirst(dir string) []memorySummary {
	return memorySummariesNewestFirstScoped(dir, config.PrivacyOwner)
}

func memorySummariesNewestFirstScoped(dir, runScope string) []memorySummary {
	ids := memorySessionIDs(dir)
	found := make([]memorySummary, 0, len(ids))
	for _, id := range ids {
		if s, ok := loadMemorySummaryScoped(dir, id, runScope); ok {
			found = append(found, s)
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if !found[i].lastAt.Equal(found[j].lastAt) {
			return found[i].lastAt.After(found[j].lastAt)
		}
		return found[i].id < found[j].id
	})
	return found
}

// ListMemories names every session with a stored compaction memory, newest
// activity first. Session ids are otherwise invisible to the agent, so this
// is the way it finds which memories recall can open.
func ListMemories(dir string) (string, error) {
	return ListMemoriesScoped(dir, config.PrivacyOwner)
}

// ListMemoriesScoped is ListMemories bounded to sessions with entries
// visible from runScope.
func ListMemoriesScoped(dir, runScope string) (string, error) {
	var b strings.Builder
	for _, s := range memorySummariesNewestFirstScoped(dir, runScope) {
		fmt.Fprintf(&b, "%s: %d entries, %s to %s\n",
			s.id, s.count, memoryDay(s.firstAt), memoryDay(s.lastAt))
	}
	if b.Len() == 0 {
		return "No compaction memories stored.", nil
	}
	return strings.TrimSpace(b.String()), nil
}

// SearchAllMemories searches every stored session, newest session first,
// decoding one memory at a time and stopping immediately once recallHits
// matches are collected so untouched sessions stay off the heap.
func SearchAllMemories(dir, pattern string) (string, error) {
	return SearchAllMemoriesScoped(dir, pattern, config.PrivacyOwner)
}

// SearchAllMemoriesScoped is SearchAllMemories bounded to entries
// visible from runScope.
func SearchAllMemoriesScoped(dir, pattern, runScope string) (string, error) {
	expr, err := regexp.Compile("(?i:" + pattern + ")")
	if err != nil {
		return "", fmt.Errorf("bad pattern %q: %v", pattern, err)
	}
	var b strings.Builder
	hits := 0
	full := false
	for _, s := range memorySummariesNewestFirstScoped(dir, runScope) {
		if full {
			break
		}
		memory, exists, err := ReadMemory(dir, s.id)
		if err != nil || !exists || len(memory.Entries) == 0 {
			continue
		}
		for e := len(memory.Entries) - 1; e >= 0 && !full; e-- {
			entry := memory.Entries[e]
			if !config.PrivacyVisible(runScope, entryPrivacy(dir, s.id, entry.Privacy)) {
				continue
			}
			day := memoryDay(entry.At)
			scanTextLines(entry.Memory, func(line string) bool {
				if !expr.MatchString(line) {
					return true
				}
				fmt.Fprintf(&b, "%s entry %d (memory, seq %d, %s): %s\n", memory.SessionID, e, entry.Seq, day, truncateRecallLine(line))
				hits++
				if hits >= recallHits {
					full = true
					return false
				}
				return true
			})
			for _, m := range entry.archivedMessages() {
				if full {
					break
				}
				scanMessageLines(m, func(line string) bool {
					if !expr.MatchString(line) {
						return true
					}
					fmt.Fprintf(&b, "%s entry %d (seq %d, %s): %s\n", memory.SessionID, e, entry.Seq, day, truncateRecallLine(line))
					hits++
					if hits >= recallHits {
						full = true
						return false
					}
					return true
				})
			}
		}
	}
	if hits < recallHits {
		seen := map[string]bool{}
		for _, s := range memorySummariesNewestFirstScoped(dir, runScope) {
			seen[s.id] = true
		}
		for id := range uncompactedStamps(dir) {
			if hits >= recallHits {
				break
			}
			if seen[id] {
				continue
			}
			out, found, err := SearchUncompacted(dir, id, pattern, RecallOptions{PrivacyScope: runScope})
			if err != nil || !found || strings.HasPrefix(out, "No match") {
				continue
			}
			for _, line := range strings.Split(out, "\n") {
				if hits >= recallHits {
					break
				}
				b.WriteString(line + "\n")
				hits++
			}
		}
	}
	if hits == 0 {
		return "No match in any stored session.", nil
	}
	if full {
		b.WriteString("Newest 20 hits shown; narrow the pattern for the rest.")
	}
	return strings.TrimSpace(b.String()), nil
}

// The recall suggestion carries the top memory of a session's most recent
// related-memory block, so a bare recall call opens it instead of the model
// re-deriving the session id and entry number from the block's text. It is
// keyed by the session the block was shown in: this used to be one
// process-global slot, so a bare recall in one chat could open the top
// match from another chat's block, a memory that chat was never shown.
// Process memory only: a restart drops it, and the next memory-bearing
// block in that session rewrites it.
type recallSuggestion struct {
	session  string
	entry    int
	hasEntry bool
}

var recallSuggestions = struct {
	sync.Mutex
	byOwner map[string]recallSuggestion
}{byOwner: map[string]recallSuggestion{}}

// NoteRecallSuggestion records the block's top memory for the session the
// block was shown in. hasEntry false means the block named only a session,
// so a bare recall lists that session's stored memories instead of opening
// an entry. An empty owner or target records nothing: a suggestion nobody
// can be scoped to is the singleton bug wearing a map.
func NoteRecallSuggestion(ownerSessionID, sessionID string, entryIndex int, hasEntry bool) {
	recallSuggestions.Lock()
	defer recallSuggestions.Unlock()
	if ownerSessionID == "" || sessionID == "" {
		delete(recallSuggestions.byOwner, ownerSessionID)
		return
	}
	recallSuggestions.byOwner[ownerSessionID] = recallSuggestion{
		session: sessionID, entry: entryIndex, hasEntry: hasEntry,
	}
}

// RecallSuggestion reports the top memory of the last block shown in
// ownerSessionID; ok is false when that session has had no memory-bearing
// block, whatever other sessions have seen.
func RecallSuggestion(ownerSessionID string) (sessionID string, entryIndex int, hasEntry, ok bool) {
	recallSuggestions.Lock()
	defer recallSuggestions.Unlock()
	s, ok := recallSuggestions.byOwner[ownerSessionID]
	if !ok || ownerSessionID == "" {
		return "", 0, false, false
	}
	return s.session, s.entry, s.hasEntry, true
}

// ClearRecallSuggestion drops one session's suggestion, or every
// suggestion when ownerSessionID is empty.
func ClearRecallSuggestion(ownerSessionID string) {
	recallSuggestions.Lock()
	defer recallSuggestions.Unlock()
	if ownerSessionID == "" {
		recallSuggestions.byOwner = map[string]recallSuggestion{}
		return
	}
	delete(recallSuggestions.byOwner, ownerSessionID)
}

// ListSessionMemories lists one session's stored memories, newest entry
// first, one line each with the entry number recall opens whole. A session
// named without a pattern and without an entry lands here, so the model gets
// the session's shape in one call instead of a blind entry poke.
func ListSessionMemories(dir, sessionID string) (string, error) {
	return ListSessionMemoriesScoped(dir, sessionID, config.PrivacyOwner)
}

// ListSessionMemoriesScoped is ListSessionMemories bounded to entries
// visible from runScope.
func ListSessionMemoriesScoped(dir, sessionID, runScope string) (string, error) {
	memory, exists, err := ReadMemory(dir, sessionID)
	if err != nil {
		return "", err
	}
	if !exists || len(memory.Entries) == 0 {
		if store := storeForDir(dir); store != nil && store.Exists(sessionID) {
			if sess, err := store.Load(sessionID); err == nil && len(sess.Messages) > 0 && config.PrivacyVisible(runScope, entryPrivacy(dir, sessionID, "")) {
				return fmt.Sprintf("%s: uncompacted session, %d messages. Search it with regex or open entry 0.", sessionID, len(sess.Messages)), nil
			}
		}
		return "Nothing has been summarised and saved for this conversation yet." + memoryGuideScoped(dir, sessionID, runScope), nil
	}
	var b strings.Builder
	for i := len(memory.Entries) - 1; i >= 0; i-- {
		e := memory.Entries[i]
		if !config.PrivacyVisible(runScope, entryPrivacy(dir, sessionID, e.Privacy)) {
			continue
		}
		fmt.Fprintf(&b, "entry %d (seq %d, %s): %s\n", i, e.Seq, e.At.Format(time.DateOnly), memoryHeadline(e.Memory))
	}
	if b.Len() == 0 {
		return "Nothing has been summarised and saved for this conversation yet." + memoryGuideScoped(dir, sessionID, runScope), nil
	}
	return strings.TrimSpace(b.String()), nil
}

// memoryHeadline is the first readable line of an entry's memory, for a list.
func memoryHeadline(memory string) string {
	for _, line := range strings.Split(memory, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return truncateRecallLine(line)
	}
	return "(no readable line)"
}
