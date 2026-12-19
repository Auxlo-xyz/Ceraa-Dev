package telegram

import (
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func TestPersistHarvestWatermarkMergesOntoFreshRecord(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "tg-harvest", Version: 2, Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "first turn that was flushed"},
		{Role: llm.RoleAssistant, Content: "answer"},
	}}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	// The owner returned while the flush ran and appended a turn.
	// Persisting the watermark must merge onto that record, never
	// save the flushed snapshot over it.
	fresh, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Messages = append(fresh.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "a newer turn"})
	retry := time.Now().Add(time.Hour)
	fresh.HarvestRetryAfter = &retry
	if err := store.Save(fresh); err != nil {
		t.Fatal(err)
	}
	persistHarvestWatermark(store, sess.ID, 2)
	got, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 3 {
		t.Fatalf("persist clobbered the newer turn: %d messages", len(got.Messages))
	}
	if got.HarvestWatermark != 2 || got.HarvestRetryAfter != nil {
		t.Fatalf("watermark=%d retry=%v, want 2 and nil", got.HarvestWatermark, got.HarvestRetryAfter)
	}
	// A transcript that shrank under the flush was folded meanwhile;
	// the fold owns the watermark and the merge stands down.
	persistHarvestWatermark(store, sess.ID, 99)
	got, _ = store.Load(sess.ID)
	if got.HarvestWatermark != 2 {
		t.Fatalf("shrunk transcript watermark moved to %d", got.HarvestWatermark)
	}
}

func TestSessionRunActiveMatchesOnlyThatSession(t *testing.T) {
	const chatID = int64(424242)
	activeRuns.Store(chatID, &activeRun{sessionID: "tg-old"})
	defer activeRuns.Delete(chatID)
	if !sessionRunActive(chatID, "tg-old") {
		t.Fatal("run on the closing session not seen")
	}
	if sessionRunActive(chatID, "tg-new") {
		t.Fatal("run on the new session blocks the old flush")
	}
	if sessionRunActive(chatID+1, "tg-old") {
		t.Fatal("another chat's run blocks the flush")
	}
}
