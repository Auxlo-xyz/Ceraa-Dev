package telegram

import (
	"strings"
	"testing"
)

func TestDevModeTogglePersistsThroughSettings(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	if defaultState.devModeEnabled() {
		t.Fatal("clean mode must be the default, nil meaning off")
	}
	if err := applyWebSettings(map[string]any{"dev_mode": true}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !defaultState.devModeEnabled() {
		t.Fatal("the toggle did not take effect")
	}
	reloaded := loadBridgeStateFromFile(defaultState.path)
	if !reloaded.devModeEnabled() {
		t.Fatal("the toggle did not survive a reload")
	}
	if err := applyWebSettings(map[string]any{"dev_mode": "yes"}); err == nil {
		t.Fatal("a non-bool dev_mode was accepted")
	}
}

func TestCleanAndDevToolLineShapes(t *testing.T) {
	tools := []toolActivity{{
		name: "bash", status: "✓", label: "Run command",
		detail: "go test ./internal/miniapp/", summary: "Verifying the sheet fix",
		counts: "+3 -1", elapsed: "4s",
	}}
	clean := formatToolActivityMode(tools, false)
	if clean != "✓ Verifying the sheet fix +3 -1 · 🕐 4s" {
		t.Fatalf("clean line = %q", clean)
	}
	if strings.Contains(clean, "go test") {
		t.Fatal("clean line leaked the raw command")
	}
	dev := formatToolActivityMode(tools, true)
	if !strings.HasPrefix(dev, "Verifying the sheet fix\n") || !strings.Contains(dev, "go test ./internal/miniapp/") {
		t.Fatalf("dev line = %q, want summary headline over raw", dev)
	}
	// Missing summary falls back to the template line, never blank.
	tools[0].summary = ""
	if got := formatToolActivityMode(tools, false); !strings.Contains(got, "go test") {
		t.Fatalf("fallback line = %q", got)
	}
}

func TestCleanModeHidesThoughtsAndCompaction(t *testing.T) {
	renderer := &runRenderer{chatID: 42, devMode: false}
	renderer.reasoning("secret reasoning")
	if renderer.thoughtID != 0 {
		t.Fatal("clean mode opened a thought message")
	}
	if renderer.thought == "" {
		t.Fatal("clean mode should still accumulate reasoning for bookkeeping")
	}
	renderer.tool("compaction", toolLine{text: "⚡ Compacting context...", kind: "compaction"})
	if len(renderer.tools) != 0 {
		t.Fatal("clean mode rendered a compaction notice")
	}
	renderer.tool("retry", toolLine{text: "⏳ Upstream error, retrying (1) in 2s: boom", kind: "retry"})
	if len(renderer.tools) != 1 || strings.Contains(formatToolActivityMode(renderer.tools, false), "boom") {
		t.Fatalf("clean retry line = %+v", renderer.tools)
	}
}

func TestGroupForcesCleanMode(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	if err := defaultState.setDevMode(true); err != nil {
		t.Fatal(err)
	}
	group := newRunRenderer("token", -100123)
	defer group.close()
	if group.devMode {
		t.Fatal("group renderer must force clean mode")
	}
	private := newRunRenderer("token", 42)
	defer private.close()
	if !private.devMode {
		t.Fatal("private renderer should honour the toggle")
	}
}
