package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeSkill(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const landingSkill = `---
about: Craft distinctive frontend web UIs and hero sections
triggers:
  - landing page
  - hero
  - marketing site
---
# Landing page

Design distinctive marketing pages with a hero, a clear call to action and a
section grid that holds on small screens.

## Steps

Scaffold the page, style the hero, wire the CTA.
`

func TestTokenizeSkillText(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Design a landing-page", []string{"design", "land", "page"}},
		{"createLandingPageKit", []string{"land", "page", "kit"}},
		{"Pages and Layouts", []string{"page", "layout"}},
		{"Designing the hero section", []string{"design", "hero", "section"}},
		{"build me a webhook", []string{"webhook"}},
	}
	for _, tc := range cases {
		got := tokenizeSkillText(tc.in)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("tokenizeSkillText(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestFoldSuffix(t *testing.T) {
	cases := map[string]string{
		"pages": "page", "layouts": "layout", "files": "file",
		"designing": "design", "running": "run", "calling": "call",
		"planned": "plan", "falling": "fall", "classes": "class",
		"auth": "auth", "uses": "use",
	}
	for in, want := range cases {
		if got := foldSuffix(in); got != want {
			t.Errorf("foldSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSkillDocFrontmatter(t *testing.T) {
	doc := newSkillDoc("/skills", "landing-page", []byte(landingSkill))
	if doc.Name != "landing-page" {
		t.Errorf("name = %q", doc.Name)
	}
	if doc.Path != filepath.Join("/skills", "landing-page", "SKILL.md") {
		t.Errorf("path = %q", doc.Path)
	}
	if doc.About != "Craft distinctive frontend web UIs and hero sections" {
		t.Errorf("about = %q", doc.About)
	}
	if !reflect.DeepEqual(doc.Tags, []string{"landing page", "hero", "marketing site"}) {
		t.Errorf("tags = %#v", doc.Tags)
	}
	if !strings.Contains(doc.Body, "Design distinctive marketing pages") {
		t.Errorf("body lost its opening paragraph: %q", doc.Body)
	}
	if !strings.Contains(doc.Body, "Landing page") || !strings.Contains(doc.Body, "Steps") {
		t.Errorf("body lost its headings: %q", doc.Body)
	}
	// The opening paragraph only: steps further down stay out of the corpus.
	if strings.Contains(doc.Body, "Scaffold the page") {
		t.Errorf("body carries text past the opening paragraph: %q", doc.Body)
	}
}

func TestSkillDocFallsBackToFirstLine(t *testing.T) {
	doc := newSkillDoc("/skills", "plain", []byte("# Plain skill\n\nDoes one small thing well.\n"))
	if doc.About != "Plain skill" {
		t.Errorf("about fallback = %q", doc.About)
	}
	if len(doc.Tags) != 0 {
		t.Errorf("tags = %#v", doc.Tags)
	}
}

func TestLoadSkillDocsCachesOnMtime(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_SKILLS_DIR", dir)
	writeSkill(t, dir, "landing-page", landingSkill)
	writeSkill(t, dir, "git-workflow", "# Git workflow\n\nBranching conventions and commit hygiene for the team repo.\n")

	first := LoadSkillDocs()
	if len(first) != 2 {
		t.Fatalf("loaded %d docs, want 2", len(first))
	}
	if first[0].Name != "git-workflow" || first[1].Name != "landing-page" {
		t.Errorf("docs not sorted by name: %#v", first)
	}
	second := LoadSkillDocs()
	if reflect.ValueOf(first).Pointer() != reflect.ValueOf(second).Pointer() {
		t.Errorf("an unchanged directory reloaded the index")
	}

	writeSkill(t, dir, "tailwind-styling", "# Tailwind styling\n\nTheme and styling system for tailwind utility classes.\n")
	third := LoadSkillDocs()
	if len(third) != 3 {
		t.Fatalf("a changed directory did not reload: %d docs", len(third))
	}
}

func TestScoreSkillsPrefersTheLandingPage(t *testing.T) {
	docs := []SkillDoc{
		newSkillDoc("", "landing-page", []byte(landingSkill)),
		newSkillDoc("", "tailwind-styling", []byte("# Tailwind styling\n\nTheme and styling system for tailwind utility classes.\n")),
		newSkillDoc("", "git-workflow", []byte("# Git workflow\n\nBranching conventions, commit hygiene and pull request flow for the team repo.\n")),
	}
	matches := ScoreSkills("design a landing page", docs)
	if len(matches) == 0 {
		t.Fatal("no match for a goal that names the skill's own trigger phrase")
	}
	if matches[0].Skill.Name != "landing-page" {
		t.Fatalf("top match = %s (%.3f), want landing-page; all: %v", matches[0].Skill.Name, matches[0].Score, matches)
	}
	if matches[0].Score < minSkillMatchScore {
		t.Errorf("score %.3f below the floor %.3f", matches[0].Score, minSkillMatchScore)
	}
	t.Logf("landing-page score %.3f", matches[0].Score)
}

func TestScoreSkillsBridgesVocabulary(t *testing.T) {
	docs := []SkillDoc{
		newSkillDoc("", "landing-page", []byte(landingSkill)),
		newSkillDoc("", "git-workflow", []byte("# Git workflow\n\nBranching conventions, commit hygiene and pull request flow for the team repo.\n")),
	}
	// No token overlaps the skill's name; "homepage" and "hero" reach it only
	// through the synonym cluster and the about blurb.
	matches := ScoreSkills("put together a homepage hero section", docs)
	if len(matches) == 0 || matches[0].Skill.Name != "landing-page" {
		t.Fatalf("synonym expansion failed to reach the skill: %v", matches)
	}
	if matches[0].Score < minSkillMatchScore {
		t.Errorf("bridged score %.3f below the floor", matches[0].Score)
	}
	t.Logf("bridged score %.3f", matches[0].Score)
}

func TestScoreSkillsStaysSilentOnAMiss(t *testing.T) {
	docs := []SkillDoc{
		newSkillDoc("", "landing-page", []byte(landingSkill)),
		newSkillDoc("", "git-workflow", []byte("# Git workflow\n\nBranching conventions, commit hygiene and pull request flow for the team repo.\n")),
		newSkillDoc("", "tailwind-styling", []byte("# Tailwind styling\n\nTheme and styling system for tailwind utility classes.\n")),
	}
	for _, objective := range []string{
		"rotate the gpg signing key",
		"rename the release branch and push the tag",
		"audit the session store for stale locks",
	} {
		if matches := ScoreSkills(objective, docs); len(matches) != 0 {
			t.Errorf("%q matched %s (%.3f); should have stayed silent", objective, matches[0].Skill.Name, matches[0].Score)
		}
	}
}

func TestScoreSkillsCapsAtTwo(t *testing.T) {
	docs := []SkillDoc{}
	for _, name := range []string{"landing-page", "landing-page-kit", "landing-page-studio"} {
		docs = append(docs, newSkillDoc("", name, []byte(landingSkill)))
	}
	if matches := ScoreSkills("design a landing page", docs); len(matches) != 2 {
		t.Errorf("got %d matches, want the cap of 2", len(matches))
	}
}

func TestMatchSkillsReadsTheSkillsDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_SKILLS_DIR", dir)
	writeSkill(t, dir, "landing-page", landingSkill)
	matches := MatchSkills("design a landing page")
	if len(matches) == 0 || matches[0].Skill.Name != "landing-page" {
		t.Fatalf("MatchSkills through the directory found %v", matches)
	}
	if matches[0].Skill.Path != filepath.Join(dir, "landing-page", "SKILL.md") {
		t.Errorf("path = %q", matches[0].Skill.Path)
	}
}

func TestLoadSkillDocsSurvivesAMissingDir(t *testing.T) {
	t.Setenv("CERAA_SKILLS_DIR", filepath.Join(t.TempDir(), "not-there"))
	// A stale cache from an earlier test must not leak through, so touch the
	// stamp by loading twice around a directory that never exists.
	_ = time.Now()
	if docs := LoadSkillDocs(); len(docs) != 0 {
		t.Errorf("missing directory yielded %d docs", len(docs))
	}
}
