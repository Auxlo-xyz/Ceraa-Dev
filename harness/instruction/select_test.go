package instruction

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// stubMatcher is the host matcher for these tests.
//
// It is deliberately not a glob implementation. The whole point of the Matcher
// seam is that this package holds no glob logic, and a test that brought its own
// real globber would be testing a matcher that no production caller has.
func stubMatcher(applies, target string) bool {
	if applies == "*" || applies == target {
		return true
	}
	// A relative pattern is compared against each trailing run of the target's
	// segments, which is the part of memory.Brief.matches that makes "src/*"
	// reach an absolute path at all.
	segments := strings.Split(target, "/")
	for i := 1; i < len(segments); i++ {
		suffix := strings.Join(segments[i:], "/")
		if ok, err := filepath.Match(applies, suffix); err == nil && ok {
			return true
		}
	}
	return false
}

func compile(t *testing.T, body string) Snapshot {
	t.Helper()
	snap, _ := Compile("AGENTS.md", []byte(body))
	return snap
}

func TestOnlyTheRulesThatConcernTheOperationAreSelected(t *testing.T) {
	snap := compile(t, "- Inbox rules [applies=harness/inbox/*]\n"+
		"- Release rules [applies=scripts/*]\n"+
		"- A standing preference about naming\n")
	got := Select(snap, Trigger{Tool: "write", Targets: []string{"/srv/harness/inbox/inbox.go"}}, NewSeen(), Options{Matcher: stubMatcher})
	// The unscoped rule fires too: it applies everywhere, and it is what the Seen
	// set keeps from arriving on every subsequent call.
	if len(got.Rules) != 2 {
		t.Fatalf("want the scoped rule and the general one, got %d: %+v", len(got.Rules), got.Rules)
	}
	if !strings.Contains(got.Rules[0].Text, "Inbox rules") {
		t.Fatalf("the wrong rule came first: %+v", got.Rules[0])
	}
	for _, item := range got.Rules {
		if strings.Contains(item.Text, "Release rules") {
			t.Fatal("a rule scoped to another directory was selected")
		}
	}
	if got.Matched != 2 {
		t.Errorf("Matched is %d, want 2", got.Matched)
	}
}

func TestAScopedRuleIsWithheldRatherThanGuessedWhenNoMatcherIsSupplied(t *testing.T) {
	snap := compile(t, "- Inbox rules [applies=harness/inbox/*]\n- A standing preference about naming\n")
	got := Select(snap, Trigger{Tool: "write", Targets: []string{"/srv/harness/inbox/inbox.go"}}, NewSeen(), Options{})
	if len(got.Rules) != 1 || !strings.Contains(got.Rules[0].Text, "standing preference") {
		t.Fatalf("a scoped rule was delivered with no way to check its scope: %+v", got.Rules)
	}
}

func TestMandatoryRulesAreDeliveredBeforeAdvisoryOnes(t *testing.T) {
	snap := compile(t, "- A preference about naming\n"+
		"- Never truncate the session store\n"+
		"\nA paragraph of context about the store.\n"+
		"\n- Always run the local gate\n")
	got := Select(snap, Trigger{Targets: []string{"/srv/anything"}}, NewSeen(), Options{Matcher: stubMatcher})
	want := []Priority{Mandatory, Mandatory, Advisory, Explanatory}
	if len(got.Rules) != len(want) {
		t.Fatalf("want %d rules, got %d", len(want), len(got.Rules))
	}
	for i, item := range got.Rules {
		if item.Priority != want[i] {
			t.Errorf("rule %d is %q, want %q", i, item.Priority, want[i])
		}
	}
}

