package subagent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/goal"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal/config"
)

// A registered tool that cannot do anything is the failure this whole feature
// would otherwise repeat: the browser tool answered every call with an error for
// 19 calls before anyone noticed, because nothing checks that a registered tool is
// reachable. So assert the wiring, not just the tool.
func TestSubagentsAreAttachedToTheRegistry(t *testing.T) {
	registry := tool.DefaultRegistryForUser("u")
	task, ok := registry.Get("subagent")
	if !ok {
		t.Fatal("the subagent tool is not registered")
	}
	wired, ok := task.(*tool.TaskTool)
	if !ok {
		t.Fatalf("the subagent tool is %T, want *tool.TaskTool", task)
	}
	if wired.Factory != nil {
		t.Fatal("a fresh registry already has a subagent factory; the tool is meant to be inert until a run attaches one")
	}
	Attach(registry, &Factory{})
	if wired.Factory == nil {
		t.Error("Attach left the subagent tool without a factory, so every call would fail")
	}
	if wired.MaxConcurrent != 5 {
		t.Errorf("concurrency ceiling is %d, want 5", wired.MaxConcurrent)
	}
}

// The child's tool list is the parent's minus the delegation tools: a child
// cannot delegate further, so subagent and research schemas would ride every
// child request for calls Translate refuses. Everything else survives,
// including question and the goal tools.
func TestChildRegistryDropsDelegationToolsOnly(t *testing.T) {
	parent := tool.DefaultRegistryForUser("u")
	for _, name := range []string{"subagent", "research"} {
		if _, ok := parent.Get(name); !ok {
			t.Fatalf("precondition: the parent should have the %s tool", name)
		}
	}
	child := (&Factory{User: "u"}).childRegistry()
	for _, name := range []string{"subagent", "research"} {
		if _, ok := child.Get(name); ok {
			t.Errorf("the child's registry still offers %q, which it cannot use", name)
		}
	}
	for _, want := range []string{"bash", "read", "write", "edit_line", "question", "create_goal", "get_goal", "update_goal"} {
		if _, ok := child.Get(want); !ok {
			t.Errorf("the child's registry lost %q", want)
		}
	}
	if got, want := len(child.Offered()), len(parent.Offered())-2; got != want {
		t.Errorf("child offers %d tools, want parent minus 2 = %d", got, want)
	}
}

// The child's brief opens with its role, once: a resumed child already
// carries it in the conversation it is continuing, and repeating it would
// shift every later prefix. The system prompt stays the parent's byte for
// byte, which is what lets the two share a cached prefix.
func TestChildBriefCarriesTheRoleOnce(t *testing.T) {
	for kind, roleStart := range rolePrompt {
		got := childBrief(kind, "do the thing", "", true)
		if !strings.HasPrefix(got, roleStart[:20]) {
			t.Errorf("%s child brief does not open with its role:\n%s", kind, got)
		}
		if !strings.HasSuffix(got, "do the thing") {
			t.Errorf("%s child brief lost the parent's brief:\n%s", kind, got)
		}
		if got := childBrief(kind, "carry on", "", false); got != "carry on" {
			t.Errorf("%s resumed brief was rewritten: %q", kind, got)
		}
	}
	// An unknown kind falls back rather than producing a child with no role at all.
	if got := childBrief("nonsense", "do the thing", "", true); !strings.HasPrefix(got, rolePrompt["general"][:20]) {
		t.Errorf("an unknown kind produced a brief with no role: %q", got)
	}
}

// The child's model config carries the parent's cache settings, or the
// child's requests cannot share the parent's cached prefix even where the
// provider supports it.
func TestChildModelConfigCarriesTheCacheSettings(t *testing.T) {
	provider := config.LLMProvider{
		URL:             "https://openrouter.ai/api/v1",
		APIKey:          "k",
		Model:           "m",
		PromptCacheMode: "aggressive",
		PromptCacheTTL:  "1h",
	}
	got := childModelConfig(provider)
	if got.PromptCacheMode != provider.PromptCacheMode {
		t.Errorf("PromptCacheMode = %q, want %q", got.PromptCacheMode, provider.PromptCacheMode)
	}
	if got.PromptCacheTTL != provider.PromptCacheTTL {
		t.Errorf("PromptCacheTTL = %q, want %q", got.PromptCacheTTL, provider.PromptCacheTTL)
	}
	if got.BaseURL != provider.URL || got.Model != provider.Model {
		t.Errorf("the provider config drifted: %s / %s", got.BaseURL, got.Model)
	}
}

