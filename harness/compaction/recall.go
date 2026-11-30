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
	"ceraa/internal/sessiondb"
)

// recallHits caps one search: a pattern that matches the whole log is a denial
// of detail, not information, and the way back is narrowing the pattern.
const recallHits = 20

// recallOpenChars caps one opened entry. It matches the runner's tool result
// cap, so an opened head neither re-spools nor re-trims on its way back.
const recallOpenChars = 12000

// ReadArchive loads a session's retained compactions, oldest first. It reports
// whether an archive exists at all, so a caller can tell "nothing was ever
// archived" from "the archive failed to decode". Archives live in the faze
// document store, keyed beside the compactor's own writes; a legacy JSON
// sidecar on disk is only an import source.
func ReadArchive(dir, sessionID string) (ArchiveFile, bool, error) {
	var archive ArchiveFile
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return archive, false, nil
	}
	docName := sessiondb.DocName("archive", dir) + "/" + sessionID
	raw, loaded, err := sessiondb.DocLoad(docName, archivePath(dir, sessionID))
	if err != nil {
		return archive, false, err
	}
	if !loaded {
		return archive, false, nil
	}
	if err := json.Unmarshal(raw, &archive); err != nil {
		return archive, false, err
	}
	return archive, true, nil
}

// SearchArchive finds pattern in a session's retained compactions: memories
// and discarded messages, newest entry first. Each hit names its entry number
// for OpenArchive and carries the matching lines with their roles. Entries and
// hits are both capped.
//
// The archive was written redacted, so reading it is no more exposing than
// reading the session it came from. What it is not is current: an entry is a
// photograph of a conversation as it was, and the repo may have moved since.
//
// archiveGuide names the sessions that do have archives when this one has
// none of its own. A fresh session searching its own history dead-ends on
// "nothing archived" unless it is told the archives exist elsewhere and how
// to reach them, which is the difference between one failed call and a
// corrected retry.
func archiveGuide(dir, sessionID string) string {
	ids, err := sessiondb.DocList("archive", dir)
	if err != nil {
		return ""
	}
	var others []string
	for _, id := range ids {
		if id != sessionID {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return ""
	}
	return fmt.Sprintf(" No archive here, but these sessions have one: %s. Pass session:\"all\" to search them all, or session:\"<id>\" to search or open one.", strings.Join(others, ", "))
}

// RecallOptions narrows one archive search. The cap exists so a broad
// pattern cannot flood the model, but newest-first plus a fixed cap has its
// own failure: in an archive of a hundred folds, twenty common-term hits in
// the newest entries mask the older ones for good. The options are the way
// back - narrow by entry, by speaker, or skip past the hits already seen.
type RecallOptions struct {
	// AfterSeq and BeforeSeq bound the entries searched by their sequence
	// number: only entries with Seq > AfterSeq and Seq < BeforeSeq. Zero
	// means no bound on that side. They mirror the seq every hit line
	// carries, so a caller can page an archive end to end.
	AfterSeq  int
	BeforeSeq int
	// Role filters the hits to one speaker: "user", "assistant", or "tool".
	// It matches the rendered role tag, so "user" also catches "[user tool
	// call]" lines and "tool" catches "[tool result]" ones. Empty means no
	// filter. "user" also admits memory lines: the directives a fold recorded
	// from the user live in the memory text, and a filter that hid them would
	// make the only place archived user text survives unreachable. "memory"
	// selects memory lines on their own tag.
	Role string
	// Skip drops the first Skip hits before counting the recallHits shown,
	// which is pagination: skip:20 after a full page reads the next one.
	Skip int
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

func SearchArchive(dir, sessionID, pattern string, opts RecallOptions) (string, error) {
	archive, exists, err := ReadArchive(dir, sessionID)
	if err != nil {
		return "", err
	}
	if !exists || len(archive.Entries) == 0 {
		return "No compactions archived for this session." + archiveGuide(dir, sessionID), nil
	}
	expr, err := regexp.Compile("(?i:" + pattern + ")")
	if err != nil {
		return "", fmt.Errorf("bad pattern %q: %v", pattern, err)
	}
	var b strings.Builder
	hits := 0
	skipped := 0
	full := false
	for e := len(archive.Entries) - 1; e >= 0 && !full; e-- {
		entry := archive.Entries[e]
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
		for _, m := range entry.Discarded {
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
		return "No match in the archived history.", nil
	}
	if hits == 0 {
		return fmt.Sprintf("No more matches: skip:%d passed the last one.", opts.Skip), nil
	}
	if full {
		fmt.Fprintf(&b, "Showing hits %d-%d; pass skip:%d for the next page, or narrow with before_seq, after_seq, or role.", opts.Skip+1, opts.Skip+hits, opts.Skip+hits)
	}
	return strings.TrimSpace(b.String()), nil
}

// OpenArchive renders one retained entry whole: its memory, then its
// discarded messages oldest first, capped. Entry numbers count from zero at
// the oldest retained, and search results name the number to open. An entry
// whose head was dropped for size says so instead of showing a partial head
// that looks whole.
func OpenArchive(dir, sessionID string, entry int) (string, error) {
	archive, exists, err := ReadArchive(dir, sessionID)
	if err != nil {
		return "", err
	}
	if !exists || len(archive.Entries) == 0 {
		return "No compactions archived for this session." + archiveGuide(dir, sessionID), nil
	}
	if entry < 0 || entry >= len(archive.Entries) {
		return "", fmt.Errorf("no entry %d: the archive holds %d", entry, len(archive.Entries))
	}
	e := archive.Entries[entry]
	var b strings.Builder
	fmt.Fprintf(&b, "entry %d (seq %d, %s):\n%s\n", entry, e.Seq, e.At.Format(time.DateOnly), e.Memory)
	if e.Truncated {
		b.WriteString("[the discarded head was dropped for size; the memory above is the whole record]")
		return b.String(), nil
	}
	capped := false
	for _, m := range e.Discarded {
		if capped {
			break
		}
		scanMessageLines(m, func(line string) bool {
			b.WriteString(line)
			b.WriteByte('\n')
			if b.Len() >= recallOpenChars {
				b.WriteString("[capped: narrow with search instead of opening whole]")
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

// scanMessageLines streams one archived message's searchable lines without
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

// archiveSuffix separates a session id from its archive sidecar file name.
const archiveSuffix = ".compacted.json"

// archiveDay renders an entry's day, with a fallback for an entry written
// without a timestamp.
func archiveDay(at time.Time) string {
	if at.IsZero() {
		return "unknown date"
	}
	return at.Format(time.DateOnly)
}

type archiveSummary struct {
	id      string
	count   int
	firstAt time.Time
	lastAt  time.Time
}

func archiveSessionIDs(dir string) []string {
	// The faze store is the home; legacy sidecars on disk are merged in so a
	// not-yet-imported file is still listable.
	seen := map[string]struct{}{}
	if listed, err := sessiondb.DocList("archive", dir); err == nil {
		for _, id := range listed {
			if strings.TrimSpace(id) != "" {
				seen[id] = struct{}{}
			}
		}
	}
	if listing, err := os.ReadDir(dir); err == nil {
		for _, item := range listing {
			name := item.Name()
			if item.IsDir() || !strings.HasSuffix(name, archiveSuffix) {
				continue
			}
			seen[strings.TrimSuffix(name, archiveSuffix)] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids
}

type archiveMetaOnly struct {
	Entries []struct {
		At time.Time `json:"at"`
	} `json:"entries"`
}

func loadArchiveSummary(dir, id string) (archiveSummary, bool) {
	if idx, ok := readArchiveIndex(dir, id); ok {
		if len(idx.Entries) == 0 {
			return archiveSummary{}, false
		}
		return archiveSummary{
			id:      id,
			count:   len(idx.Entries),
			firstAt: idx.Entries[0].At,
			lastAt:  idx.Entries[len(idx.Entries)-1].At,
		}, true
	}
	docName := sessiondb.DocName("archive", dir) + "/" + id
	raw, loaded, err := sessiondb.DocLoad(docName, archivePath(dir, id))
	if err != nil || !loaded {
		return archiveSummary{}, false
	}
	var meta archiveMetaOnly
	if err := json.Unmarshal(raw, &meta); err != nil || len(meta.Entries) == 0 {
		return archiveSummary{}, false
	}
	return archiveSummary{
		id:      id,
		count:   len(meta.Entries),
		firstAt: meta.Entries[0].At,
		lastAt:  meta.Entries[len(meta.Entries)-1].At,
	}, true
}

func archiveSummariesNewestFirst(dir string) []archiveSummary {
	ids := archiveSessionIDs(dir)
	found := make([]archiveSummary, 0, len(ids))
	for _, id := range ids {
		if s, ok := loadArchiveSummary(dir, id); ok {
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

// ListArchives names every session with a stored compaction archive, newest
// activity first. Session ids are otherwise invisible to the agent, so this
// is the way it finds which archives recall can open.
func ListArchives(dir string) (string, error) {
	var b strings.Builder
	for _, s := range archiveSummariesNewestFirst(dir) {
		fmt.Fprintf(&b, "%s: %d entries, %s to %s\n",
			s.id, s.count, archiveDay(s.firstAt), archiveDay(s.lastAt))
	}
	if b.Len() == 0 {
		return "No compaction archives stored.", nil
	}
	return strings.TrimSpace(b.String()), nil
}

// SearchAllArchives searches every archived session, newest session first,
// decoding one archive at a time and stopping immediately once recallHits
// matches are collected so untouched sessions stay off the heap.
func SearchAllArchives(dir, pattern string) (string, error) {
	expr, err := regexp.Compile("(?i:" + pattern + ")")
	if err != nil {
		return "", fmt.Errorf("bad pattern %q: %v", pattern, err)
	}
	var b strings.Builder
	hits := 0
	full := false
	for _, s := range archiveSummariesNewestFirst(dir) {
		if full {
			break
		}
		archive, exists, err := ReadArchive(dir, s.id)
		if err != nil || !exists || len(archive.Entries) == 0 {
			continue
		}
		for e := len(archive.Entries) - 1; e >= 0 && !full; e-- {
			entry := archive.Entries[e]
			day := archiveDay(entry.At)
			scanTextLines(entry.Memory, func(line string) bool {
				if !expr.MatchString(line) {
					return true
				}
				fmt.Fprintf(&b, "%s entry %d (memory, seq %d, %s): %s\n", archive.SessionID, e, entry.Seq, day, truncateRecallLine(line))
				hits++
				if hits >= recallHits {
					full = true
					return false
				}
				return true
			})
			for _, m := range entry.Discarded {
				if full {
					break
				}
				scanMessageLines(m, func(line string) bool {
					if !expr.MatchString(line) {
						return true
					}
					fmt.Fprintf(&b, "%s entry %d (seq %d, %s): %s\n", archive.SessionID, e, entry.Seq, day, truncateRecallLine(line))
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
	if hits == 0 {
		return "No match in any archived session.", nil
	}
	if full {
		b.WriteString("Newest 20 hits shown; narrow the pattern for the rest.")
	}
	return strings.TrimSpace(b.String()), nil
}

// The recall suggestion carries the top memory of the most recent
// related-memory block, so a bare recall call opens it instead of the model
// re-deriving the session id and entry number from the block's text. Process
// memory only: a restart drops it, and the next memory-bearing block rewrites
// it.
type recallSuggestion struct {
	mu       sync.Mutex
	session  string
	entry    int
	hasEntry bool
	set      bool
}

var lastRecallSuggestion recallSuggestion

// NoteRecallSuggestion records the block's top memory. hasEntry false means
// the block named only a session, so a bare recall lists that session's
// archived memories instead of opening an entry.
func NoteRecallSuggestion(sessionID string, entryIndex int, hasEntry bool) {
	lastRecallSuggestion.mu.Lock()
	defer lastRecallSuggestion.mu.Unlock()
	lastRecallSuggestion.session = sessionID
	lastRecallSuggestion.entry = entryIndex
	lastRecallSuggestion.hasEntry = hasEntry
	lastRecallSuggestion.set = sessionID != ""
}

// RecallSuggestion reports the last block's top memory; ok is false when no
// memory-bearing block has run.
func RecallSuggestion() (sessionID string, entryIndex int, hasEntry, ok bool) {
	lastRecallSuggestion.mu.Lock()
	defer lastRecallSuggestion.mu.Unlock()
	return lastRecallSuggestion.session, lastRecallSuggestion.entry, lastRecallSuggestion.hasEntry, lastRecallSuggestion.set
}

// ClearRecallSuggestion drops the suggestion.
func ClearRecallSuggestion() {
	lastRecallSuggestion.mu.Lock()
	defer lastRecallSuggestion.mu.Unlock()
	lastRecallSuggestion.set = false
}

// ListSessionMemories lists one session's archived memories, newest entry
// first, one line each with the entry number recall opens whole. A session
// named without a pattern and without an entry lands here, so the model gets
// the session's shape in one call instead of a blind entry poke.
func ListSessionMemories(dir, sessionID string) (string, error) {
	archive, exists, err := ReadArchive(dir, sessionID)
	if err != nil {
		return "", err
	}
	if !exists || len(archive.Entries) == 0 {
		return "No compactions archived for this session." + archiveGuide(dir, sessionID), nil
	}
	var b strings.Builder
	for i := len(archive.Entries) - 1; i >= 0; i-- {
		e := archive.Entries[i]
		fmt.Fprintf(&b, "entry %d (seq %d, %s): %s\n", i, e.Seq, e.At.Format(time.DateOnly), memoryHeadline(e.Memory))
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