func TestAMandatoryRuleSurvivesAByteBudgetThatDropsAdvisoryOnes(t *testing.T) {
	var b strings.Builder
	b.WriteString("- Never truncate the session store\n")
	for i := 0; i < 20; i++ {
		b.WriteString("- Some context that is long enough to matter ")
		b.WriteString(strings.Repeat("x", 60))
		b.WriteString("\n")
	}
	snap := compile(t, b.String())
	got := Select(snap, Trigger{Targets: []string{"/srv/anything"}}, NewSeen(), Options{Matcher: stubMatcher, Limit: 100})
	if len(got.Rules) == 0 || got.Rules[0].Priority != Mandatory {
		t.Fatalf("the mandatory rule was dropped first: %+v", got.Rules)
	}
	if got.Withheld == 0 {
		t.Fatal("nothing was withheld, so the budget was not applied at all")
	}
}

func TestABroadRuleCannotFloodANote(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 60; i++ {
		b.WriteString("- A standing preference number ")
		b.WriteString(strings.Repeat("y", i%11+1))
		b.WriteString("\n")
	}
	snap := compile(t, b.String())
	got := Select(snap, Trigger{Tool: "read", Targets: []string{"/srv/anything"}}, NewSeen(), Options{Matcher: stubMatcher})
	if len(got.Rules) > SelectLimit {
		t.Fatalf("selected %d rules, over the limit of %d", len(got.Rules), SelectLimit)
	}
	note, delivered := Annotate(Trigger{Tool: "read", Targets: []string{"/srv/anything"}}, got)
	if len(note) > NoteBudget {
		t.Fatalf("the note is %d bytes, over the %d budget", len(note), NoteBudget)
	}
	if !strings.Contains(note, "more not shown") {
		t.Fatalf("a truncated list did not announce its own bound:\n%s", note)
	}
	// A rule the render dropped was never on the wire, so it is not marked
	// delivered; and it is not lost either - its id is in the note as a
	// reference.
	deliveredSet := map[ID]bool{}
	for _, id := range delivered {
		deliveredSet[id] = true
	}
	if len(deliveredSet) == 0 {
		t.Fatal("no rule was delivered at all")
	}
	for _, rule := range got.Rules {
		if deliveredSet[rule.ID] {
			continue
		}
		if !strings.Contains(note, string(rule.ID)) {
			t.Errorf("rule %s was popped without a reference in the note", rule.ID)
		}
	}
	// Every line in the note is a whole rule: a rule cut to fit would read to
	// the model as if it were complete.
	for _, line := range strings.Split(note, "\n") {
		if strings.HasPrefix(line, "- ") && !strings.HasSuffix(line, ")") && !strings.Contains(line, "more not shown") {
			t.Fatalf("a line was cut rather than dropped whole: %q", line)
		}
	}
}

func TestAnErrorTriggerFiresOnlyOnAFailedOperation(t *testing.T) {
	snap := compile(t, "- Re-read the session file after a failure [triggers=error]\n- Read the file before every write\n")
	ok := Select(snap, Trigger{Targets: []string{"/srv/x"}}, NewSeen(), Options{Matcher: stubMatcher})
	bad := Select(snap, Trigger{Targets: []string{"/srv/x"}, Failed: true}, NewSeen(), Options{Matcher: stubMatcher})
	if len(ok.Rules) != 1 || strings.Contains(ok.Rules[0].Text, "after a failure") {
		t.Fatalf("the error rule fired on a successful operation: %+v", ok.Rules)
	}
	if len(bad.Rules) != 2 {
		t.Fatalf("want both rules on a failure, got %d", len(bad.Rules))
	}
}

func TestAToolTriggerFiresOnlyForThatTool(t *testing.T) {
	snap := compile(t, "- Patch the file rather than rewriting it [tools=patch]\n- Read before every write\n")
	write := Select(snap, Trigger{Tool: "write", Targets: []string{"/srv/x"}}, NewSeen(), Options{Matcher: stubMatcher})
	patch := Select(snap, Trigger{Tool: "patch", Targets: []string{"/srv/x"}}, NewSeen(), Options{Matcher: stubMatcher})
	if len(write.Rules) != 1 || strings.Contains(write.Rules[0].Text, "Patch the file") {
		t.Fatalf("a tool rule fired for the wrong tool: %+v", write.Rules)
	}
	if len(patch.Rules) != 2 {
		t.Fatalf("want both rules for patch, got %d", len(patch.Rules))
	}
}

