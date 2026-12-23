package coordinator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/llm"
)

// writeSkillDir lays down a skills directory with one skill whose blurb names
// landing pages and one unrelated skill, and points CERAA_SKILLS_DIR at it.
func writeSkillDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("landing-page", `---
about: Craft distinctive frontend web UIs and hero sections
triggers:
  - landing page
  - hero
---
# Landing page

Design distinctive marketing pages with a hero, a clear call to action and a
section grid that holds on small screens.
`)
	write("git-workflow", `# Git workflow

Branching conventions, commit hygiene and pull request flow for the team repo.
`)
	t.Setenv("CERAA_SKILLS_DIR", dir)
	return dir
}

// goalOutput marks a bash result in the capture, goalOutputJSON marks the
// create_goal result. The seam's capture collects every tool message every
// request carried, so a result shows up once per later request; the
// assertions read the set of contents, not indices.
const goalOutputJSON = `"status":"active"`

func blockEntries(t *testing.T, results []string) []string {
	t.Helper()
	var out []string
	for _, text := range results {
		if strings.Contains(text, "<skill_recommendation>") {
			out = append(out, text)
		}
	}
	return out
}

// The seam: create_goal arms the matcher, the next tool result carries the
// recommendation. The block is an annotation on the model-facing text only,
// so the same assertions hold on both sides: the persisted tool message keeps
// the bare result, and create_goal itself never carries the block.
func TestSkillRecommendationRidesTheNextToolResult(t *testing.T) {
	dir := writeSkillDir(t)
	calls := []scriptedCall{
		{name: "create_goal", args: `{"objective":"design a landing page"}`},
		{name: "bash", args: `{"command":"echo probe-output"}`},
	}
	results, sess := goalSetupSeamRun(t, "skill-rec", calls)

	blocks := blockEntries(t, results)
	if len(blocks) == 0 {
		t.Fatalf("no tool result the model read carries the recommendation: %#v", results)
	}
	for _, text := range blocks {
		if strings.Contains(text, goalOutputJSON) || !strings.Contains(text, "probe-output") {
			t.Errorf("the recommendation rode something other than the next tool result: %q", text)
		}
		if strings.Contains(text, "Full output") {
			t.Errorf("untruncated bash result unexpectedly included Full output path: %q", text)
		}
	}
	for _, text := range results {
		if strings.Contains(text, goalOutputJSON) && strings.Contains(text, "<skill_recommendation>") {
			t.Errorf("create_goal itself carried the recommendation: %q", text)
		}
	}
	for _, want := range []string{"landing-page", "Craft distinctive frontend web UIs", "at " + filepath.Join(dir, "landing-page", "SKILL.md") + ". It covers Craft distinctive frontend web UIs and hero sections. Read it before starting if it looks relevant."} {
		if !strings.Contains(blocks[0], want) {
			t.Errorf("the recommendation is missing %q: %q", want, blocks[0])
		}
	}

	// persistResult keeps the operation record bare, the same guarantee the
	// other harness notes give: what the tool actually returned stays what
	// the tool returned.
	for _, id := range []string{"call1", "call2"} {
		if message := toolMessageByCall(sess, id); message == nil {
			t.Fatalf("%s left no tool message", id)
		}
	}
	for i := range sess.Operations {
		if sess.Operations[i].ID == "call2" && strings.Contains(sess.Operations[i].Output, "<skill_recommendation>") {
			t.Errorf("the persisted operation record carries the annotation: %q", sess.Operations[i].Output)
		}
	}
}

func TestSkillRecommendationStaysSilentOnAMiss(t *testing.T) {
	writeSkillDir(t)
	calls := []scriptedCall{
		{name: "create_goal", args: `{"objective":"rotate the gpg signing key"}`},
		{name: "bash", args: `{"command":"true"}`},
	}
	results, sess := goalSetupSeamRun(t, "skill-rec-miss", calls)
	if blocks := blockEntries(t, results); len(blocks) != 0 {
		t.Errorf("an unrelated goal produced a recommendation: %q", blocks[0])
	}
	for i := range sess.Messages {
		if sess.Messages[i].Role == llm.RoleTool && strings.Contains(sess.Messages[i].ToolResult, "<skill_recommendation>") {
			t.Errorf("a persisted tool result carries the annotation: %q", sess.Messages[i].ToolResult)
		}
	}
}

func TestSkillRecommendationNeverOnCreateGoalItself(t *testing.T) {
	writeSkillDir(t)
	results, _ := goalSetupSeamRun(t, "skill-rec-goal-only", []scriptedCall{
		{name: "create_goal", args: `{"objective":"design a landing page"}`},
	})
	if blocks := blockEntries(t, results); len(blocks) != 0 {
		t.Errorf("the goal call itself carried the recommendation: %q", blocks[0])
	}
}

// Delivered once: the distinct contents that carry the block are the distinct
// tool results it rode. Two deliveries would show up as two different bash
// results carrying the block.
func TestSkillRecommendationDeliveredOnce(t *testing.T) {
	writeSkillDir(t)
	calls := []scriptedCall{
		{name: "create_goal", args: `{"objective":"design a landing page"}`},
		{name: "bash", args: `{"command":"echo first-probe"}`},
		{name: "bash", args: `{"command":"echo second-probe"}`},
	}
	results, _ := goalSetupSeamRun(t, "skill-rec-once", calls)
	blocks := blockEntries(t, results)
	if len(blocks) == 0 {
		t.Fatalf("no result carries the recommendation: %#v", results)
	}
	first := blocks[0]
	for _, text := range blocks[1:] {
		if text != first {
			t.Errorf("the recommendation was delivered on more than one tool result: %q then %q", first, text)
		}
	}
}

// A create_goal that never landed arms nothing: the matcher works off the
// objective a completed goal actually took, and a blank objective matches
// nothing anyway.
func TestSkillRecommendationSkipsABlankObjective(t *testing.T) {
	writeSkillDir(t)
	calls := []scriptedCall{
		{name: "create_goal", args: `{"objective":"   "}`},
		{name: "bash", args: `{"command":"true"}`},
	}
	results, _ := goalSetupSeamRun(t, "skill-rec-blank", calls)
	if blocks := blockEntries(t, results); len(blocks) != 0 {
		t.Errorf("a blank objective produced a recommendation: %q", blocks[0])
	}
}
