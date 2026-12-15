package tool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/compaction"
	"ceraa/harness/operation"
)

func writeTestMemory(t *testing.T, dir, session string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"session_id": session,
		"entries": []any{map[string]any{
			"seq":     10,
			"summary": "## Objective\nFix the index.",
			"discarded": []any{map[string]any{
				"role": "tool", "tool_call_id": "c1", "tool_name": "read",
				"tool_result": "the index is a map",
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecallMemoryNeedsAPatternOrAnEntry(t *testing.T) {
	tool := &RecallMemoryTool{}
	// Empty arguments are the bare call: translation marks it, and Run
	// refuses it unless the calling session has a block suggestion.
	if spec, err := tool.Translate(map[string]any{}); err != nil || spec.Args["bare"] != true {
		t.Errorf("empty arguments did not translate to the bare call: %+v %v", spec.Args, err)
	}
	if _, err := tool.Translate(map[string]any{"entry": -1}); err == nil {
		t.Error("a negative entry was accepted")
	}
	if _, err := tool.Translate(map[string]any{"entry": "first"}); err == nil {
		t.Error("a non-numeric entry was accepted")
	}
	spec, err := tool.Translate(map[string]any{"regex": "panic", "session": "ses"})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Type != "recall" || spec.Args["regex"] != "panic" || spec.Args["session"] != "ses" {
		t.Errorf("unexpected spec: %+v", spec)
	}
	spec, err = tool.Translate(map[string]any{"entry": 2.0})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Args["entry"] != 2 {
		t.Errorf("a float entry did not survive: %+v", spec.Args)
	}
}

func TestRecallMemoryRunSearchesAndOpens(t *testing.T) {
	dir := t.TempDir()
	writeTestMemory(t, dir, "ses")
	tool := &RecallMemoryTool{}
	out, err := tool.Run(operation.Spec{Type: "recall", Args: map[string]any{
		"memory_dir": dir, "session_id": "ses", "regex": "map",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "entry 0") {
		t.Errorf("search missed the stored message: %q", out)
	}
	out, err = tool.Run(operation.Spec{Type: "recall", Args: map[string]any{
		"memory_dir": dir, "session_id": "ses", "entry": 0,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "the index is a map") {
		t.Errorf("open missed the stored message: %q", out)
	}
}

func TestRecallMemoryRunFallsBackToTheCallingSession(t *testing.T) {
	dir := t.TempDir()
	writeTestMemory(t, dir, "ses")
	tool := &RecallMemoryTool{}
	out, err := tool.Run(operation.Spec{Type: "recall", Args: map[string]any{
		"memory_dir": dir, "session_id": "ses", "regex": "map",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "No compactions stored") {
		t.Errorf("the injected session was not used: %q", out)
	}
}

func TestRecallMemoryAllSessionsListAndSearch(t *testing.T) {
	tool := &RecallMemoryTool{}
	if _, err := tool.Translate(map[string]any{"session": "all"}); err != nil {
		t.Errorf("the all-session list mode was refused: %v", err)
	}
	if _, err := tool.Translate(map[string]any{"session": "all", "entry": 0}); err == nil {
		t.Error("an entry across all sessions was accepted")
	}
	dir := t.TempDir()
	writeTestMemory(t, dir, "tg-1")
	writeTestMemory(t, dir, "tg-2")
	spec, err := tool.Translate(map[string]any{"session": "all"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["memory_dir"] = dir
	spec.Args["session_id"] = "tg-1"
	out, err := tool.Run(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tg-1") || !strings.Contains(out, "tg-2") {
		t.Errorf("the list is missing sessions: %q", out)
	}
	spec, err = tool.Translate(map[string]any{"session": "all", "regex": "index"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["memory_dir"] = dir
	out, err = tool.Run(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tg-1 entry 0") {
		t.Errorf("the all-sessions search does not name sessions: %q", out)
	}
}

func writeListMemory(t *testing.T, dir, session string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"session_id": session,
		"entries": []any{
			map[string]any{"seq": 10, "summary": "## Objective\nFix the index."},
			map[string]any{"seq": 11, "summary": "## Progress\nShipped the cutover."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecallBareCallRidesTheBlockTopMatch(t *testing.T) {
	compaction.ClearRecallSuggestion("")
	compaction.NoteRecallSuggestion("chat-a", "ses-9", 0, true)
	defer compaction.ClearRecallSuggestion("")
	dir := t.TempDir()
	writeListMemory(t, dir, "ses-9")
	tool := &RecallMemoryTool{}
	spec, err := tool.Translate(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Args["bare"] != true {
		t.Fatalf("bare call did not ride the block's top match: %+v", spec.Args)
	}
	// The runner stamps the calling session after translation; Run
	// resolves the suggestion recorded for that session.
	spec.Args["memory_dir"] = dir
	spec.Args["session_id"] = "chat-a"
	out, err := tool.Run(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "entry 0") || !strings.Contains(out, "Fix the index.") {
		t.Fatalf("bare call did not open the block's top match: %q", out)
	}
}

// A bare recall in a chat whose block never ran must not open another
// chat's match. The suggestion used to be a process-global singleton, so
// whichever chat matched last owned every bare call.
func TestRecallBareCallCannotOpenAnotherChatsMatch(t *testing.T) {
	compaction.ClearRecallSuggestion("")
	compaction.NoteRecallSuggestion("chat-a", "ses-9", 0, true)
	defer compaction.ClearRecallSuggestion("")
	dir := t.TempDir()
	writeListMemory(t, dir, "ses-9")
	tool := &RecallMemoryTool{}
	spec, err := tool.Translate(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["memory_dir"] = dir
	spec.Args["session_id"] = "chat-b"
	if out, err := tool.Run(spec); err == nil {
		t.Fatalf("bare call in chat-b opened chat-a's match: %q", out)
	}
	// No calling session stamped at all resolves nothing either.
	spec2, err := tool.Translate(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	spec2.Args["memory_dir"] = dir
	if out, err := tool.Run(spec2); err == nil {
		t.Fatalf("bare call with no caller opened a match: %q", out)
	}
}

func TestRecallBareCallWithoutAMatchStillFails(t *testing.T) {
	compaction.ClearRecallSuggestion("")
	tool := &RecallMemoryTool{}
	spec, err := tool.Translate(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["memory_dir"] = t.TempDir()
	spec.Args["session_id"] = "chat-a"
	if _, err := tool.Run(spec); err == nil {
		t.Error("a bare call with no block suggestion was accepted")
	}
}

func TestRecallSessionWithoutAPatternListsMemories(t *testing.T) {
	tool := &RecallMemoryTool{}
	spec, err := tool.Translate(map[string]any{"session": "tg-x"})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Args["list"] != true || spec.Args["session"] != "tg-x" {
		t.Fatalf("unexpected list spec: %+v", spec.Args)
	}
	dir := t.TempDir()
	writeListMemory(t, dir, "tg-x")
	out, err := tool.Run(operation.Spec{Type: "recall", Args: map[string]any{"memory_dir": dir, "session": "tg-x", "list": true}})
	if err != nil {
		t.Fatal(err)
	}
	first, second := strings.Index(out, "entry 1"), strings.Index(out, "entry 0")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("list is not newest entry first: %q", out)
	}
	if !strings.Contains(out, "entry 1 (seq 11") || !strings.Contains(out, "entry 0 (seq 10") {
		t.Fatalf("list lines lost their entry and seq labels: %q", out)
	}
	if !strings.Contains(out, "Shipped the cutover.") || strings.Contains(out, "Fix the index.") && strings.Index(out, "Fix the index.") < strings.Index(out, "Shipped the cutover.") {
		t.Fatalf("headlines did not follow the newest-first order: %q", out)
	}
}
