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

func similarNames(metas []UserSecret) []string {
	names := make([]string, 0, len(metas))
	for _, meta := range metas {
		names = append(names, meta.Name)
	}
	return names
}

func TestSimilarUserSubsequenceAndInitials(t *testing.T) {
	initSimilarTestStore(t)
	for _, name := range []string{
		"github_token",
		"github_api_key",
		"openai_key",
		"openai_api_key",
		"telegram_bot_token",
		"goat_keep", // gak only as a scattered subsequence
		"unrelated_thing",
	} {
		if err := SetUser(name, "value-for-"+name); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	// Reserved names stay excluded even when the abbreviation fits them.
	for _, name := range []string{"ceraa_github_token", "codex_openai_key"} {
		if err := Set(name, "internal-value"); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}

	cases := []struct {
		query string
		first string
	}{
		{"gh", "github_token"},    // subsequence, word start
		{"ghtkn", "github_token"}, // subsequence across the separator
		{"oai", "openai_key"},     // subsequence
		{"tg", "telegram_bot_token"},
		{"gak", "github_api_key"}, // initials exact
		{"oak", "openai_api_key"}, // initials exact
		{"ga", "github_api_key"},  // initials prefix
		{"GH", "github_token"},    // case-insensitive
	}
	for _, tc := range cases {
		got := SimilarUser(tc.query, 5)
		if len(got) == 0 || got[0].Name != tc.first {
			t.Errorf("SimilarUser(%q) = %v, want first %q", tc.query, similarNames(got), tc.first)
		}
		for _, meta := range got {
			if IsInternal(meta.Name) {
				t.Errorf("SimilarUser(%q) suggested reserved name %q", tc.query, meta.Name)
			}
		}
	}

	// Initials exact beats the same letters as a scattered subsequence:
	// gak is github_api_key by initials and goat_keep only by subsequence.
	got := similarNames(SimilarUser("gak", 5))
	initialsAt, scatteredAt := -1, -1
	for i, name := range got {
		switch name {
		case "github_api_key":
			initialsAt = i
		case "goat_keep":
			scatteredAt = i
		}
	}
	if initialsAt < 0 || scatteredAt < 0 || initialsAt > scatteredAt {
		t.Errorf("SimilarUser(gak) = %v, want github_api_key before goat_keep", got)
	}

	// A query nothing resembles, and a one-letter query, match nothing
	// through the fuzzy tiers.
	if got := SimilarUser("zzzz", 5); len(got) != 0 {
		t.Errorf("SimilarUser(zzzz) = %v, want no matches", similarNames(got))
	}
	// One letter never enters the fuzzy tiers, however well it fits.
	if _, ok := subsequenceScore("g", "github_token"); ok {
		t.Errorf("subsequenceScore(g, github_token) matched, want one letter refused")
	}
	if _, ok := initialsScore("g", "github_token"); ok {
		t.Errorf("initialsScore(g, github_token) matched, want one letter refused")
	}
	// camelCase humps count as words for initials.
	if _, ok := initialsScore("ghak", "GitHubApiKey"); !ok {
		t.Errorf("initialsScore(ghak, GitHubApiKey) did not match, want camelCase initials")
	}
}

func TestSimilarUserExactBeatsSubsequence(t *testing.T) {
	initSimilarTestStore(t)
	for _, name := range []string{
		"githhub_tokken", // query only as a subsequence, no shared token
		"github_token",
	} {
		if err := SetUser(name, "value"); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	got := similarNames(SimilarUser("github_token", 5))
	if len(got) != 2 || got[0] != "github_token" || got[1] != "githhub_tokken" {
		t.Errorf("SimilarUser(github_token) = %v, want exact first, subsequence second", got)
	}
}

func TestSimilarUserFuzzyTopFiveCap(t *testing.T) {
	initSimilarTestStore(t)
	for _, name := range []string{
		"github_token", "github_token_a", "github_token_b", "github_token_c",
		"github_token_d", "github_token_e", "github_token_f",
	} {
		if err := SetUser(name, "value"); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	if got := SimilarUser("ghtkn", 5); len(got) != 5 {
		t.Errorf("SimilarUser(ghtkn) returned %d names, want the top 5 cap", len(got))
	}
}
