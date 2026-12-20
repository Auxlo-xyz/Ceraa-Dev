package tool

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"ceraa/harness/operation"
)

func TestPlanModeAllowed(t *testing.T) {
	for _, name := range []string{"read", "webfetch", "websearch", "recall", "get_goal", "goal", "question"} {
		if !PlanModeAllowed(name, nil) {
			t.Errorf("%s refused in plan mode", name)
		}
	}
	for _, name := range []string{"bash", "write", "edit_line", "send_media", "subagent", "research", "forget", "create_goal", "update_goal", "run_command_with_secret", "tg_react", "unknown_tool", "mcp.tool"} {
		if PlanModeAllowed(name, nil) {
			t.Errorf("%s allowed in plan mode", name)
		}
	}
	if !PlanModeAllowed("schedule", map[string]any{"action": "list"}) || PlanModeAllowed("schedule", map[string]any{"action": "create"}) {
		t.Error("schedule list/create gate wrong")
	}
	if PlanModeAllowed("goal", map[string]any{"objective": "x"}) || PlanModeAllowed("goal", map[string]any{"plan": "- x"}) || PlanModeAllowed("goal", map[string]any{"status": "completed", "reason": "done"}) {
		t.Error("goal mutation allowed in plan mode")
	}
	if PlanModeAllowed("one", map[string]any{"op": "run"}) || PlanModeAllowed("mcp_use", map[string]any{"action": "call"}) {
		t.Error("one/mcp_use mutation allowed in plan mode")
	}
}

type fakeSender struct{ sent string }

func (f *fakeSender) SendMedia(_ context.Context, path, _ string, _ MediaKind) (string, error) {
	f.sent = path
	return "sent", nil
}

func TestSendMediaRootsAndSize(t *testing.T) {
	root := t.TempDir()
	sender := &fakeSender{}
	tool := &SendMediaTool{Sender: sender}
	run := func(path string) error {
		_, err := tool.RunContext(context.Background(), operation.Spec{Type: "send_media", Args: map[string]any{"path": path, "workdir": root}})
		return err
	}
	env := filepath.Join(root, ".env")
	if err := os.WriteFile(env, []byte("TOKEN=abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(env); err == nil {
		t.Fatal("sent .env")
	}
	if err := run("/etc/hostname"); err == nil {
		t.Fatal("sent file outside roots")
	}
	big := filepath.Join(root, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxMediaBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := run(big); err == nil {
		t.Fatal("sent oversize file")
	}
	ok := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(ok, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(ok); err != nil {
		t.Fatalf("refused in-root file: %v", err)
	}
}
