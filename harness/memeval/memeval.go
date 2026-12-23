// Package memeval measures the related-memory block against what the model
// did next. Every user message that carried a block is paired with the
// recall calls and file reads that followed it, so the block's ranking can be
// scored from recorded sessions alone: no corpus replay and no model calls.
//
// The package is pure Go: it takes plain messages, so it can score sessions
// from any source (the session store, a socket export, a fixture) without
// pulling in the storage layer.
package memeval

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// RoleUser is the role of a user message in a recorded session.
const RoleUser = "user"

// ToolCall is one tool invocation as recorded: the tool name and its raw
// argument JSON.
type ToolCall struct {
	Name string
	Args string
}

// Message is the part of a recorded message the evaluator reads.
type Message struct {
	Role      string
	Content   string
	ToolCalls []ToolCall
}

// Session is the part of a saved session the evaluator reads.
type Session struct {
	ID       string
	Messages []Message
}

// EntryKind tells a compaction archive entry from a note file.
type EntryKind string

const (
	EntrySession EntryKind = "session"
	EntryNote    EntryKind = "note"
)

// Entry is one line of a related-memory block.
type Entry struct {
	Kind     EntryKind
	Session  string
	Number   int
	HasIndex bool
	Path     string
	Topic    string
	Rank     int // 1-based position in the block, the order the model sees
}

// Block is the parsed related-memory block of one user message.
type Block struct {
	Header  string
	Query   string
	Entries []Entry
}

const (
	relatedOpen  = "<related-memory>"
	relatedClose = "</related-memory>"
)

// ParseRelatedBlock splits a user message into the query text and the block
// it carries. False when the message has no block or an empty one.
func ParseRelatedBlock(content string) (Block, bool) {
	start := strings.Index(content, relatedOpen)
	if start < 0 {
		return Block{}, false
	}
	rest := content[start+len(relatedOpen):]
	end := strings.Index(rest, relatedClose)
	if end < 0 {
		return Block{}, false
	}
	inner := rest[:end]
	block := Block{Query: strings.TrimSpace(content[:start] + " " + rest[end+len(relatedClose):])}
	for _, line := range strings.Split(inner, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "- ") {
			if block.Header == "" {
				block.Header = line
			}
			continue
		}
		entry, ok := parseEntry(strings.TrimPrefix(line, "- "))
		if !ok {
			continue
		}
		entry.Rank = len(block.Entries) + 1
		block.Entries = append(block.Entries, entry)
	}
	return block, len(block.Entries) > 0
}

