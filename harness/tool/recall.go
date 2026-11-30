package tool

import (
	"fmt"
	"strings"

	"ceraa/harness/compaction"
	"ceraa/harness/operation"
)

// RecallArchiveTool searches the compaction archive: the pre-compaction
// history a memory replaced. Memories are lossy and this is the way back.
type RecallArchiveTool struct{}

func (t *RecallArchiveTool) Name() string { return "recall" }

func (t *RecallArchiveTool) Description() string {
	return "Search archived pre-compaction history, open one archived entry whole, or list a session's archived memories. A bare call opens the top match the related-memory block named."
}
func (t *RecallArchiveTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"regex":      map[string]any{"type": "string", "description": "Case-insensitive pattern to search memories and discarded messages."},
			"entry":      map[string]any{"type": "integer", "minimum": 0, "description": "Open one archived entry whole instead of searching. Search results name the number."},
			"session":    map[string]any{"type": "string", "description": "Another session's archive, or \"all\" to list every archived session, or search them all with regex. A session with no regex or entry lists its memories. Defaults to this run's session."},
			"skip":       map[string]any{"type": "integer", "minimum": 0, "description": "Skip the first N hits, then show the next page. A full result names the skip value for the next page."},
			"before_seq": map[string]any{"type": "integer", "minimum": 0, "description": "Only search entries with a seq lower than this. Zero means no bound."},
			"after_seq":  map[string]any{"type": "integer", "minimum": 0, "description": "Only search entries with a seq higher than this. Zero means no bound."},
			"role":       map[string]any{"type": "string", "enum": []string{"user", "assistant", "tool"}, "description": "Only hits from this speaker. Empty means all."},
		},
	}
}
func (t *RecallArchiveTool) Translate(args map[string]any) (operation.Spec, error) {
	regex, _ := args["regex"].(string)
	var entry *int
	if raw, ok := args["entry"]; ok && raw != nil {
		var n int
		switch value := raw.(type) {
		case int:
			n = value
		case int64:
			n = int(value)
		case float64:
			n = int(value)
		default:
			return operation.Spec{}, fmt.Errorf("entry must be a number")
		}
		if n < 0 {
			return operation.Spec{}, fmt.Errorf("entry must be zero or more")
		}
		entry = &n
	}
	session, _ := args["session"].(string)
	session = strings.TrimSpace(session)
	// A bare call rides the related-memory block: its top match is already
	// named, so recall opens it directly instead of the model re-typing the
	// session id and entry number from the block's text.
	if strings.TrimSpace(regex) == "" && entry == nil && session == "" {
		if sID, entryIndex, hasEntry, ok := compaction.RecallSuggestion(); ok {
			session = sID
			if hasEntry {
				n := entryIndex
				entry = &n
			}
		}
	}
	if strings.TrimSpace(regex) == "" && entry == nil {
		if session == "" {
			return operation.Spec{}, fmt.Errorf("pass regex to search, entry to open, or a session to list its memories")
		}
		// A session with no pattern and no entry lists that session's
		// archived memories, one line each, newest first.
		specArgs := map[string]any{"session": session}
		if session != "all" {
			specArgs["list"] = true
		}
		return operation.Spec{Type: "recall", Args: specArgs}, nil
	}
	// entry + session "all" only works as a search: opening entry N needs one
	// archive to count entries in, but a regex names what to look for across
	// all of them, so the pattern wins and the entry number rides along
	// harmlessly instead of refusing the call the model just made.
	if entry != nil && strings.TrimSpace(session) == "all" && strings.TrimSpace(regex) == "" {
		return operation.Spec{}, fmt.Errorf("entry needs one session: pass a session id to open an entry, or search all archives with regex")
	}
	specArgs := map[string]any{"session": session}
	if entry != nil {
		specArgs["entry"] = *entry
	}
	if strings.TrimSpace(regex) != "" {
		specArgs["regex"] = regex
	}
	// Pagination and narrowing ride through only when given, so a bare
	// search keeps the shape it always had.
	if n, ok, err := intArg(args, "skip"); err != nil {
		return operation.Spec{}, err
	} else if ok && n >= 0 {
		specArgs["skip"] = n
	}
	if n, ok, err := intArg(args, "before_seq"); err != nil {
		return operation.Spec{}, err
	} else if ok && n > 0 {
		specArgs["before_seq"] = n
	}
	if n, ok, err := intArg(args, "after_seq"); err != nil {
		return operation.Spec{}, err
	} else if ok && n > 0 {
		specArgs["after_seq"] = n
	}
	if role, _ := args["role"].(string); strings.TrimSpace(role) != "" {
		specArgs["role"] = strings.TrimSpace(role)
	}
	return operation.Spec{Type: "recall", Args: specArgs}, nil
}

// intArg reads one optional non-negative integer argument, accepting the
// number shapes JSON decoding produces. ok reports whether it was present.
func intArg(args map[string]any, name string) (int, bool, error) {
	raw, ok := args[name]
	if !ok || raw == nil {
		return 0, false, nil
	}
	var n int
	switch value := raw.(type) {
	case int:
		n = value
	case int64:
		n = int(value)
	case float64:
		n = int(value)
	default:
		return 0, false, fmt.Errorf("%s must be a number", name)
	}
	if n < 0 {
		return 0, false, fmt.Errorf("%s must be zero or more", name)
	}
	return n, true, nil
}
func (t *RecallArchiveTool) TranslateResult(op operation.Operation) string { return op.Output }
func (t *RecallArchiveTool) Run(spec operation.Spec) (string, error) {
	dir, _ := spec.Args["archive_dir"].(string)
	session, _ := spec.Args["session"].(string)
	if strings.TrimSpace(session) == "" {
		session, _ = spec.Args["session_id"].(string)
	}
	if strings.TrimSpace(session) == "" {
		session = "default"
	}
	if session == "all" {
		regex, _ := spec.Args["regex"].(string)
		if strings.TrimSpace(regex) != "" {
			return compaction.SearchAllArchives(dir, regex)
		}
		if raw, ok := spec.Args["entry"]; ok && raw != nil {
			return "", fmt.Errorf("entry needs one session: pass a session id to open an entry, or search all archives with regex")
		}
		return compaction.ListArchives(dir)
	}
	if _, ok := spec.Args["list"]; ok {
		return compaction.ListSessionMemories(dir, session)
	}
	if raw, ok := spec.Args["entry"]; ok && raw != nil {
		var entry int
		switch value := raw.(type) {
		case int:
			entry = value
		case int64:
			entry = int(value)
		case float64:
			entry = int(value)
		default:
			return "", fmt.Errorf("entry must be a number")
		}
		return compaction.OpenArchive(dir, session, entry)
	}
	regex, _ := spec.Args["regex"].(string)
	if strings.TrimSpace(regex) == "" {
		return "", fmt.Errorf("pass regex to search or entry to open")
	}
	var opts compaction.RecallOptions
	opts.Skip, _ = spec.Args["skip"].(int)
	opts.BeforeSeq, _ = spec.Args["before_seq"].(int)
	opts.AfterSeq, _ = spec.Args["after_seq"].(int)
	opts.Role, _ = spec.Args["role"].(string)
	return compaction.SearchArchive(dir, session, regex, opts)
}
