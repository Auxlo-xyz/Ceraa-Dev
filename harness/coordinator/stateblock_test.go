package coordinator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/sessionstore"
)

func stateOp(tool, status string, args, spec map[string]any, errText string) sessionstore.Operation {
	return sessionstore.Operation{
		ID: tool + status, Tool: tool, Status: sessionstore.OperationStatus(status),
		Args: args, SpecArgs: spec, Error: errText,
	}
}

func TestRenderStateBlockFromOperationLog(t *testing.T) {
	sess := &sessionstore.Session{Operations: []sessionstore.Operation{
		stateOp("read", "completed", map[string]any{"path": "a.go"}, nil, ""),
		stateOp("edit", "completed", map[string]any{"path": "b.go"}, nil, ""),
		stateOp("edit", "failed", map[string]any{"path": "c.go"}, nil, "old_text not found\nmore"),
		stateOp("bash", "failed", map[string]any{"summary": "Running compaction tests"},
			map[string]any{"command": "go test ./harness/compaction/"}, "FAIL TestX\ntrace"),
		stateOp("bash", "running", map[string]any{"summary": "Building"}, nil, ""),
	}}
	block := renderStateBlock("", sess)
	for _, want := range []string{
		"Where things stand right now:",
		"Files changed recently: b.go", "Files read recently: a.go",
		"The last check (Running compaction tests) failed: FAIL TestX",
		"Recent failures: bash: FAIL TestX; edit: old_text not found",
		"Still running: bash",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("block missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "c.go") {
		t.Fatalf("failed edit counted as edited:\n%s", block)
	}
	for _, jargon := range []string{"<state>", "Harness-recorded", "not recollection", "edited:", "check:"} {
		if strings.Contains(block, jargon) {
			t.Fatalf("block carries machinery wording %q:\n%s", jargon, block)
		}
	}
	if len(block) > stateBlockCap {
		t.Fatalf("block over cap: %d", len(block))
	}
}

func TestRenderStateBlockEmptyWhenNothingRecorded(t *testing.T) {
	if got := renderStateBlock("", &sessionstore.Session{}); got != "" {
		t.Fatalf("empty session rendered %q", got)
	}
	if got := renderStateBlock(t.TempDir(), &sessionstore.Session{}); got != "" {
		t.Fatalf("non-git dir rendered %q", got)
	}
}

func TestGitStateLine(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	if line := gitStateLine(dir); !strings.Contains(line, "On branch main at commit ") ||
		!strings.Contains(line, "no uncommitted changes") {
		t.Fatalf("clean line: %q", line)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	line := gitStateLine(dir)
	for _, want := range []string{"2 files changed", "1 of them is new", "the changes so far:"} {
		if !strings.Contains(line, want) {
			t.Fatalf("dirty line missing %q: %q", want, line)
		}
	}
}

func TestStateTailDedupesAndOwnerOnly(t *testing.T) {
	r := &Runner{}
	sess := &sessionstore.Session{
		Scope: "owner",
		Operations: []sessionstore.Operation{
			stateOp("edit", "completed", map[string]any{"path": "b.go"}, nil, ""),
		},
	}
	r.refreshStateTail(sess)
	if len(r.promptTailItems()) != 1 {
		t.Fatalf("first refresh should ride, got %d", len(r.promptTailItems()))
	}
	r.refreshStateTail(sess)
	if len(r.promptTailItems()) != 1 {
		t.Fatal("unchanged state should ride every request (ephemeral tail)")
	}
	sess.Operations = append(sess.Operations,
		stateOp("read", "completed", map[string]any{"path": "a.go"}, nil, ""))
	r.refreshStateTail(sess)
	if len(r.promptTailItems()) != 1 {
		t.Fatal("changed state should ride immediately")
	}
	group := &sessionstore.Session{
		Scope:      "telegram-group:1",
		Operations: sess.Operations,
	}
	r.refreshStateTail(group)
	if len(r.promptTailItems()) != 0 {
		t.Fatal("group scope must not see operator state")
	}
}
