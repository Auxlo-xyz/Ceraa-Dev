package sessionstore

// message_timestamp_test.go carries December bug #1 (Trey, 2026-12-01): the
// per-message schema carried no timestamp, so a loaded transcript could not
// say when any turn was written. The fix stamps At on every save that
// persists messages (saveUnlocked, one instant per save, the same way
// attempts and events carry created_at/updated_at) and it rides the sess-msg
// log with the record. These assertions pin the fix: the field exists, the
// persisted JSON carries it, a round-trip preserves the exact instant, a
// re-save does not move it, and a legacy zero message stays unstamped until
// its first post-upgrade save.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
)

func TestMessageSchemaCarriesTimestamp(t *testing.T) {
	// Struct level: At is the time field on Message.
	ty := reflect.TypeOf(Message{})
	found := false
	for i := 0; i < ty.NumField(); i++ {
		if ty.Field(i).Name == "At" && ty.Field(i).Type == reflect.TypeOf((*time.Time)(nil)) {
			found = true
		}
	}
	if !found {
		t.Fatal("Message no longer carries the At timestamp; December bug #1 regressed")
	}

	// Wire level: a stamped message marshals with "at"; an unstamped
	// legacy message (At nil) marshals without it, so old records stay
	// byte-stable.
	stamp := time.Now()
	stamped := Message{Role: llm.RoleUser, Content: "now", At: &stamp}
	raw, err := json.Marshal(stamped)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\"at\":") {
		t.Fatalf("stamped message marshals without \"at\": %s", raw)
	}
	legacyRaw, err := json.Marshal(Message{Role: llm.RoleUser, Content: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyRaw), "\"at\"") {
		t.Fatalf("legacy zero message marshals an \"at\" key: %s", legacyRaw)
	}

	// Save level: a zero-At message comes out stamped, the whole save shares
	// one instant, the stamp survives a round-trip exactly, and a re-save
	// does not move it.
	store, err := newTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := &Session{ID: "ts-probe", Version: schemaVersion, Messages: []Message{
		{Role: llm.RoleUser, Content: "first"},
		{Role: llm.RoleUser, Content: "second"},
	}}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load("ts-probe")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Messages) != 2 {
		t.Fatalf("round-trip lost messages: got %d, want 2", len(loaded.Messages))
	}
	if loaded.Messages[0].At == nil {
		t.Fatal("save did not stamp the message")
	}
	first := *loaded.Messages[0].At
	if loaded.Messages[1].At == nil || !loaded.Messages[1].At.Equal(first) {
		t.Fatal("messages written in one save do not share the save instant")
	}
	if err := store.Save(loaded); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Load("ts-probe")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Messages[0].At == nil || !reloaded.Messages[0].At.Equal(first) {
		t.Fatal("a re-save moved the stamp")
	}
}
