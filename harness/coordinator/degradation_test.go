package coordinator

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

func TestDegradationRepeatedSuccessfulCallFolds(t *testing.T) {
	tracker := newDegradationTracker()
	call := llm.StreamedToolCall{Name: "read", Arguments: `{"summary":"Checking the file","path":"a.go"}`}
	for i := 1; i <= 5; i++ {
		note, due := tracker.noteSuccessfulCall(call)
		if i == 3 && note == "" {
			t.Fatal("third identical success carried no pacing note")
		}
		if i < 5 && due {
			t.Fatalf("fold due at %d identical successes, want 5", i)
		}
		if i == 5 && !due {
			t.Fatal("fifth identical success did not demand a fold")
		}
	}
	// A reworded summary is the same call.
	if callFingerprint("read", `{"summary":"One label","path":"a.go"}`) !=
		callFingerprint("read", `{"summary":"Another label","path":"a.go"}`) {
		t.Fatal("summary wording changed the call fingerprint")
	}
}

func TestDegradationAlternatingEventsReachFold(t *testing.T) {
	tracker := newDegradationTracker()
	// Pseudo, corrective, pseudo: alternating shapes must not route
	// around the fold the way exact-same-error guards allowed.
	if tracker.note("pseudo-call-unhealed", 2) {
		t.Fatal("fold due after one strong event")
	}
	if tracker.note("corrective", 1) {
		t.Fatal("fold due below threshold")
	}
	if !tracker.note("pseudo-call-healed", 1) {
		t.Fatal("alternating degradation did not reach the fold threshold")
	}
	tracker.progress()
	if tracker.foldDue() {
		t.Fatal("successful work did not decay the score")
	}
}

func TestDegradationSeedsFromPoisonedHistory(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "go"},
		{Role: llm.RoleAssistant, Content: "<function_calls><invoke name=\"bash\"><parameter name=\"command\">ls</parameter></invoke></function_calls>"},
		{Role: llm.RoleAssistant, Content: strings.Repeat("the same line again and again\n", 8)},
	}}
	if !newDegradationTracker().seedFromHistory(sess) {
		t.Fatal("poisoned recent history did not demand a pre-flight fold")
	}
	clean := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, Content: "done, tests pass"},
	}}
	if newDegradationTracker().seedFromHistory(clean) {
		t.Fatal("clean history demanded a fold")
	}
}

func TestPseudoCallVariantsDetectedAndStripped(t *testing.T) {
	variants := []string{
		"<FUNCTION_CALLS><INVOKE NAME='bash'><PARAMETER NAME='command'>ls</PARAMETER></INVOKE></FUNCTION_CALLS>",
		"<|DSML| calls><invoke name = bash><parameter name = command>ls</parameter></invoke>",
		"```json\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n```",
	}
	for _, variant := range variants {
		if !containsPseudoCall(variant) {
			t.Errorf("variant not detected: %q", variant)
		}
		if stripped := stripPseudoNoise("before\n" + variant + "\nafter"); strings.Contains(stripped, "ls") && !strings.Contains(stripped, "before") {
			t.Errorf("variant not stripped: %q", stripped)
		}
	}
	// Discussing the shapes in prose is not a call.
	if containsPseudoCall("the invoke element carries a parameter for each argument") {
		t.Error("prose discussion detected as a pseudo call")
	}
}

func TestCollapseRepeatedProseShapes(t *testing.T) {
	sentence := strings.Repeat("This exact sentence keeps coming back. ", 8)
	if _, ok := collapseRepeatedProse(sentence); !ok {
		t.Error("repeated sentence did not collapse")
	}
	block := strings.Repeat("first line of the block\nsecond line of the block\n", 5)
	if _, ok := collapseRepeatedProse(block); !ok {
		t.Error("repeated two-line block did not collapse")
	}
	normal := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"
	if _, ok := collapseRepeatedProse(normal); ok {
		t.Error("ordinary list collapsed")
	}
}

