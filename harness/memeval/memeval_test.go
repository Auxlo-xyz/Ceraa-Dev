package memeval

import "testing"

func userMessage(content string) Message {
	return Message{Role: RoleUser, Content: content}
}

func assistantCall(name, args string) Message {
	return Message{Role: "assistant", ToolCalls: []ToolCall{{Name: name, Args: args}}}
}

func oneSession(messages ...Message) []Session {
	return []Session{{ID: "s1", Messages: messages}}
}

func TestParseRelatedBlock(t *testing.T) {
	block, ok := ParseRelatedBlock("<related-memory>\n2 memories match. use recall for sessions or read for notes:\n- session:tg-1 [entry 23] (2026-12-03): - batch_edit_file hardening\n- note /workspace/ceraa/notes/workspace.md 2026-12-04: LGR messages endpoint\n</related-memory>\n\nDo the thing")
	if !ok {
		t.Fatal("block not parsed")
	}
	if block.Query != "Do the thing" {
		t.Fatalf("query = %q", block.Query)
	}
	if len(block.Entries) != 2 {
		t.Fatalf("entries = %d", len(block.Entries))
	}
	session := block.Entries[0]
	if session.Kind != EntrySession || session.Session != "tg-1" || !session.HasIndex || session.Number != 23 || session.Rank != 1 {
		t.Fatalf("session entry = %+v", session)
	}
	note := block.Entries[1]
	if note.Kind != EntryNote || note.Path != "/workspace/ceraa/notes/workspace.md" || note.Rank != 2 {
		t.Fatalf("note entry = %+v", note)
	}
}

func TestParseRelatedBlockIgnoresMessagesWithoutOne(t *testing.T) {
	if _, ok := ParseRelatedBlock("just a message"); ok {
		t.Fatal("parsed a block from a plain message")
	}
	if _, ok := ParseRelatedBlock("<related-memory>\n</related-memory>\nempty"); ok {
		t.Fatal("parsed an empty block")
	}
}

func TestEvaluateScoresHitsAndMisses(t *testing.T) {
	rep := Evaluate(oneSession(
		userMessage("<related-memory>\n1 memory matches:\n- session:tg-1 [entry 5] (2026-12-03): topic\n</related-memory>\n\nwhat did we do"),
		assistantCall("recall", `{"action":"open","entry":9,"session":"tg-2"}`),
		assistantCall("recall", `{"action":"open","entry":5,"session":"tg-1"}`),
		userMessage("next"),
	))
	if rep.WithBlock != 1 || rep.RecallCalls != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Misses != 1 || rep.Hits != 1 || rep.HitAt1 != 1 || rep.HitAt3 != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.ReciprocalRank != 0.5 {
		t.Fatalf("mrr = %v", rep.ReciprocalRank)
	}
}

func TestEvaluateMatchesNoteReads(t *testing.T) {
	rep := Evaluate(oneSession(
		userMessage("<related-memory>\n- note /notes/a.md 2026-12-04: x\n</related-memory>\n\nq"),
		assistantCall("read", `{"path":"/notes/a.md"}`),
	))
	if rep.Hits != 1 || rep.HitAt1 != 1 || rep.Reads != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestEvaluateCountsBlocksWithoutRecall(t *testing.T) {
	rep := Evaluate(oneSession(
		userMessage("<related-memory>\n- session:tg-1 [entry 5] (2026-12-03): topic\n</related-memory>\n\nq"),
		assistantCall("read", `{"path":"/other.md"}`),
	))
	if rep.WithBlock != 1 || rep.NoRecallAfterBlock != 1 || rep.Hits != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestEvaluateBareCallOpensTheTopSessionEntry(t *testing.T) {
	rep := Evaluate(oneSession(
		userMessage("<related-memory>\n- note /notes/a.md 2026-12-04: x\n- session:tg-1 [entry 5] (2026-12-03): topic\n</related-memory>\n\nq"),
		assistantCall("recall", `{}`),
	))
	if rep.Opens != 1 || rep.Hits != 1 || rep.HitAt3 != 1 || rep.Misses != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestEvaluateSeparatesSearchAndListFromOpens(t *testing.T) {
	rep := Evaluate(oneSession(
		userMessage("<related-memory>\n- session:tg-1 [entry 5] (2026-12-03): topic\n</related-memory>\n\nq"),
		assistantCall("recall", `{"action":"search","regex":"parser"}`),
		assistantCall("recall", `{"session":"all"}`),
	))
	if rep.Opens != 0 || rep.Searches != 1 || rep.Lists != 1 || rep.Misses != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

// Current plain lines parse too: content first, handle after it.
func TestParseRelatedBlockPlainLines(t *testing.T) {
	block, ok := ParseRelatedBlock("<related-memory>\nBackground that may help with this message:\n- batch_edit_file hardening. (From an earlier conversation on 2026-12-03; session tg-1, entry 23.)\n- LGR messages endpoint. (From a note dated 2026-12-04: /workspace/ceraa/notes/workspace.md.)\n- Prefers blue.\n</related-memory>\n\nDo the thing")
	if !ok || len(block.Entries) != 2 {
		t.Fatalf("plain block entries = %+v ok=%v", block.Entries, ok)
	}
	session, note := block.Entries[0], block.Entries[1]
	if session.Kind != EntrySession || session.Session != "tg-1" || !session.HasIndex || session.Number != 23 || session.Topic != "batch_edit_file hardening" {
		t.Fatalf("session entry = %+v", session)
	}
	if note.Kind != EntryNote || note.Path != "/workspace/ceraa/notes/workspace.md" || note.Topic != "LGR messages endpoint" {
		t.Fatalf("note entry = %+v", note)
	}
}
