package compaction

import (
	"context"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func gatedSettings(dir string) ExtractSettings {
	s := extractTestSettings(dir)
	s.MinDeltaTokens = 2000
	s.FlushMinTokens = 600
	s.Cooldown = 90 * time.Second
	s.Trigger = "batch"
	return s
}

func bigDelta(userText string, turns int) []sessionstore.Message {
	var msgs []sessionstore.Message
	for i := 0; i < turns; i++ {
		msgs = append(msgs,
			sessionstore.Message{Role: llm.RoleUser, Content: userText + strings.Repeat(" detail", 40)},
			sessionstore.Message{Role: llm.RoleAssistant, Content: "Understood, continuing with the plan as discussed."})
	}
	return msgs
}

func TestExtractVolumeGateParksSmallDelta(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "ses-gate", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "I prefer dark themes, always"},
	}}
	calls := 0
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		calls++
		return nil, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, gatedSettings(dir))
	if err != nil || res.Skipped != "gate" || calls != 0 || res.Watermark != 0 {
		t.Fatalf("small delta not parked: %+v calls=%d %v", res, calls, err)
	}
	// Idle flush floor is lower but still a floor.
	s := gatedSettings(dir)
	s.Trigger = "idle"
	res, _ = ExtractSessionDelta(context.Background(), dir, sess, extract, s)
	if res.Skipped != "gate" || calls != 0 {
		t.Fatalf("tiny idle flush ran: %+v calls=%d", res, calls)
	}
}

func TestExtractCorrectionFastBatchAndIdleFlush(t *testing.T) {
	dir := t.TempDir()
	// Correction at half volume fires without waiting for full batch.
	sess := &sessionstore.Session{ID: "ses-fast", Messages: bigDelta("Actually never use tabs, always spaces.", 12)}
	calls := 0
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		calls++
		return nil, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, gatedSettings(dir))
	if err != nil || calls != 1 || res.Skipped != "" {
		t.Fatalf("correction fast batch: %+v calls=%d %v", res, calls, err)
	}
	// Idle flush at flush floor fires for ordinary signal.
	dir2 := t.TempDir()
	sess2 := &sessionstore.Session{ID: "ses-flush", Messages: bigDelta("We decided the deadline approach for the project.", 7)}
	s := gatedSettings(dir2)
	s.Trigger = "idle"
	res, err = ExtractSessionDelta(context.Background(), dir2, sess2, extract, s)
	if err != nil || calls != 2 || res.Skipped != "" {
		t.Fatalf("idle flush: %+v calls=%d %v", res, calls, err)
	}
}

func TestExtractBudgetReserveProtectsCorrections(t *testing.T) {
	dir := t.TempDir()
	// Spend 85% of the day: ordinary batches are locked out of the
	// reserve, corrections still run.
	saveExtractBudget(dir, extractBudget{
		Date:     time.Now().Format(time.DateOnly),
		Total:    85000,
		Sessions: map[string]int{},
	})
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		return nil, 0, nil
	}
	s := extractTestSettings(dir)
	s.DailyTokens = 100000
	ordinary := &sessionstore.Session{ID: "ses-ord", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "We decided the deadline is Friday"},
	}}
	res, _ := ExtractSessionDelta(context.Background(), dir, ordinary, extract, s)
	if res.Skipped != "budget" {
		t.Fatalf("ordinary batch spent the reserve: %+v", res)
	}
	correction := &sessionstore.Session{ID: "ses-corr", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "Actually never ship on Fridays, remember that"},
	}}
	res, _ = ExtractSessionDelta(context.Background(), dir, correction, extract, s)
	if res.Skipped == "budget" {
		t.Fatalf("correction starved by reserve: %+v", res)
	}
}

func TestCondenseStripsToolPayloadsToStubs(t *testing.T) {
	delta := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "remember I prefer compact output"},
		{Role: llm.RoleTool, ToolName: "read", ToolResult: strings.Repeat("secret file body line\n", 200)},
		{Role: llm.RoleTool, ToolName: "bash", ToolResult: "Error: build failed at link step\n" + strings.Repeat("trace\n", 100)},
	}
	out := condenseDelta(delta)
	if strings.Contains(out, "secret file body") || strings.Contains(out, "trace") {
		t.Fatalf("tool payload reached extractor:\n%s", out)
	}
	if !strings.Contains(out, "[tool:read ok lines=") || !strings.Contains(out, "[tool:bash error lines=") ||
		!strings.Contains(out, "tool-error: Error: build failed") {
		t.Fatalf("stubs missing:\n%s", out)
	}
}
