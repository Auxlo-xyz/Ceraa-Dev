package coordinator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// December bug #4 (Trey, 2026-12-01 ~10:20 WAT): repeatNotice and
// offloadNotice point at /tool-output/ paths that resolve only inside the
// container that wrote them. A session resumed in a fresh container kept
// quoting a path whose next read turned into ENOENT (msg[2] of
// run_1796048100560161515), and alreadySent collapsed a 1283-byte repeat
// mid-run on top of it. The load now marks the dead pointers instead of
// spending a round trip on the read that discovers them, and the collapse
// floor sits at 4096 so small repeats stay in context.
func TestStaleToolOutputPointersAreAnnotatedOnLoad(t *testing.T) {
	live := filepath.Join(t.TempDir(), "tool-output", "run_1", "a.txt")
	if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("still here"), 0o600); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(t.TempDir(), "tool-output", "run_1", "b.txt")

	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleTool, ToolCallID: "c1", ToolResultPresent: true,
			ToolResult: "Identical to a tool result earlier in this run (1769 bytes); not repeated. Full content: " + dead},
		{Role: llm.RoleTool, ToolCallID: "c2", ToolResultPresent: true,
			ToolResult: "Large tool output saved to " + live + " (4096 bytes). It is greppable from bash."},
		{Role: llm.RoleAssistant, Content: "the earlier output was saved to " + dead},
	}}
	before := sess.Messages[0].ToolResult
	note := staleToolOutputPointerNote(sess)
	if !strings.Contains(note, dead) {
		t.Fatalf("dead pointer not named in note: %q", note)
	}
	if strings.Contains(note, live) {
		t.Fatalf("a pointer whose file still exists was named: %q", note)
	}
	// Append-only: history bytes never change, so the cached prefix
	// survives; the note rides as a new tail message instead.
	if sess.Messages[0].ToolResult != before {
		t.Fatalf("history was rewritten: %q", sess.Messages[0].ToolResult)
	}
	// Once the note is in history, it is not repeated.
	sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + note})
	if again := staleToolOutputPointerNote(sess); again != "" {
		t.Fatalf("note repeated: %q", again)
	}
}

func TestRepeatCollapseFloor(t *testing.T) {
	runner := &Runner{}
	small := strings.Repeat("x", 4095)
	if runner.alreadySent(small) || runner.alreadySent(small) {
		t.Fatal("a repeat under the floor collapsed")
	}
	big := strings.Repeat("x", 4096)
	if runner.alreadySent(big) {
		t.Fatal("a first sight of a result at the floor collapsed")
	}
	if !runner.alreadySent(big) {
		t.Fatal("the same result again did not collapse")
	}
}
