package tool

import "testing"

// Every registered tool must declare a classification, and every
// classified name that is not a spec-type alias must be a real tool on
// some surface. This is the test that fails when a new tool lands
// without the deliberate decisions the table records, instead of
// silently inheriting ungated, member-visible, plan-unsafe-by-accident
// behaviour from whichever list someone remembered to update.
func TestEveryRegisteredToolIsClassified(t *testing.T) {
	registered := map[string]bool{}
	for _, tl := range DefaultRegistry().All() {
		registered[tl.Name()] = true
		if _, ok := Classify(tl.Name()); !ok {
			t.Errorf("registered tool %q has no classification", tl.Name())
		}
	}
	// Telegram registers these per run; they classify here so the gate,
	// member registry and Mini App board share one row.
	for _, name := range []string{"schedule", "send_media", "tg_react"} {
		if _, ok := Classify(name); !ok {
			t.Errorf("telegram tool %q has no classification", name)
		}
	}
	aliases := map[string]bool{"edit_line": true, "batch_edit_file": true}
	for _, name := range ClassifiedNames() {
		if !registered[name] && !aliases[name] &&
			name != "schedule" && name != "send_media" && name != "tg_react" &&
			name != "mcp_use" {
			t.Errorf("classified name %q is not a registered tool on any surface", name)
		}
	}
}

// The permission default for an unclassified tool is ask, and the
// deliberate decisions for the tools the audit found ungated by
// omission are pinned: forget asks, goal/subagent/research/tg_react do
// not, for the reasons recorded on the table.
func TestPermissionDefaultAndDeliberateDecisions(t *testing.T) {
	if !NeedsPermission("some_future_mutating_tool", nil) {
		t.Fatal("unclassified tool does not ask; the gate fails open")
	}
	if !NeedsPermission("forget", map[string]any{"claim": "x"}) {
		t.Fatal("forget does not ask; retiring a memory is destructive")
	}
	for _, name := range []string{"goal", "subagent", "research", "tg_react"} {
		if NeedsPermission(name, nil) {
			t.Errorf("%s asks; the recorded decision is that it does not", name)
		}
	}
	for _, name := range []string{"write", "edit", "send_media"} {
		if !NeedsPermission(name, nil) {
			t.Errorf("%s does not ask", name)
		}
	}
}

// Plan mode, member safety, summary and file-mutation all derive from
// the same rows, so the derivations agree with each other by
// construction. Pin the load-bearing ones.
func TestClassificationDerivationsAgree(t *testing.T) {
	if MemberSafe("edit") || MemberSafe("write") || MemberSafe("forget") {
		t.Fatal("a file-write or memory tool is member-safe")
	}
	for _, name := range []string{"bash", "read", "webfetch", "websearch", "recall", "subagent", "research"} {
		if !MemberSafe(name) {
			t.Errorf("%s is not member-safe; members keep it today", name)
		}
	}
	if MemberSafe("some_future_tool") || MemberSafe("server.tool") {
		t.Fatal("unclassified or mcp tool is member-safe")
	}
	for _, name := range []string{"tg_react", "question", "goal"} {
		if SummaryRequired(name) {
			t.Errorf("%s requires a summary; it renders bespoke or silent", name)
		}
	}
	if !SummaryRequired("read") || !SummaryRequired("some_future_tool") {
		t.Fatal("summary default is not required")
	}
	for _, name := range []string{"write", "edit", "edit_line", "batch_edit_file"} {
		if !FileMutating(name) {
			t.Errorf("%s is not file-mutating", name)
		}
	}
	if FileMutating("bash") || FileMutating("read") {
		t.Fatal("bash or read counts as file-mutating")
	}
	if !PlanModeAllowed("read", nil) || PlanModeAllowed("edit", nil) ||
		PlanModeAllowed("some_future_tool", nil) {
		t.Fatal("plan mode derivation is wrong")
	}
	if !Grantable("write") || Grantable("one") || Grantable("mcp_use") ||
		Grantable("recall") {
		t.Fatal("grantable derivation is wrong: one/mcp_use bind finer keys, recall never asks")
	}
}