func TestRunBatchDedupesReadOnlyDuplicatesOnly(t *testing.T) {
	call := llm.StreamedToolCall{Name: runBatchToolName, Arguments: `{"calls":[
		{"tool":"read","arguments":{"summary":"Checking one","path":"a.go"}},
		{"tool":"read","arguments":{"summary":"Checking again","path":"a.go"}},
		{"tool":"write","arguments":{"path":"b.go","content":"x"}},
		{"tool":"write","arguments":{"path":"b.go","content":"x"}}
	]}`}
	units, spec, errMsg := expandRunBatchScript(call)
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if len(units) != 3 || len(spec.tools) != 3 {
		t.Fatalf("units = %d tools = %v, want duplicate read dropped, writes kept", len(units), spec.tools)
	}
}

func TestUserAndWorkspaceSnapshotsPinPerEpoch(t *testing.T) {
	r := &Runner{cfg: RunnerConfig{SystemPrompt: "STATIC", WorkDir: "/srv/one"}}
	sess := &sessionstore.Session{UserFirstName: "First", UserTimezone: "Europe/Berlin"}
	first := r.systemPrompt(sess)
	sess.UserFirstName = "Second"
	r.cfg.WorkDir = "/srv/two"
	if again := r.systemPrompt(sess); again != first {
		t.Fatalf("pinned prefix flipped mid-epoch:\n%s\n---\n%s", first, again)
	}
	sess.PrefixRewrites++
	if refreshed := r.systemPrompt(sess); refreshed == first {
		t.Fatal("fold epoch did not refresh pinned snapshots")
	}
}

func TestEmptySnapshotsStayPinned(t *testing.T) {
	r := &Runner{envBlock: func() string { return "" }}
	sess := &sessionstore.Session{}
	if got := r.envSnapshot(sess); got != "" || !sess.EnvSnapshotPinned {
		t.Fatalf("empty env snapshot not pinned: %q pinned=%v", got, sess.EnvSnapshotPinned)
	}
	r.envBlock = func() string { return "<environment>late</environment>" }
	if got := r.envSnapshot(sess); got != "" {
		t.Fatalf("empty env snapshot re-rendered mid-epoch: %q", got)
	}
	sess.BondSnapshotPinned = true
	sess.BondSnapshotEpoch = sess.PrefixRewrites
	if got := r.bondSnapshot(sess); got != "" {
		t.Fatalf("empty bond snapshot re-rendered mid-epoch: %q", got)
	}
}

func TestCacheSignatureSeesIdentityFields(t *testing.T) {
	base := []llm.Item{{Kind: "tool_call", Role: llm.RoleAssistant, CallID: "c1", Name: "read", Args: "{}"}}
	variants := []llm.Item{
		{Kind: "tool_call", Role: llm.RoleUser, CallID: "c1", Name: "read", Args: "{}"},
		{Kind: "tool_call", Role: llm.RoleAssistant, CallID: "c2", Name: "read", Args: "{}"},
		{Kind: "tool_call", Role: llm.RoleAssistant, CallID: "c1", Name: "bash", Args: "{}"},
		{Kind: "tool_call", Role: llm.RoleAssistant, CallID: "c1", Name: "read", Args: "{}", Images: []string{"a.png"}},
		{Kind: "tool_calls", Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read", Args: "{}"}}},
	}
	for i, variant := range variants {
		if cacheSignature(base) == cacheSignature([]llm.Item{variant}) {
			t.Errorf("variant %d hashed identically", i)
		}
	}
}

func TestRunBatchFrozenInToolWindow(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry(), cfg: RunnerConfig{ToolSummaries: true}}
	sess := &sessionstore.Session{}
	if notice := r.syncToolWindow(sess); notice != "" {
		t.Fatalf("first sync announced: %q", notice)
	}
	found := false
	for _, d := range sess.ToolWindow.Declarations {
		if d.Name == runBatchToolName {
			found = true
		}
	}
	if !found {
		t.Fatal("run_batch not frozen in the tool window")
	}
}
