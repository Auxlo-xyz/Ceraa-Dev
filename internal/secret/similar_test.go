package secret

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initSimilarTestStore(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	if err := Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
}

func TestSimilarUserRankingOrder(t *testing.T) {
	initSimilarTestStore(t)
	for _, name := range []string{
		"githob_tokem",        // edit distance only, no shared token
		"github_api_key",      // shared token
		"my_github_token",     // substring
		"github_token_backup", // prefix
		"github_token",        // exact
		"unrelated_thing",
	} {
		if err := SetUser(name, "value-for-"+name); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	// Reserved names that resemble the query must never be suggested.
	for _, name := range []string{"ceraa_github_token", "codex_github_token"} {
		if err := Set(name, "internal-value"); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}

	got := SimilarUser("GitHub_Token", 5)
	want := []string{
		"github_token",
		"github_token_backup",
		"my_github_token",
		"github_api_key",
		"githob_tokem",
	}
	if len(got) != len(want) {
		t.Fatalf("SimilarUser returned %d names, want %d: %+v", len(got), len(want), got)
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Errorf("rank %d = %q, want %q (full: %+v)", i, got[i].Name, name, got)
		}
	}
	for _, meta := range got {
		if IsInternal(meta.Name) {
			t.Errorf("reserved name %q was suggested", meta.Name)
		}
	}
}

func TestSimilarUserTopFiveCapAndNoMatches(t *testing.T) {
	initSimilarTestStore(t)
	for _, name := range []string{
		"github_token", "github_token_a", "github_token_b", "github_token_c",
		"github_token_d", "github_token_e", "github_token_f",
	} {
		if err := SetUser(name, "value"); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	if got := SimilarUser("github_token", 5); len(got) != 5 {
		t.Errorf("SimilarUser returned %d names, want the top 5 cap", len(got))
	}
	if got := SimilarUser("zzzzzz", 5); len(got) != 0 {
		t.Errorf("a query nothing resembles returned %+v, want no matches", got)
	}
	if got := SimilarUser("", 5); len(got) != 0 {
		t.Errorf("an empty query returned %+v, want no matches", got)
	}
}

func TestListUserMetaDateTagAndLength(t *testing.T) {
	initSimilarTestStore(t)
	if err := SetUser("github_token", "forty-chars-of-token-value-here-123456"); err != nil {
		t.Fatal(err)
	}
	if err := Set("ceraa_provider_key", "internal-value"); err != nil {
		t.Fatal(err)
	}
	// Pin the creation time so the date tag is deterministic.
	added := time.Date(2026, 12, 15, 10, 30, 0, 0, time.Local)
	mu.Lock()
	entry := defaultStore.entries["github_token"]
	entry.CreatedAt = added.Unix()
	defaultStore.entries["github_token"] = entry
	mu.Unlock()

	metas := ListUserMeta()
	if len(metas) != 1 || metas[0].Name != "github_token" {
		t.Fatalf("ListUserMeta = %+v, want only the user secret", metas)
	}
	if metas[0].CreatedAt != added.Unix() {
		t.Errorf("CreatedAt = %d, want %d", metas[0].CreatedAt, added.Unix())
	}
	if want := len([]rune("forty-chars-of-token-value-here-123456")); metas[0].Length != want {
		t.Errorf("Length = %d, want %d", metas[0].Length, want)
	}
	if got, want := metas[0].Describe(), "- github_token (38 chars, added 15-12-26)"; got != want {
		t.Errorf("Describe() = %q, want %q", got, want)
	}

	// No recorded creation time, no date tag: never a fabricated date.
	undated := UserSecret{Name: "old_secret", Length: 3}.Describe()
	if undated != "- old_secret (3 chars)" || strings.Contains(undated, "added") {
		t.Errorf("undated Describe() = %q, want no date tag", undated)
	}
}
