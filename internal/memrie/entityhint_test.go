package memrie

import "testing"

func TestEntityHintCarryScopeAndDecay(t *testing.T) {
	session := "tg-hint-test"
	// Turn 1: nothing carried yet.
	if h := AdvanceEntityTurn(session, "owner"); h.Entity != "" {
		t.Fatalf("first turn hint = %+v, want empty", h)
	}
	RecordTopEntity(session, "owner", "ruth")
	// Recall inside the same turn sees it fresh.
	if h := CurrentEntityHint(session, "owner"); h.Entity != "ruth" || h.TurnsAgo != 0 {
		t.Fatalf("same-turn hint = %+v, want ruth/0", h)
	}
	// Scope safety: another scope never sees the entity.
	if h := CurrentEntityHint(session, "telegram-group:7"); h.Entity != "" {
		t.Fatalf("cross-scope hint leaked: %+v", h)
	}
	// Next user turn: one turn ago.
	if h := AdvanceEntityTurn(session, "owner"); h.Entity != "ruth" || h.TurnsAgo != 1 {
		t.Fatalf("second turn hint = %+v, want ruth/1", h)
	}
	// A different top entity replaces the carry.
	RecordTopEntity(session, "owner", "mateo")
	if h := AdvanceEntityTurn(session, "owner"); h.Entity != "mateo" || h.TurnsAgo != 1 {
		t.Fatalf("replaced hint = %+v, want mateo/1", h)
	}
	// Empty top entity (note on top) decays, never clears early.
	RecordTopEntity(session, "owner", "")
	for i := 0; i < 7; i++ {
		AdvanceEntityTurn(session, "owner")
	}
	if h := CurrentEntityHint(session, "owner"); h.Entity != "mateo" || h.TurnsAgo != 8 {
		t.Fatalf("decayed hint = %+v, want mateo/8", h)
	}
	AdvanceEntityTurn(session, "owner")
	if h := CurrentEntityHint(session, "owner"); h.Entity != "" {
		t.Fatalf("stale hint past cutoff = %+v, want empty", h)
	}
	// Recording under a new scope replaces wholesale; the old
	// scope then sees nothing.
	RecordTopEntity(session, "telegram-group:7", "ada")
	if h := CurrentEntityHint(session, "owner"); h.Entity != "" {
		t.Fatalf("old scope hint after replace = %+v, want empty", h)
	}
	if h := CurrentEntityHint(session, "telegram-group:7"); h.Entity != "ada" {
		t.Fatalf("new scope hint = %+v, want ada", h)
	}
}

func TestEntityHintParamsEmptySendsNothing(t *testing.T) {
	if p := (EntityHint{}).params(); p != nil {
		t.Fatalf("empty hint params = %v, want nil", p)
	}
	p := EntityHint{Entity: "ruth", TurnsAgo: 2}.params()
	if p["entity_hint"] != "ruth" || p["entity_hint_turns_ago"] != 2 {
		t.Fatalf("hint params = %v", p)
	}
}

func TestTopEntitySkipsNotes(t *testing.T) {
	hits := []Hit{{Kind: "note:topic"}, {Kind: "fact", Entity: "ruth"}}
	if got := TopEntity(hits); got != "ruth" {
		t.Fatalf("TopEntity = %q, want ruth", got)
	}
	if got := TopEntity(nil); got != "" {
		t.Fatalf("TopEntity(nil) = %q, want empty", got)
	}
}
