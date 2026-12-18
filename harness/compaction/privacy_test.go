package compaction

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

const (
	privacyGroup      = "telegram-group:-1001"
	privacyOtherGroup = "telegram-group:-2002"
)

func writeMemoryFixture(t *testing.T, dir, id string, entries []MemoryEntry) {
	t.Helper()
	raw, err := json.Marshal(MemoryFile{SessionID: id, Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecallPrivacyScopes(t *testing.T) {
	dir := t.TempDir()
	at := time.Now()
	writeMemoryFixture(t, dir, "owner-ses", []MemoryEntry{
		{Seq: 1, At: at, Privacy: config.PrivacyOwner, Memory: "owner secret relay plan"},
	})
	writeMemoryFixture(t, dir, "group-ses", []MemoryEntry{
		{Seq: 1, At: at, Privacy: privacyGroup, Memory: "group relay plan"},
	})
	writeMemoryFixture(t, dir, "legacy-ses", []MemoryEntry{
		{Seq: 1, At: at, Memory: "legacy relay plan"},
	})

	// Group search-all sees its own, not owner or legacy.
	out, err := SearchAllMemoriesScoped(dir, "relay", privacyGroup)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "group relay") || strings.Contains(out, "owner secret") || strings.Contains(out, "legacy relay") {
		t.Fatalf("group search-all leaked or lost continuity:\n%s", out)
	}
	// Owner private sees owner and legacy, not group.
	out, err = SearchAllMemoriesScoped(dir, "relay", config.PrivacyOwner)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "owner secret") || !strings.Contains(out, "legacy relay") || strings.Contains(out, "group relay") {
		t.Fatalf("owner search-all wrong:\n%s", out)
	}
	// Other group and unresolved see neither.
	for _, scope := range []string{privacyOtherGroup, config.PrivacyNone} {
		out, err = SearchAllMemoriesScoped(dir, "relay", scope)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "relay plan") {
			t.Fatalf("scope %s saw relay plans:\n%s", scope, out)
		}
	}

	// Open and list enforce the same boundary.
	if _, err := OpenMemoryScoped(dir, "owner-ses", 0, privacyGroup); err == nil {
		t.Fatal("group opened owner entry")
	}
	if out, err := OpenMemoryScoped(dir, "group-ses", 0, privacyGroup); err != nil || !strings.Contains(out, "group relay") {
		t.Fatalf("group continuity open: %q err=%v", out, err)
	}
	out, err = ListMemoriesScoped(dir, privacyGroup)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "owner-ses") || strings.Contains(out, "legacy-ses") || !strings.Contains(out, "group-ses") {
		t.Fatalf("group list leaked session ids:\n%s", out)
	}
	// The guide for an empty session names only visible sessions.
	guide := memoryGuideScoped(dir, "missing-ses", privacyGroup)
	if strings.Contains(guide, "owner-ses") || strings.Contains(guide, "legacy-ses") {
		t.Fatalf("guide leaked session ids: %s", guide)
	}
	// Per-session search filters entries.
	out, err = SearchMemory(dir, "owner-ses", "relay", RecallOptions{PrivacyScope: privacyGroup})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "owner secret") {
		t.Fatalf("group per-session search leaked:\n%s", out)
	}
}

func TestLegacyEntryInheritsGroupSessionStamp(t *testing.T) {
	dir := t.TempDir()
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "group-legacy", Scope: privacyGroup}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	writeMemoryFixture(t, dir, "group-legacy", []MemoryEntry{
		{Seq: 1, At: time.Now(), Memory: "legacy group relay plan"},
	})
	out, err := SearchAllMemoriesScoped(dir, "relay", privacyGroup)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "legacy group relay") {
		t.Fatalf("group continuity lost for legacy entry:\n%s", out)
	}
	out, err = SearchAllMemoriesScoped(dir, "relay", config.PrivacyOwner)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "legacy group relay") {
		t.Fatalf("legacy group entry leaked to owner private:\n%s", out)
	}
}

func TestExtractionStampsSessionPrivacy(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "group-extract", Scope: privacyGroup, Messages: []sessionstore.Message{
		{Role: "user", Content: "I prefer dark themes, always"},
	}}
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		return []ExtractedClaim{{Type: "preference", Text: "Prefers dark themes.", Confidence: "high"}}, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, extractTestSettings(dir))
	if err != nil || res.ClaimsWritten != 1 {
		t.Fatalf("extract = %+v, %v", res, err)
	}
	claims, err := config.ActiveClaims(filepath.Join(dir, "claims.jsonl"), "")
	if err != nil || len(claims) != 1 || claims[0].Privacy != privacyGroup {
		t.Fatalf("extracted claim privacy: %+v err=%v", claims, err)
	}
}