// parseEntry reads one related-memory line. Current lines put the
// content first and the handle after it ("- Topic. (From an earlier
// conversation on 2026-11-18; session tg-1, entry 5.)" and
// "- Topic. (From a note dated 2026-11-29: /notes/a.md.)"); the
// pre-audit shapes ("- session:tg-1 [entry 5] (date): topic",
// "- note /notes/a.md date: topic") still parse, because recorded
// sessions carry them.
func parseEntry(body string) (Entry, bool) {
	var entry Entry
	switch {
	case strings.HasPrefix(body, "session:"):
		entry.Kind = EntrySession
		rest := strings.TrimPrefix(body, "session:")
		id, tail := cut(rest, " ")
		entry.Session = strings.TrimSpace(id)
		if idx := strings.Index(tail, "[entry "); idx >= 0 {
			num := tail[idx+len("[entry "):]
			if close := strings.Index(num, "]"); close >= 0 {
				if n, err := strconv.Atoi(strings.TrimSpace(num[:close])); err == nil {
					entry.Number = n
					entry.HasIndex = true
				}
			}
		}
		if idx := strings.LastIndex(body, "): "); idx >= 0 {
			entry.Topic = strings.TrimSpace(body[idx+3:])
		}
		return entry, entry.Session != ""
	case strings.HasPrefix(body, "note "):
		entry.Kind = EntryNote
		rest := strings.TrimPrefix(body, "note ")
		path, _ := cut(rest, " ")
		entry.Path = strings.TrimSpace(path)
		if idx := strings.Index(body, ": "); idx >= 0 {
			entry.Topic = strings.TrimSpace(body[idx+2:])
		}
		return entry, entry.Path != ""
	case strings.Contains(body, "; session ") || strings.Contains(body, "(from session "):
		entry.Kind = EntrySession
		marker := "; session "
		if !strings.Contains(body, marker) {
			marker = "(from session "
		}
		rest := body[strings.Index(body, marker)+len(marker):]
		rest = strings.TrimSuffix(strings.TrimSpace(rest), ".)")
		rest = strings.TrimSuffix(rest, ")")
		id, tail := cut(rest, ",")
		entry.Session = strings.TrimSpace(id)
		if idx := strings.Index(tail, "entry "); idx >= 0 {
			if n, err := strconv.Atoi(strings.TrimSpace(tail[idx+len("entry "):])); err == nil {
				entry.Number = n
				entry.HasIndex = true
			}
		}
		if idx := strings.Index(body, " (From an earlier conversation"); idx >= 0 {
			entry.Topic = strings.TrimSpace(strings.TrimSuffix(body[:idx], "."))
		}
		return entry, entry.Session != ""
	case strings.Contains(strings.ToLower(body), "(from a note"):
		entry.Kind = EntryNote
		rest := body[strings.Index(strings.ToLower(body), "(from a note"):]
		if idx := strings.Index(rest, ": "); idx >= 0 {
			entry.Path = strings.TrimSuffix(strings.TrimSpace(rest[idx+2:]), ".)")
			entry.Path = strings.TrimSuffix(entry.Path, ")")
		}
		if idx := strings.Index(strings.ToLower(body), " (from a note"); idx >= 0 {
			entry.Topic = strings.TrimSpace(strings.TrimSuffix(body[:idx], "."))
		}
		return entry, entry.Path != ""
	default:
		return Entry{}, false
	}
}

func cut(s, sep string) (string, string) {
	if i := strings.Index(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):]
	}
	return s, ""
}

// RecallCall is the subset of a recall tool call that names a target.
type RecallCall struct {
	Action   string
	Session  string
	Entry    int
	HasEntry bool
	Kind     string // open, search or list
}

// ParseRecallArgs reads a recall call's arguments.
func ParseRecallArgs(args string) (RecallCall, bool) {
	var payload struct {
		Action  string `json:"action"`
		Entry   *int   `json:"entry"`
		Session string `json:"session"`
		Regex   string `json:"regex"`
	}
	if err := json.Unmarshal([]byte(args), &payload); err != nil {
		return RecallCall{}, false
	}
	call := RecallCall{Action: payload.Action, Session: strings.TrimSpace(payload.Session)}
	if payload.Entry != nil {
		call.Entry = *payload.Entry
		call.HasEntry = true
	}
	switch {
	case payload.Action == "search" || (payload.Action == "" && strings.TrimSpace(payload.Regex) != ""):
		call.Kind = "search"
	case payload.Action == "list" || (payload.Action == "" && !call.HasEntry && call.Session != ""):
		call.Kind = "list"
	default:
		call.Kind = "open"
	}
	return call, true
}

// ParseReadArgs reads a read call's path.
func ParseReadArgs(args string) (string, bool) {
	var payload struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(args), &payload); err != nil {
		return "", false
	}
	path := strings.TrimSpace(payload.Path)
	return path, path != ""
}

// Report aggregates one corpus of sessions.
type Report struct {
	Sessions           int
	Messages           int
	WithBlock          int
	BlockEntries       int
	RecallCalls        int
	Opens              int
	Searches           int
	Lists              int
	Reads              int
	Hits               int
	HitAt1             int
	HitAt3             int
	ReciprocalRank     float64
	Misses             int
	NoRecallAfterBlock int
}

