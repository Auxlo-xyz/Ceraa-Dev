package sessionstore

// normalize_once_test.go pins the normalize-once contract: the reasoning
// details of a message are coalesced on their first save, marked, and left
// untouched after that. Before the flag, every save and every request build
// re-ran JSON round-trips over the whole history's reasoning bytes.

import (
	"encoding/json"
	"testing"

	"ceraa/harness/llm"
)

const chunkedReasoning = `[{"type":"reasoning.text","text":"abc","format":""},{"type":"reasoning.text","text":"def"}]`

func TestReasoningNormalizesOncePerMessage(t *testing.T) {
	store, err := newTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := &Session{ID: "normalize-once", Messages: []Message{
		{Role: llm.RoleAssistant, Content: "done.", ReasoningDetails: json.RawMessage(chunkedReasoning)},
	}}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	msg := sess.Messages[0]
	if !msg.ReasoningNormalized {
		t.Fatal("the first save did not mark the message normalized")
	}
	var flat []json.RawMessage
	if err := json.Unmarshal(msg.ReasoningDetails, &flat); err != nil {
		t.Fatalf("normalized details are not a block list: %v", err)
	}
	if len(flat) != 1 {
		t.Fatalf("expected one coalesced block, got %d: %s", len(flat), msg.ReasoningDetails)
	}

	// A second save over a flagged message must leave the bytes alone, even
	// when they are chunked again: the flag is the skip, not the content.
	sess.Messages[0].ReasoningDetails = json.RawMessage(chunkedReasoning)
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Messages[0].ReasoningNormalized {
		t.Fatal("the flag did not survive the save/load round-trip")
	}
	if string(reloaded.Messages[0].ReasoningDetails) != chunkedReasoning {
		t.Fatalf("the second save re-normalized a flagged message: %s", reloaded.Messages[0].ReasoningDetails)
	}
}
