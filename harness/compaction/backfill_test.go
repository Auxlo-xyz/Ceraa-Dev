package compaction

import (
	"context"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func TestBackfillDryRunEstimateAndIdempotentRerun(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	id := uniqueMemoryID()
	saveTestSession(t, dir, id, []sessionstore.Message{
		{Role: llm.RoleUser, Content: "I prefer blue accents, always"},
		{Role: llm.RoleAssistant, Content: "Noted."},
	})
	// A fold whose discarded extract passes the old 4 KB cap.
	var discarded []sessionstore.Message
	for i := 0; i < 200; i++ {
		discarded = append(discarded, sessionstore.Message{
			Role:    llm.RoleUser,
			Content: strings.Repeat("streamleap cutover detail ", 8),
		})
	}
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	c.storeMemory(id, MemoryEntry{
		Seq: 1, At: time.Now(), Memory: "## Objective\nstreamleap cutover",
		Discarded: discarded,
	})

	settings := extractTestSettings(dir)
	calls := 0
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		calls++
		return []ExtractedClaim{{Type: "preference", Text: "Prefers blue accents.", Confidence: "high"}}, 0, nil
	}

	dry, err := Backfill(context.Background(), dir, BackfillOptions{DryRun: true, Extract: extract, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deltas != 1 || dry.EstimatedTokens <= 0 || dry.ExtractsRebuilt != 1 || calls != 0 {
		t.Fatalf("dry run = %+v calls=%d", dry, calls)
	}
	if wm := loadExtractWatermark(dir, id); wm.Messages != 0 {
		t.Fatalf("dry run stamped a watermark: %+v", wm)
	}

	real, err := Backfill(context.Background(), dir, BackfillOptions{Extract: extract, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	if real.ClaimsWritten != 1 || calls != 1 {
		t.Fatalf("real run = %+v calls=%d", real, calls)
	}
	idx, ok := readMemoryIndex(dir, id)
	if !ok || len(idx.Entries) == 0 || len(idx.Entries[0].Discarded) <= 4096 {
		t.Fatalf("rebuilt extract not past 4 KB: ok=%v entries=%+v", ok, idx.Entries)
	}

	again, err := Backfill(context.Background(), dir, BackfillOptions{Extract: extract, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	if again.Deltas != 0 || again.ClaimsWritten != 0 || calls != 1 {
		t.Fatalf("rerun not idempotent: %+v calls=%d", again, calls)
	}
}