func TestAnUnrecognisedTriggerWithholdsTheRule(t *testing.T) {
	snap := compile(t, "- Only during a release [triggers=vibes]\n")
	got := Select(snap, Trigger{Targets: []string{"/srv/x"}}, NewSeen(), Options{Matcher: stubMatcher})
	if len(got.Rules) != 0 {
		t.Fatalf("a rule whose trigger cannot be evaluated was delivered: %+v", got.Rules)
	}
}

func TestASeenSetSuppressesASecondDeliveryAndResetsOnDemand(t *testing.T) {
	snap := compile(t, "- Prefer tab-free diffs\n- A standing preference about naming\n")
	seen := NewSeen()
	event := Trigger{Targets: []string{"/srv/anything"}}

	first := Select(snap, event, seen, Options{Matcher: stubMatcher})
	if len(first.Rules) != 2 {
		t.Fatalf("want two rules on the first call, got %d", len(first.Rules))
	}
	seen.Mark(ids(first.Rules)...)

	second := Select(snap, event, seen, Options{Matcher: stubMatcher})
	if len(second.Rules) != 0 {
		t.Fatalf("a rule was delivered twice in one run: %+v", second.Rules)
	}
	if second.AlreadyDelivered != 2 {
		t.Errorf("AlreadyDelivered is %d, want 2", second.AlreadyDelivered)
	}

	seen.Reset()
	afterReset := Select(snap, event, seen, Options{Matcher: stubMatcher})
	if len(afterReset.Rules) != 2 {
		t.Fatalf("Reset did not make the rules eligible again: %+v", afterReset.Rules)
	}
}

func TestCarryUnionsADeliveredSetWithoutLosingWhatItAlreadyHad(t *testing.T) {
	first := NewSeen()
	first.Mark("ione")
	second := NewSeen()
	second.Mark("itwo")
	first.Carry(second)
	if !first.Delivered("ione") || !first.Delivered("itwo") {
		t.Fatalf("Carry dropped a remembered delivery: %+v", first.delivered)
	}
	if first.Len() != 2 {
		t.Fatalf("Carry produced %d ids, want 2", first.Len())
	}
}

func TestANilSeenSetIsHarmless(t *testing.T) {
	var seen *Seen
	seen.Mark("i1")
	if seen.Delivered("i1") {
		t.Error("a nil set reported a delivery")
	}
	seen.Carry(NewSeen())
	seen.Reset()
	if seen.Len() != 0 {
		t.Error("a nil set reported a length")
	}
}

func TestTheNoteSaysWhatItIsAndWhatItIsNot(t *testing.T) {
	snap := compile(t, "- Never truncate the session store\n")
	got := Select(snap, Trigger{Tool: "write", Targets: []string{"/srv/sessions/store.go"}}, NewSeen(), Options{Matcher: stubMatcher})
	note, delivered := Annotate(Trigger{Tool: "write", Targets: []string{"/srv/sessions/store.go"}}, got)
	if len(delivered) != 1 {
		t.Fatalf("delivered %d rules, want the one rendered rule", len(delivered))
	}
	for _, want := range []string{
		"<project_instructions",
		"MUST: Never truncate the session store",
		"(AGENTS.md:1)",
		"not",
		"enforcement",
		"</project_instructions>",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("the note is missing %q:\n%s", want, note)
		}
	}
	if !strings.HasPrefix(note, "\n\n") {
		t.Errorf("the note does not start on a fresh line, so it would be glued to the tool output: %q", note)
	}
}

func TestAnnotatingNothingProducesNoFrame(t *testing.T) {
	if note, _ := Annotate(Trigger{}, Selection{}); note != "" {
		t.Fatalf("an empty selection rendered a frame: %q", note)
	}
}

