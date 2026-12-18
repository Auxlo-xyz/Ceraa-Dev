package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"ceraa/internal/logger"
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
	if clean != "verifying the sheet fix +3 -1 · 🕐 4s" {
		t.Fatalf("clean line = %q", clean)
	}
	if strings.Contains(clean, "go test") {
		t.Fatal("clean line leaked the raw command")
	}
	dev := formatToolActivityMode(tools, true)
	if !strings.HasPrefix(dev, "verifying the sheet fix\n") || !strings.Contains(dev, "go test ./internal/miniapp/") {
		t.Fatalf("dev line = %q, want summary headline over raw", dev)
	}
	// Missing summary falls back to a generic action label in clean mode:
	// never blank, and never the raw command clean mode exists to hide.
	tools[0].summary = ""
	got := formatToolActivityMode(tools, false)
	if got != "running a command +3 -1 · 🕐 4s" {
		t.Fatalf("clean fallback line = %q", got)
	}
	if strings.Contains(got, "go test") {
		t.Fatal("clean fallback leaked the raw command")
	}
	// Dev fallback is unchanged: the raw line, no headline.
	if dev := formatToolActivityMode(tools, true); !strings.Contains(dev, "go test ./internal/miniapp/") {
		t.Fatalf("dev fallback line = %q", dev)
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

// Only an actual flip bumps the generation runs carry into the coordinator;
// re-applying the same value must not unfreeze every session again.
func TestDevModeGenerationBumpsOnlyOnFlip(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	if got := defaultState.devModeGeneration(); got != 0 {
		t.Fatalf("initial generation = %d", got)
	}
	if err := applyWebSettings(map[string]any{"dev_mode": false}); err != nil {
		t.Fatal(err)
	}
	if got := defaultState.devModeGeneration(); got != 0 {
		t.Fatalf("setting the already-default value bumped generation to %d", got)
	}
	if err := applyWebSettings(map[string]any{"dev_mode": true}); err != nil {
		t.Fatal(err)
	}
	if got := defaultState.devModeGeneration(); got != 1 {
		t.Fatalf("flip on generation = %d, want 1", got)
	}
	if err := applyWebSettings(map[string]any{"dev_mode": true}); err != nil {
		t.Fatal(err)
	}
	if got := defaultState.devModeGeneration(); got != 1 {
		t.Fatalf("re-applying same value bumped generation to %d", got)
	}
	if err := applyWebSettings(map[string]any{"dev_mode": false}); err != nil {
		t.Fatal(err)
	}
	if got := defaultState.devModeGeneration(); got != 2 {
		t.Fatalf("flip back generation = %d, want 2", got)
	}
	reloaded := loadBridgeStateFromFile(defaultState.path)
	if reloaded.devModeGeneration() != 2 {
		t.Fatal("generation did not survive reload")
	}
}

// captureRendererMessages points the Bot API at a local server and records
// every created message text, rich or plain.
func captureRendererMessages(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	created := make([]string, 0)
	nextID := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		text, _ := body["text"].(string)
		if rich, ok := body["rich_message"].(map[string]any); ok {
			text, _ = rich["markdown"].(string)
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] {
		case "sendRichMessage", "sendMessage":
			nextID++
			created = append(created, text)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, 100+nextID)))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	t.Cleanup(server.Close)
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	t.Cleanup(func() { telegramAPIBase = oldBase })
	return &created
}

// Clean mode hides thoughts, not prose. Interim sentences whose preview
// bubble never opened used to fold into the hidden thought at the tool
// boundary and vanish, leaving only summary tool lines.
func TestCleanModeShowsInterimProsePreview(t *testing.T) {
	created := captureRendererMessages(t)
	renderer := &runRenderer{token: "token", chatID: 42, devMode: false}
	renderer.reasoning("secret reasoning")
	renderer.content("The export refused the live WAL. Checking how the daemon serves it instead.")
	renderer.markReasoningOnly()

	if renderer.thoughtID != 0 {
		t.Fatal("clean mode opened a thought message")
	}
	if strings.Contains(renderer.thought, "export refused") {
		t.Fatalf("interim prose folded into the hidden thought: %q", renderer.thought)
	}
	found := false
	for _, text := range *created {
		if strings.Contains(text, "The export refused the live WAL.") {
			found = true
		}
		if strings.Contains(text, "secret reasoning") {
			t.Fatalf("clean mode published reasoning: %q", text)
		}
	}
	if !found {
		t.Fatalf("clean mode never published the prose preview: %q", *created)
	}
}

