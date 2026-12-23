package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func TestNoteLearnerDeterministicExtractsDurableSectionsOnly(t *testing.T) {
	t.Setenv("CERAA_NOTE_LEARNER", "")
	t.Setenv("CERAA_NOTE_LEARNER_MODEL", "")
	t.Setenv("CERAA_PROPOSER_MODEL", "")

	notesDir := t.TempDir()
	hook := NoteLearner(NoteLearnConfig{
		NotesDir: notesDir,
		WorkDir:  "/workspace/ceraa/workspace/audio-lab",
	})

	memory := `## Goal
Fix WAV export clipping in the browser encoder.

## Done so far
- Edited exporter.ts three times.

## What went wrong
- bun test failed until NODE_OPTIONS=--experimental-strip-types was set.
- None.

## Files that matter
Files touched, from the record:
- src/exporter.ts (read)
…and 3 more

## Decisions
- Encode PCM as 16-bit signed LE instead of float32 for Safari compatibility.

## Next
- Open pull request.

## Lessons
- Keep audio resampling deterministic in workers to match golden fixtures.`

	hook(context.Background(), "cli-1", nil, memory)

	notePath := filepath.Join(notesDir, "audio-lab.md")
	raw, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatalf("expected note written at %s: %v", notePath, err)
	}
	text := string(raw)
	if !strings.Contains(text, "Encode PCM as 16-bit signed LE") {
		t.Errorf("missing durable decision:\n%s", text)
	}
	if !strings.Contains(text, "NODE_OPTIONS=--experimental-strip-types") {
		t.Errorf("missing error fix:\n%s", text)
	}
	if !strings.Contains(text, "Keep audio resampling deterministic") {
		t.Errorf("missing design lesson:\n%s", text)
	}
	if strings.Contains(text, "Open pull request") || strings.Contains(text, "Edited exporter.ts") || strings.Contains(text, "src/exporter.ts (read)") {
		t.Errorf("transient progress/next-step/recorded-log leaked into note:\n%s", text)
	}
}

func TestNoteLearnerWithConfiguredLLMRunsAsyncAndMerges(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		payload := map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{
					"content": `{"about":"Deploy notes","tags":["wrangler"],"decisions":["Use D1 for structured data"],"facts":["Run bun install inside subproject before wrangler deploy"]}`,
				},
			}},
		}
		encoded, _ := json.Marshal(payload)
		_, _ = w.Write([]byte("data: " + string(encoded) + "\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	notesDir := t.TempDir()
	t.Setenv("CERAA_NOTE_LEARNER_URL", server.URL)
	t.Setenv("CERAA_NOTE_LEARNER_MODEL", "mini")
	t.Setenv("CERAA_NOTE_LEARNER_KEY", "test-key")

	hook := NoteLearner(NoteLearnConfig{
		Main:     llm.FromProvider(server.URL, "test-key", "mini"),
		NotesDir: notesDir,
		WorkDir:  "/workspace/ceraa/workspace/streamleap",
	})

	discarded := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "deploy the worker"},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "1", Name: "bash", Args: `{"command":"bun install && wrangler deploy"}`}}},
	}
	hook(context.Background(), "tg-1", discarded, "## Goal\nDeploy\n## What went wrong\nNone.")

	notePath := filepath.Join(notesDir, "streamleap.md")
	deadline := time.Now().Add(3 * time.Second)
	var text string
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(notePath); err == nil {
			text = string(raw)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if text == "" {
		t.Fatalf("async LLM note learner never wrote %s", notePath)
	}
	if !strings.Contains(text, "Use D1 for structured data") || !strings.Contains(text, "Run bun install inside subproject before wrangler deploy") {
		t.Fatalf("LLM distilled note missing expected entries:\n%s", text)
	}
}

// A stored summary with the legacy headings extracts the same way, and
// its recorded-files list stays out of the note.
func TestExtractDeterministicMemoryNotesReadsLegacyHeadings(t *testing.T) {
	memory := "## Objective\nFix the exporter.\n\n## Errors & Fixes\n- Set NODE_OPTIONS first.\n\n" +
		"## Relevant Files\nRecorded (tool log, not recollection):\n- src/exporter.ts (read)\n…2 more recorded files elided\n\n" +
		"## Decisions\n- Encode PCM as 16-bit signed LE.\n\n## Design Lessons Learnt\n- Keep resampling deterministic.\n"
	update := extractDeterministicMemoryNotes(memory, "/workspace/audio-lab")
	if update.About != "Fix the exporter." {
		t.Errorf("about = %q, want the legacy objective", update.About)
	}
	joined := strings.Join(append(update.Decisions, update.Facts...), "\n")
	for _, want := range []string{"NODE_OPTIONS", "16-bit signed LE", "resampling deterministic"} {
		if !strings.Contains(joined, want) {
			t.Errorf("legacy extraction missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "exporter.ts") {
		t.Errorf("recorded-files list leaked into the note:\n%s", joined)
	}
}
