package compaction

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

func TestBackfillDryRunEstimateAndIdempotentRerun(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	claimsPath := filepath.Join(dir, "claims.jsonl")
	id := uniqueMemoryID()
	saveTestSession(t, dir, id, []sessionstore.Message{
		{Role: llm.RoleUser, Content: "I prefer blue accents, always"},
		{Role: llm.RoleAssistant, Content: "Noted."},
	})
	// A fold whose discarded extract passes the old 4 KB cap, carrying
	// a session-authored harvest bullet.
	var discarded []sessionstore.Message
	for i := 0; i < 200; i++ {
		discarded = append(discarded, sessionstore.Message{
			Role:    llm.RoleUser,
			Content: strings.Repeat("streamleap cutover detail ", 8),
		})
	}
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	c.storeMemory(id, MemoryEntry{
		Seq: 1, At: time.Now(),
		Memory:    "## Objective\nstreamleap cutover\n## Memory Harvest\n- preference: Prefers blue accents in every interface.",
		Discarded: discarded,
	})

	dry, err := Backfill(context.Background(), dir, BackfillOptions{DryRun: true, ClaimsFile: claimsPath})
	if err != nil {
		t.Fatal(err)
	}
	if dry.HarvestBullets != 1 || dry.ExtractsRebuilt != 1 || dry.ClaimsWritten != 0 {
		t.Fatalf("dry run = %+v", dry)
	}
	if claims, _ := config.ActiveClaims(claimsPath, ""); len(claims) != 0 {
		t.Fatalf("dry run wrote claims: %+v", claims)
	}

	real, err := Backfill(context.Background(), dir, BackfillOptions{ClaimsFile: claimsPath})
	if err != nil {
		t.Fatal(err)
	}
	if real.ClaimsWritten != 1 {
		t.Fatalf("real run = %+v", real)
	}
	claims, err := config.ActiveClaims(claimsPath, "")
	if err != nil || len(claims) != 1 || claims[0].Source != "compaction" || claims[0].Type != config.ClaimPreference {
		t.Fatalf("harvested claims: %+v err=%v", claims, err)
	}
	idx, ok := readMemoryIndex(dir, id)
	if !ok || len(idx.Entries) == 0 || len(idx.Entries[0].Discarded) <= 4096 {
		t.Fatalf("rebuilt extract not past 4 KB: ok=%v entries=%+v", ok, idx.Entries)
	}

	again, err := Backfill(context.Background(), dir, BackfillOptions{ClaimsFile: claimsPath})
	if err != nil {
		t.Fatal(err)
	}
	if again.ClaimsWritten != 0 {
		t.Fatalf("rerun not idempotent: %+v", again)
	}
}