func ids(items []Instruction) []ID {
	out := make([]ID, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	return out
}

func TestSelectionCountsWhatItWithheld(t *testing.T) {
	snap := compile(t, "- One standing preference about naming\n- Two standing preferences about naming\n")
	got := Select(snap, Trigger{Targets: []string{"/srv/x"}}, NewSeen(), Options{Matcher: stubMatcher, Limit: 1})
	if len(got.Rules) != 1 || got.Withheld != 1 || got.Matched != 2 {
		t.Fatalf("counts are wrong: %+v", got)
	}
}

func TestTheStoreMergesSourcesInDeliveryOrder(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "AGENTS.md", "- Project rules\n")
	writeFile(t, dir, "memory/AGENTS.md", "- Workspace rules\n")
	store := NewStore(dir, "AGENTS.md", "memory/AGENTS.md")
	snap := store.Refresh()
	if len(snap.Instructions) != 2 {
		t.Fatalf("want two rules, got %d", len(snap.Instructions))
	}
	if snap.Instructions[0].Source != "AGENTS.md" || snap.Instructions[1].Source != "memory/AGENTS.md" {
		t.Fatalf("sources are out of delivery order: %+v", snap.Instructions)
	}
}

func TestDuplicateSourcesAreCompiledOnce(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "AGENTS.md", "- One rule\n")
	store := NewStore(dir, "AGENTS.md", "AGENTS.md", " AGENTS.md ")
	snap := store.Refresh()
	if len(snap.Instructions) != 1 {
		t.Fatalf("a repeated source was compiled %d times", len(snap.Instructions))
	}
	if got := store.Sources(); !reflect.DeepEqual(got, []string{"AGENTS.md"}) {
		t.Fatalf("sources are %q", got)
	}
}

func TestAMandatoryRuleIsDeliveredOnEveryMatchingOperation(t *testing.T) {
	snap := compile(t, "- Never truncate the session store\n- A standing preference about naming\n")
	seen := NewSeen()
	event := Trigger{Tool: "read", Targets: []string{"/srv/anything"}}

	first := Select(snap, event, seen, Options{Matcher: stubMatcher})
	seen.Mark(ids(first.Rules)...)

	second := Select(snap, event, seen, Options{Matcher: stubMatcher})
	if len(second.Rules) != 1 || second.Rules[0].Priority != Mandatory {
		t.Fatalf("a mandatory rule was suppressed by the delivered set: %+v", second.Rules)
	}
	if !seen.Delivered(first.Rules[0].ID) {
		t.Fatal("the mandatory rule was not marked, so the caller's record is wrong")
	}
}

func TestANoteThatCannotHoldEveryMandatoryRuleSaysSo(t *testing.T) {
	var b strings.Builder
	for i := 0; i < SelectLimit*3; i++ {
		b.WriteString("- Never do the thing number ")
		b.WriteString(strings.Repeat("z", i%13+1))
		b.WriteString("\n")
	}
	snap := compile(t, b.String())
	event := Trigger{Tool: "read", Targets: []string{"/srv/anything"}}
	got := Select(snap, event, NewSeen(), Options{Matcher: stubMatcher, Limit: SelectLimit * 3})
	note, delivered := Annotate(event, got)
	if len(note) > NoteBudget {
		t.Fatalf("the note is %d bytes, over the %d budget", len(note), NoteBudget)
	}
	if !strings.Contains(note, "more not shown") {
		t.Fatalf("a note that dropped rules did not say so:\n%s", note)
	}
	// The delivered ids are the caller's mark set, so they must name exactly
	// the rules the note rendered: nothing popped, nothing extra.
	renderedSet := map[ID]bool{}
	for _, rule := range got.Rules {
		renderedSet[rule.ID] = true
	}
	if len(delivered) == 0 {
		t.Fatal("no rule was delivered at all")
	}
	for _, id := range delivered {
		if !renderedSet[id] {
			t.Errorf("delivered id %s is not in the selection", id)
		}
	}
	if len(delivered) > len(got.Rules) {
		t.Errorf("delivered %d rules from a selection of %d", len(delivered), len(got.Rules))
	}
}