// A budget stop and a crash are different facts, and the parent has to be able to
// tell them apart: a partial report presented as complete is how a model proceeds
// on a wrong belief.
func TestBudgetStopIsDistinguishedFromFailure(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errString("abandoned after 35 requests"), true},
		{errString("soft budget exhausted"), true},
		{errString("provider returned 500"), false},
		{errString("context deadline exceeded"), false},
	}
	for _, tc := range cases {
		if got := isBudgetStop(tc.err); got != tc.want {
			t.Errorf("isBudgetStop(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// The factory's children map was nil at every construction site since the tool
// was written, so the first task call in the daemon's life panicked with
// "assignment to entry in nil map" and took the process down. It survived
// because nothing called NewSubagent: the recorded sessions contain zero task
// calls, and no test reached this seam either.
//
// Built the way production builds it, with no children map, so the guard is
// what is under test rather than the test's own setup.
func TestNewSubagentWorksWithoutAnInitialisedChildrenMap(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &Factory{Store: store, ParentSession: "parent-1"}
	sub, id, err := f.NewSubagent("general")
	if err != nil {
		t.Fatalf("NewSubagent on a factory with a nil children map: %v", err)
	}
	if sub == nil {
		t.Fatal("NewSubagent returned no subagent")
	}
	if id == "" {
		t.Fatal("NewSubagent returned no id")
	}
	f.mu.Lock()
	child, tracked := f.children[id]
	f.mu.Unlock()
	if !tracked {
		t.Fatalf("child %s is not tracked, so its cost is never rolled into the parent", id)
	}
	if child.kind != "general" {
		t.Errorf("child kind is %q, want general", child.kind)
	}
}

// The id counter restarts with the process, but the sessions it issued do not
// disappear. Reusing an id overwrites the old child and makes the inbox treat
// the new report as a redelivery of the old one.
func TestNewSubagentSkipsIdsFromAPreviousProcess(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&sessionstore.Session{ID: "parent-1-sub-general-1", ParentID: "parent-1", Kind: "general", Version: 2}); err != nil {
		t.Fatal(err)
	}
	f := &Factory{Store: store, ParentSession: "parent-1"}
	_, id, err := f.NewSubagent("general")
	if err != nil {
		t.Fatal(err)
	}
	if id == "parent-1-sub-general-1" || !strings.HasPrefix(id, "parent-1-sub-general-") {
		t.Fatalf("id = %s, want a fresh id that still names the parent and kind", id)
	}
}

// The DeepSeek account provider authenticates from the encrypted grant, not from
// the profile's api key, and ResolveModel is what performs that. The child was
// built from the static profile instead, so a subagent sent the plain key and
// was answered 401 while the parent on the same turn succeeded.
//
// Proved through the seam rather than by checking a field: a resolver that
// fails has to be what stops the child, which only happens if the child asked
// it. If the child never consults ResolveModel it gets past this and fails
// somewhere else, at the transport, which is the 401.
func TestChildConsultTheParentCredentialResolver(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &Factory{
		Cfg:           &config.Config{},
		Store:         store,
		ParentSession: "p",
		ResolveModel: func(context.Context) (llm.ProviderConfig, error) {
			return llm.ProviderConfig{}, errors.New("resolver-was-consulted")
		},
		ProviderCfg: config.LLMProvider{URL: "http://127.0.0.1:1", Model: "m"},
	}
	sub, id, err := f.NewSubagent("general")
	if err != nil {
		t.Fatalf("NewSubagent: %v", err)
	}
	_, runErr := sub.Run(context.Background(), "say nothing", tool.RequestBudget{})
	if runErr == nil {
		t.Fatal("a child whose credential resolver failed still ran")
	}
	if !strings.Contains(runErr.Error(), "resolver-was-consulted") &&
		!strings.Contains(runErr.Error(), "resolve provider credentials") {
		t.Errorf("child error = %v, want it to name the credential resolver", runErr)
	}
	_ = id
}

// The child inherits what it used to be denied: its own compactor, the
// parent's project instruction rules, and the provider's reasoning effort
// vocabulary. A nil InstructionRules stays nil, which is the legal "no rules"
// construction a front-end that never wired one gets.
func TestChildRunnerConfigInheritsParentSetup(t *testing.T) {
	f := &Factory{
		Cfg:         &config.Config{SessionFile: t.TempDir()},
		ProviderCfg: config.LLMProvider{URL: "https://x", Model: "m", ContextLimit: 90000, MaxOutputTokens: 4000, ReasoningEfforts: []string{"low", "high"}, ReasoningDefault: "medium"},
	}
	c := &childAgent{factory: f, id: "p-sub-general-1", kind: "general"}

	cfg := c.runnerConfig(tool.RequestBudget{})
	if cfg.Compactor == nil {
		t.Fatal("child has no compactor: a sixty-request child rode destructive trims all the way")
	}
	if cfg.Compactor.ContextLimit != 90000 || cfg.Compactor.MaxOutputTokens != 4000 {
		t.Fatalf("child compactor limits = %d/%d, want the provider's 90000/4000", cfg.Compactor.ContextLimit, cfg.Compactor.MaxOutputTokens)
	}
	if len(cfg.ReasoningEfforts) != 2 || cfg.ReasoningDefault != "medium" {
		t.Fatalf("child reasoning vocabulary = %v/%q, want the provider's", cfg.ReasoningEfforts, cfg.ReasoningDefault)
	}
	if cfg.InstructionRules != nil {
		t.Fatal("an unwired factory must leave the child with no rules, not a phantom loader")
	}

	f.InstructionRules = func() instruction.Snapshot { return instruction.Snapshot{} }
	if cfg2 := c.runnerConfig(tool.RequestBudget{}); cfg2.InstructionRules == nil {
		t.Fatal("the factory's rule loader never reached the child")
	}
}

func TestParentLockedCarriesActiveGoal(t *testing.T) {
	dir := t.TempDir()
	store, err := goal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(goal.SessionKey("parent"), goal.Goal{
		Status:     goal.StatusActive,
		Invariants: []string{"no code copied from Gitflare"},
		Decisions:  []goal.Decision{{Choice: "faze", Rejected: "sqlite", Why: "single file"}},
	}); err != nil {
		t.Fatal(err)
	}
	f := &Factory{Cfg: &config.Config{SessionFile: dir}, ParentSession: "parent"}
	got := f.parentLocked()
	if !strings.Contains(got, "Invariant: no code copied from Gitflare") {
		t.Fatalf("parentLocked missing invariant, got %q", got)
	}
	if !strings.Contains(got, "Decision: faze (rejected: sqlite) (why: single file)") {
		t.Fatalf("parentLocked missing decision, got %q", got)
	}
}

func TestParentLockedSkipsMissingPausedAndUnconfigured(t *testing.T) {
	dir := t.TempDir()
	store, err := goal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(goal.SessionKey("parent"), goal.Goal{
		Status:     goal.StatusPaused,
		Invariants: []string{"should not surface"},
	}); err != nil {
		t.Fatal(err)
	}
	factory := &Factory{Cfg: &config.Config{SessionFile: dir}, ParentSession: "parent"}
	if got := factory.parentLocked(); got != "" {
		t.Fatalf("a paused goal's lock must not bind a child, got %q", got)
	}
	other := &Factory{Cfg: &config.Config{SessionFile: dir}, ParentSession: "someone-else"}
	if got := other.parentLocked(); got != "" {
		t.Fatalf("another session's goal must not bind this factory's children, got %q", got)
	}
	var bare Factory
	if got := bare.parentLocked(); got != "" {
		t.Fatalf("a factory with no config must inject nothing, got %q", got)
	}
}

func TestChildBriefCarriesParentConstraints(t *testing.T) {
	got := childBrief("general", "do the thing", "locked: no copying", true)
	if !strings.Contains(got, rolePrompt["general"]) {
		t.Fatalf("role prompt missing, got %q", got)
	}
	if !strings.Contains(got, "locked: no copying") {
		t.Fatalf("parent constraints missing, got %q", got)
	}
	if !strings.HasSuffix(got, "do the thing") {
		t.Fatalf("brief must come last, got %q", got)
	}
	if strings.Index(got, "locked: no copying") < strings.Index(got, rolePrompt["general"]) {
		t.Fatalf("constraints must sit between the role and the task, got %q", got)
	}
	if got := childBrief("general", "do the thing", "", true); strings.Contains(got, "locked:") {
		t.Fatalf("empty constraints must leave the shape unchanged, got %q", got)
	}
	if got := childBrief("general", "carry on", "locked: no copying", false); got != "carry on" {
		t.Fatalf("a resumed child must not re-read constraints, got %q", got)
	}
}

// After a restart the in-memory registry is empty, but the child session
// persists on disk with its kind recorded: a resume through a fresh factory
// must reconstruct the entry instead of failing with "no subagent with that
// id", and no other session may claim it.
func TestSubagentForRecoversFromDiskAfterRestart(t *testing.T) {
	store, err := sessionstore.New(filepath.Join(t.TempDir(), "sess"))
	if err != nil {
		t.Fatal(err)
	}
	f := &Factory{Store: store, ParentSession: "parent-1"}
	_, id, err := f.NewSubagent("explore")
	if err != nil {
		t.Fatal(err)
	}
	if _, saved := store.Load(id); saved != nil {
		t.Fatalf("child session did not persist: %v", saved)
	}
	revived := &Factory{Store: store, ParentSession: "parent-1"}
	child, err := revived.SubagentFor(id)
	if err != nil {
		t.Fatalf("a restarted process could not resume its child: %v", err)
	}
	if agent, ok := child.(*childAgent); !ok || agent.kind != "explore" {
		t.Fatalf("recovered child has the wrong kind: %#v", child)
	}
	other := &Factory{Store: store, ParentSession: "parent-2"}
	if _, err := other.SubagentFor(id); err == nil {
		t.Fatal("a different session claimed the child across the restart")
	}
	if _, err := revived.SubagentFor("parent-1-sub-explore-999"); err == nil {
		t.Fatal("an unknown id resolved to something")
	}
}

// A child inherits the parent's permission policy exactly. Delegation
// used to disable authorization, so a member prompt that persuaded the
// model to delegate got ungated bash, writes and secret use.
func TestChildInheritsParentAuthorization(t *testing.T) {
	asked := []string{}
	f := &Factory{
		Cfg:         &config.Config{SessionFile: t.TempDir()},
		ProviderCfg: config.LLMProvider{URL: "https://x", Model: "m"},
		NeedsAuthorization: func(name string, args map[string]any) bool {
			return name == "bash" || name == "write"
		},
		AuthorizeTool: func(ctx context.Context, callID, name string, args map[string]any) (bool, error) {
			asked = append(asked, name)
			return false, nil
		},
	}
	c := &childAgent{factory: f, id: "p-sub-general-1", kind: "general"}
	cfg := c.runnerConfig(tool.RequestBudget{})
	if cfg.NeedsAuthorization == nil || cfg.AuthorizeTool == nil {
		t.Fatal("child runner config lost the parent permission policy")
	}
	if !cfg.NeedsAuthorization("bash", nil) || cfg.NeedsAuthorization("read", nil) {
		t.Fatal("child gate table differs from the parent's")
	}
	allowed, err := cfg.AuthorizeTool(context.Background(), "c1", "bash", nil)
	if err != nil || allowed {
		t.Fatalf("child authorize = %v, %v, want parent denial honored", allowed, err)
	}
	if len(asked) != 1 || asked[0] != "bash" {
		t.Fatalf("parent approver asked about %v, want [bash]", asked)
	}
}