// Evaluate walks every session and scores each block against the recall and
// read calls before the next user message.
func Evaluate(sessions []Session) Report {
	var rep Report
	rep.Sessions = len(sessions)
	for i := range sessions {
		messages := sessions[i].Messages
		for j := 0; j < len(messages); j++ {
			if messages[j].Role != RoleUser {
				continue
			}
			rep.Messages++
			block, ok := ParseRelatedBlock(messages[j].Content)
			if !ok {
				continue
			}
			rep.WithBlock++
			rep.BlockEntries += len(block.Entries)
			var recalls []RecallCall
			var reads []string
			for k := j + 1; k < len(messages) && messages[k].Role != RoleUser; k++ {
				for _, call := range messages[k].ToolCalls {
					switch call.Name {
					case "recall":
						if rc, ok := ParseRecallArgs(call.Args); ok {
							recalls = append(recalls, rc)
						}
					case "read":
						if path, ok := ParseReadArgs(call.Args); ok {
							reads = append(reads, path)
						}
					}
				}
			}
			rep.RecallCalls += len(recalls)
			rep.Reads += len(reads)
			if len(recalls) == 0 {
				rep.NoRecallAfterBlock++
			}
			rank := 0
			for _, rc := range recalls {
				switch rc.Kind {
				case "search":
					rep.Searches++
					continue
				case "list":
					rep.Lists++
					continue
				}
				rep.Opens++
				r := matchRecall(block, rc)
				if r == 0 {
					rep.Misses++
					continue
				}
				if rank == 0 {
					rank = r
				}
			}
			if rank == 0 {
				for _, path := range reads {
					if r := matchRead(block, path); r > 0 {
						rank = r
						break
					}
				}
			}
			if rank > 0 {
				rep.Hits++
				if rank == 1 {
					rep.HitAt1++
				}
				if rank <= 3 {
					rep.HitAt3++
				}
				rep.ReciprocalRank += 1 / float64(rank)
			}
		}
	}
	if rep.Opens > 0 {
		rep.ReciprocalRank /= float64(rep.Opens)
	}
	return rep
}

func matchRecall(block Block, call RecallCall) int {
	if !call.HasEntry {
		if call.Session != "" {
			return 0
		}
		// A bare call opens the block's top session entry: the match the
		// block already named.
		for _, entry := range block.Entries {
			if entry.Kind == EntrySession && entry.HasIndex {
				return entry.Rank
			}
		}
		return 0
	}
	for _, entry := range block.Entries {
		if entry.Kind != EntrySession || !entry.HasIndex || entry.Number != call.Entry {
			continue
		}
		if call.Session != "" && entry.Session != call.Session {
			continue
		}
		return entry.Rank
	}
	return 0
}

func matchRead(block Block, path string) int {
	clean := filepath.Clean(path)
	for _, entry := range block.Entries {
		if entry.Kind != EntryNote || entry.Path == "" {
			continue
		}
		note := filepath.Clean(entry.Path)
		if note == clean || strings.HasSuffix(clean, "/"+note) || strings.HasSuffix(note, "/"+clean) {
			return entry.Rank
		}
	}
	return 0
}

// String renders the report as a few plain lines.
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "sessions:              %d\n", r.Sessions)
	fmt.Fprintf(&b, "user messages:         %d\n", r.Messages)
	fmt.Fprintf(&b, "messages with block:   %d\n", r.WithBlock)
	fmt.Fprintf(&b, "block entries:         %d\n", r.BlockEntries)
	fmt.Fprintf(&b, "recall calls:          %d (open %d, search %d, list %d)\n", r.RecallCalls, r.Opens, r.Searches, r.Lists)
	fmt.Fprintf(&b, "read calls:            %d\n", r.Reads)
	fmt.Fprintf(&b, "blocks hit:            %d\n", r.Hits)
	fmt.Fprintf(&b, "hit@1:                 %d\n", r.HitAt1)
	fmt.Fprintf(&b, "hit@3:                 %d\n", r.HitAt3)
	fmt.Fprintf(&b, "mrr:                   %.3f\n", r.ReciprocalRank)
	fmt.Fprintf(&b, "recall misses:         %d\n", r.Misses)
	fmt.Fprintf(&b, "block with no recall:  %d\n", r.NoRecallAfterBlock)
	return b.String()
}
