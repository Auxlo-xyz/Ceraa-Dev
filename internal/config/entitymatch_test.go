package config

import (
	"strings"
	"testing"
)

// A bare proper noun is one shared token against a one-word query: on a
// small corpus its IDF cannot clear the evidence gate's rarity bars, so
// lexical scoring alone stays silent. The entity index carries it.
func TestBareEntityNameSurfacesMemory(t *testing.T) {
	docs := []MemoryDoc{
		{SessionID: "s1", Memory: "## Objective\nImprove things.\n## Progress\nChecked auth endpoints.\n## Findings\nMinara email-code captcha bypass confirmed via register emailType.\n"},
		{SessionID: "s2", Memory: "## Progress\nCache budget review for the week.\n"},
		{SessionID: "s3", Memory: "## Progress\nLanding page copy review for the week.\n"},
	}
	matches := BuildMemoryIndex(docs).Match(MemoryQuery{Primary: "Minara"})
	if len(matches) != 1 || matches[0].Doc.SessionID != "s1" {
		t.Fatalf("matches = %+v, want the s1 memory", matches)
	}
	if !strings.Contains(matches[0].Topic, "Minara") {
		t.Errorf("topic = %q, want the Minara line", matches[0].Topic)
	}
}

// The same name shape in notes: here the name is not one the code knows,
// which is the point - candidates come from shape and rarity, not a list.
func TestBareEntityNameSurfacesNote(t *testing.T) {
	docs := []NoteDoc{
		{Slug: "ledger-review", Body: "# Ledger review\n\nZebraPay ledger double-post confirmed on the retry path.\n"},
		{Slug: "cache-notes", Body: "# Cache\n\nCache budget review for the week.\n"},
		{Slug: "landing-notes", Body: "# Landing\n\nLanding page copy review for the week.\n"},
	}
	matches := BuildNoteIndex(docs).Match(MemoryQuery{Primary: "zebrapay"})
	if len(matches) != 1 || matches[0].Note.Slug != "ledger-review" {
		t.Fatalf("matches = %+v, want the ledger-review note", matches)
	}
}

// The topic line is picked by IDF-scaled weights: a line repeating common
// query words must not beat the line carrying the rare name.
func TestRareTermWinsTheTopicLine(t *testing.T) {
	docs := []MemoryDoc{
		{SessionID: "s1", Memory: "## Progress\ncache budget cache budget cache budget was discussed at length\n## Findings\nzorblax rollout failed on the cache budget path\n"},
		{SessionID: "s2", Memory: "## Progress\ncache budget review for the weekly meeting\n"},
		{SessionID: "s3", Memory: "## Progress\ncache budget planning for the coming quarter\n"},
		{SessionID: "s4", Memory: "## Progress\ncache budget notes from the last sync\n"},
	}
	matches := BuildMemoryIndex(docs).Match(MemoryQuery{Primary: "zorblax cache budget"})
	for _, m := range matches {
		if m.Doc.SessionID != "s1" {
			continue
		}
		if !strings.Contains(m.Topic, "zorblax") {
			t.Fatalf("topic = %q, want the zorblax line", m.Topic)
		}
		return
	}
	t.Fatalf("no match for s1: %+v", matches)
}

func TestQueryEntityKeysKeepBacktickedHostsWhole(t *testing.T) {
	keys := queryEntityKeys("check `api.minara.ai` please")
	found := false
	for _, k := range keys {
		if k == "api.minara.ai" {
			found = true
		}
	}
	if !found {
		t.Fatalf("keys = %v, want the dotted host kept whole", keys)
	}
}