// Dev mode keeps the old fold: content-channel text at a tool boundary
// extends the thought block instead of opening a prose bubble.
func TestDevModeStillFoldsInterimProseIntoThought(t *testing.T) {
	created := captureRendererMessages(t)
	renderer := &runRenderer{token: "token", chatID: 42, devMode: true}
	renderer.reasoning("The first attempt failed.")
	renderer.content(" A retry should be much faster.")
	renderer.markReasoningOnly()

	if !strings.Contains(renderer.thought, "A retry should be much faster.") {
		t.Fatalf("dev thought lost the folded prose: %q", renderer.thought)
	}
	for _, text := range *created {
		if strings.TrimSpace(text) == "A retry should be much faster." {
			t.Fatal("dev mode published the folded prose as its own bubble")
		}
	}
}

// Groups are always clean, and clean includes prose previews.
func TestGroupCleanModeShowsInterimProsePreview(t *testing.T) {
	created := captureRendererMessages(t)
	renderer := &runRenderer{token: "token", chatID: -100123, devMode: false}
	renderer.content("Checking the session store now. The bundle comes next.")
	renderer.markReasoningOnly()

	found := false
	for _, text := range *created {
		if strings.Contains(text, "Checking the session store now.") {
			found = true
		}
	}
	if !found {
		t.Fatalf("group clean mode never published the prose preview: %q", *created)
	}
}

// A published preview leaves exactly one line in ceraa.log, carrying
// length and hash but never the preview text: the log must not become
// a second transcript. Streaming edits and repeat finalisation add
// nothing.
func TestAnswerPreviewLoggedOnceRedacted(t *testing.T) {
	captureRendererMessages(t)
	readLog := func() string {
		t.Helper()
		if err := logger.Flush(); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(logger.Get().Path())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	count := func(marker string) int {
		n := 0
		for _, line := range strings.Split(readLog(), "\n") {
			if strings.Contains(line, "Telegram answer preview published") && strings.Contains(line, marker) {
				n++
			}
		}
		return n
	}

	clean := &runRenderer{token: "token", chatID: 42, devMode: false, sessionID: "sess-preview-log"}
	clean.content("PreviewLogCleanMarker checking the store.\nSecond line with ghp_1234567890abcdefghij1234567890abcd inside.")
	clean.markReasoningOnly()
	clean.markReasoningOnly()
	if got := count("session=sess-preview-log"); got != 1 {
		t.Fatalf("clean preview logged %d times, want 1", got)
	}
	logged := readLog()
	if strings.Contains(logged, "ghp_1234567890abcdefghij1234567890abcd") {
		t.Fatal("preview log leaked a secret-shaped value")
	}
	if strings.Contains(logged, "PreviewLogCleanMarker") {
		t.Fatal("preview log carries transcript text")
	}
	for _, want := range []string{
		"Telegram answer preview published session=sess-preview-log chat=private mode=clean chars=",
		"texthash=",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("preview log missing %q", want)
		}
	}

	dev := &runRenderer{token: "token", chatID: -100123, devMode: true, sessionID: "sess-preview-dev"}
	dev.content("PreviewLogDevMarker folded into the thought.")
	dev.markReasoningOnly()
	if got := count("session=sess-preview-dev"); got != 1 {
		t.Fatalf("dev folded preview logged %d times, want 1", got)
	}
	if !strings.Contains(readLog(), "session=sess-preview-dev chat=group mode=dev") {
		t.Fatal("dev preview log line missing session, chat, or mode")
	}

	kept := &runRenderer{token: "token", chatID: 42, devMode: false, sessionID: "sess-preview-kept", messageID: 555}
	kept.content("PreviewLogKeptMarker already on screen.")
	kept.markReasoningOnly()
	kept.endAnswerBlock()
	if got := count("session=sess-preview-kept"); got != 1 {
		t.Fatalf("kept preview logged %d times, want 1", got)
	}
}

func TestCleanSummaryMarksGoneAndAcronymsKept(t *testing.T) {
	tools := []toolActivity{
		{name: "bash", status: "🔄", summary: "Listing the workspace"},
		{name: "bash", status: "✕", summary: "Checking WAL records"},
		{name: "bash", status: "✓", summary: "Calling API endpoints"},
	}
	got := formatToolActivityMode(tools, false)
	want := "listing the workspace\n\nchecking WAL records (failed)\n\ncalling API endpoints"
	if got != want {
		t.Fatalf("clean trail = %q, want %q", got, want)
	}
	for _, mark := range []string{"…", "✓", "✕"} {
		if strings.Contains(got, mark) {
			t.Fatalf("clean trail still carries mark %q: %q", mark, got)
		}
	}
}