// The render-time budget trim must not retire a mandatory rule while a
// non-mandatory one is still there to pop: mandatory sits at the top of the
// selection, so it is the last thing that goes, and when it does go its id
// is referenced in the note rather than dropped silently.
func TestMandatoryRulesAreNotSilentlyPopped(t *testing.T) {
	var b strings.Builder
	// One mandatory rule with a long body, then enough filler rules under it
	// that the render trim has something to pop before it touches the
	// mandatory one.
	b.WriteString("# Test rules\n\n")
	b.WriteString("- MUST always report a refusal verbatim with a very long body of text that pushes the rendered note close to and past the byte budget when combined with the filler rules below it in the same note\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&b, "- rule %d: %s\n", i, strings.Repeat("filler ", 12))
	}
	snap := compile(t, b.String())
	event := Trigger{Tool: "read", Targets: []string{"/srv/anything"}}
	seen := NewSeen()
	got := Select(snap, event, seen, Options{Matcher: stubMatcher, Limit: 9})
	note, delivered := Annotate(event, got)
	if note == "" {
		t.Fatal("a note with a mandatory rule rendered nothing")
	}
	// Find the mandatory rule in the selection.
	var mandatoryID ID
	for _, rule := range got.Rules {
		if rule.Priority == Mandatory {
			mandatoryID = rule.ID
			break
		}
	}
	if mandatoryID == "" {
		t.Fatal("no mandatory rule in the selection")
	}
	inDelivered := false
	for _, id := range delivered {
		if id == mandatoryID {
			inDelivered = true
		}
	}
	if !inDelivered && !strings.Contains(note, string(mandatoryID)) {
		t.Errorf("mandatory rule %s was popped silently: neither delivered nor referenced", mandatoryID)
	}
	// Its text, if delivered, reads as MUST.
	if inDelivered && !strings.Contains(note, "MUST always report a refusal") {
		t.Errorf("the mandatory rule's text is missing from the note:\n%s", note)
	}
}

// Select records the ids of the rules it withholds, so the note can name
// them: a withheld rule is a reference, not a count alone.
func TestWithheldRulesCarryTheirIDs(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Test rules\n\n")
	for i := 0; i < SelectLimit+4; i++ {
		fmt.Fprintf(&b, "- rule %d: %s\n", i, strings.Repeat("content ", 8))
	}
	snap := compile(t, b.String())
	event := Trigger{Tool: "read", Targets: []string{"/srv/anything"}}
	got := Select(snap, event, NewSeen(), Options{Matcher: stubMatcher, Limit: SelectLimit})
	if got.Withheld != 4 {
		t.Fatalf("withheld = %d, want 4", got.Withheld)
	}
	if len(got.WithheldIDs) != 4 {
		t.Fatalf("withheld ids = %d, want 4", len(got.WithheldIDs))
	}
	note, _ := Annotate(event, got)
	for _, id := range got.WithheldIDs {
		if !strings.Contains(note, string(id)) {
			t.Errorf("withheld rule %s has no reference in the note", id)
		}
	}
}

// A rule cut at compile time must say so in the line the model reads: the
// delivered text is a truncation, and reading it as whole would mean obeying
// a rule nobody wrote. A whole rule carries no marker.
func TestLineOfMarksATruncatedRule(t *testing.T) {
	item := Instruction{ID: "i1", Text: "keep the builds local", Source: "AGENTS.md", Line: 7, Oversized: true}
	if line := lineOf(item); !strings.Contains(line, "truncated") {
		t.Errorf("lineOf = %q, want a truncation marker", line)
	}
	item.Oversized = false
	if line := lineOf(item); strings.Contains(line, "truncated") {
		t.Errorf("lineOf = %q, want no marker on a whole rule", line)
	}
}
