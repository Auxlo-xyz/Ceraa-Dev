package telegram

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/permission"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/miniapp"
)

// A tool toggle that only persisted is a stored intention, not a permission.
// The running manager is seeded from state once at startup, so without this the
// dashboard reported success and the next run still asked.
func TestDashboardToolToggleReachesTheRunningManager(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	permission.Default = permission.NewManager()
	defer func() { permission.Default = permission.NewManager() }()

	if err := webSetToolAllowed("bash", true); err != nil {
		t.Fatalf("allow bash: %v", err)
	}
	// A fresh request for the same tool must short-circuit to allowAlways
	// without anyone answering it. The assertion is the wait: a request that asks
	// for a decision runs out the clock. The timeout is a second rather than the
	// manager's default five minutes so a regression fails in a second instead of
	// hanging the suite for five.
	decision, err := permission.Default.Create(t.Context(), "web", "req-1", "bash", time.Second, nil)
	if err != nil {
		t.Fatalf("an allowed tool still asked for permission: %v", err)
	}
	if decision != "allowAlways" {
		t.Fatalf("decision = %q, want allowAlways", decision)
	}

	if err := webSetToolAllowed("bash", false); err != nil {
		t.Fatalf("deny bash: %v", err)
	}
	if _, err := permission.Default.Create(t.Context(), "web", "req-2", "bash", time.Second, nil); err == nil {
		t.Fatal("clearing the toggle left the tool allowed in the running manager")
	}
	if defaultState.alwaysAllowed("bash") {
		t.Fatal("clearing the toggle left it persisted")
	}
}

// Saving a profile the page can only partly describe must not blank the fields
// the page cannot show. The form carries six of the ten; the cache TTL, the
// subscription and the Hermes provider were being zeroed on every edit.
func TestSavingAProfileKeepsFieldsTheFormCannotShow(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	store := config.NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	if err := store.Update(func(cfg *config.Config) error {
		cfg.ProviderProfiles = map[string]config.ProviderProfile{
			"house": {
				URL:             "https://old.example/v1",
				APIKey:          "secret",
				Model:           "old-model",
				PromptCacheMode: "auto-prefix",
				PromptCacheTTL:  "1h",
				Subscription:    "chatgpt",
				HermesProvider:  "openai",
			},
		}
		return nil
	}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	previous := providers
	providers = newProviderState(store)
	defer func() { providers = previous }()

	// Same origin, new path: an ordinary edit. Moving the origin is a
	// different act with its own guard, tested below.
	if err := webSaveProvider("house", map[string]any{
		"endpoint": "https://old.example/v2",
		"model":    "new-model",
	}); err != nil {
		t.Fatalf("save provider: %v", err)
	}

	saved, ok := providers.profiles()["house"]
	if !ok {
		t.Fatal("the profile was not stored")
	}
	if saved.Model != "new-model" || saved.URL != "https://old.example/v2" {
		t.Fatalf("the fields the form carries did not land: %+v", saved)
	}
	if saved.PromptCacheTTL != "1h" {
		t.Errorf("PromptCacheTTL = %q, want 1h: a field the form never sends must survive an edit", saved.PromptCacheTTL)
	}
	if saved.Subscription != "chatgpt" {
		t.Errorf("Subscription = %q, want chatgpt", saved.Subscription)
	}
	if saved.HermesProvider != "openai" {
		t.Errorf("HermesProvider = %q, want openai", saved.HermesProvider)
	}
	if saved.APIKey != "secret" {
		t.Errorf("APIKey was blanked by an edit that did not include one")
	}
	if saved.PromptCacheMode != "auto-prefix" {
		t.Errorf("PromptCacheMode = %q, want it kept when the body omits it", saved.PromptCacheMode)
	}
}

// A field the body does carry still overrides. The merge above must not turn
// into "never change anything".
func TestSavingAProfileStillAppliesEveryFieldTheFormSends(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	store := config.NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	if err := store.Update(func(cfg *config.Config) error {
		cfg.ProviderProfiles = map[string]config.ProviderProfile{
			"house": {URL: "https://old.example/v1", Model: "old-model", PromptCacheTTL: "1h"},
		}
		return nil
	}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	previous := providers
	providers = newProviderState(store)
	defer func() { providers = previous }()

	if err := webSaveProvider("house", map[string]any{
		"endpoint":      "https://new.example/v1",
		"model":         "new-model",
		"reasoning":     "high",
		"context_limit": 200000.0,
		"output_cap":    32000.0,
		"cache_mode":    "off",
		"api_key":       "rotated",
	}); err != nil {
		t.Fatalf("save provider: %v", err)
	}
	saved := providers.profiles()["house"]
	if saved.Reasoning != "high" || saved.ContextLimit != 200000 || saved.MaxOutputTokens != 32000 {
		t.Fatalf("the form's own fields did not land: %+v", saved)
	}
	if saved.PromptCacheMode != "off" {
		t.Fatalf("PromptCacheMode = %q, want the body's off", saved.PromptCacheMode)
	}
	if saved.APIKey != "rotated" {
		t.Fatalf("APIKey = %q, want the new key", saved.APIKey)
	}
	if saved.PromptCacheTTL != "1h" {
		t.Fatalf("PromptCacheTTL = %q, want the unmentioned field kept", saved.PromptCacheTTL)
	}
}

// The dashboard's Stop button is wired to the bot's canceller, so the two are
// one control rather than a button that posts to a route nobody serves. This
// asserts the seam webControl installs, because the button being enabled is
// worthless if the function behind it is absent.
func TestTheStopControlIsWiredToTheRunningBot(t *testing.T) {
	var cfg miniapp.Config
	webControl(&cfg, "test-token", func() string { return "" })
	if cfg.StopActiveRun == nil {
		t.Fatal("the surface exposes a Stop button with nothing behind it")
	}
	if cfg.SubscriptionAction == nil {
		t.Fatal("the subscription sheet has no backend wired")
	}
	var cancelled bool
	activeRuns.Store(int64(777), &activeRun{
		cancel:    func() { cancelled = true },
		stop:      func() { cancelled = true },
		sessionID: "ses-dash",
	})
	t.Cleanup(func() { activeRuns.Delete(int64(777)) })

	stopped, sessionID := cfg.StopActiveRun(777)
	if !stopped || !cancelled {
		t.Fatalf("stop through the control surface did not reach the run: stopped=%v cancelled=%v", stopped, cancelled)
	}
	if sessionID != "ses-dash" {
		t.Fatalf("session = %q, want ses-dash", sessionID)
	}
}

// Mounting a project root is a control on this surface, so it has to land on
// this surface's session. It wrote under the Telegram chat id instead, which
// selected a project the dashboard never ran in and left its own marker naming
// whatever that chat had.
func TestProjectRootIsMountedForTheWebSessionNotTheTelegramChat(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	root := configuredWorkspaceRoot()
	if err := os.MkdirAll(filepath.Join(root, "widget"), 0o755); err != nil {
		t.Fatalf("create project: %v", err)
	}

	if err := webSetProject(filepath.Join(root, "widget")); err != nil {
		t.Fatalf("mount project: %v", err)
	}
	if got := defaultState.projectForSession(miniapp.WebSessionID); got != filepath.Join(root, "widget") {
		t.Fatalf("the web session project = %q, want the mounted root", got)
	}
	// The Telegram chat's own selection must be untouched: the dashboard is not
	// where a chat's working directory is chosen. project() falls back to the
	// workspace root when nothing is set, so the map is what has to be checked.
	chatKey := strconv.FormatInt(defaultState.allowedUserID(), 10)
	defaultState.mu.RLock()
	moved, ok := defaultState.Projects[chatKey]
	defaultState.mu.RUnlock()
	if ok && moved != "" {
		t.Fatalf("mounting from the dashboard set the Telegram chat project to %q", moved)
	}
}

// And the marker the page draws has to be the one it just mounted, which means
// reading it back under the same key it was written.
func TestProjectListingReportsTheRootThisSurfaceMounted(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	root := configuredWorkspaceRoot()
	if err := os.MkdirAll(filepath.Join(root, "gadget"), 0o755); err != nil {
		t.Fatalf("create project: %v", err)
	}
	// A Telegram chat project set the old way, to prove the listing ignores it.
	if err := defaultState.setProject(defaultState.allowedUserID(), root); err != nil {
		t.Fatalf("set chat project: %v", err)
	}
	if err := webSetProject(filepath.Join(root, "gadget")); err != nil {
		t.Fatalf("mount project: %v", err)
	}

	listed, err := webProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if got := listed["current"]; got != filepath.Join(root, "gadget") {
		t.Fatalf("current = %v, want the root the surface mounted", got)
	}
	entries, _ := listed["entries"].([]string)
	found := false
	for _, entry := range entries {
		if entry == "gadget" {
			found = true
		}
	}
	if !found {
		t.Fatalf("a directory inside the workspace root is not listed: %v", entries)
	}
}

// The manual compaction button pays for a summary. Not saving it means the
// summary is discarded when the request ends and the next run re-reads the full
// history, so the transcript on disk is asserted, not just the reply.
func TestManualCompactionPersistsTheSummaryItPaidFor(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	var requests atomic.Int32
	const checkpoint = "CHECKPOINT SUMMARY\n\n" +
		"## Immediate State\nFixing the index, next run the tests.\n" +
		"## Objective\nFix the index.\n" +
		"## Progress\nRead the index code.\n" +
		"## Workstreams\nIndex fix in progress.\n" +
		"## In-flight & Blocked\nNothing running.\n" +
		"## Errors & Fixes\nNone.\n" +
		"## Tool Outcomes\nNone recorded.\n" +
		"## Verification State\nUnverified.\n" +
		"## User's consistent remarks\nNone given.\n" +
		"## Relevant Files\ntypes.ts holds the index.\n" +
		"## Decisions\nFix in place.\n" +
		"## Superseded State\nNone.\n" +
		"## Open Decisions\nNone.\n" +
		"## Do Not Do\nNone.\n" +
		"## Next Steps\nRun the tests.\n" +
		"## Handoff\nRun the tests, at harness/coordinator/liverequest_test.go, nothing blocked.\n" +
		"## Design Lessons Learnt\nName things once.\n" +
		"## Findings\nNone.\n" +
		"## Key References\ntypes.ts.\n" +
		"## Memory Harvest\n- none\n"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": checkpoint}}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer provider.Close()

	// Written at the path config.Load reads, which is CERAA_HOME/config.json and
	// is the same file the stubbed provider state points at. Seeding a store
	// somewhere else would leave the code under test reading a different config.
	dir := t.TempDir()
	cfgStore := config.NewStoreAt(filepath.Join(os.Getenv("CERAA_HOME"), "config.json"))
	if err := cfgStore.Update(func(cfg *config.Config) error {
		cfg.LLM = config.LLMProvider{
			URL:             provider.URL,
			APIKey:          "test",
			Model:           "test",
			ContextLimit:    200000,
			MaxOutputTokens: 4096,
		}
		cfg.SessionFile = dir
		return nil
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	// Long enough that selectMessageUnits leaves a head to summarise. Keep is
	// 25000 tokens, so the filler below is sized well past it.
	filler := strings.Repeat("archive this stretch of the conversation. ", 400)
	messages := []sessionstore.Message{{Role: llm.RoleUser, Content: filler}}
	for i := 0; i < 4; i++ {
		messages = append(messages,
			sessionstore.Message{Role: llm.RoleUser, Content: filler},
			sessionstore.Message{Role: llm.RoleAssistant, Content: "working on it"},
		)
	}
	if err := store.Save(&sessionstore.Session{ID: "ses-compact", Version: 1, Messages: messages}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	result, err := webTriggerCompaction("ses-compact")
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if result["compacted"] != true {
		t.Fatalf("compacted = %v, want true", result["compacted"])
	}
	if requests.Load() == 0 {
		t.Fatal("no provider request was made, so nothing was summarised")
	}

	// Re-read through a fresh store: this is what the next run sees.
	reloaded, err := sessionstore.New(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sess, err := reloaded.Load("ses-compact")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	summaries := 0
	for _, message := range sess.Messages {
		if message.Compaction != nil && strings.Contains(message.Compaction.Memory, "CHECKPOINT SUMMARY") {
			summaries++
		}
	}
	if summaries == 0 {
		t.Fatalf("the summary was not written to disk; the session still holds %d messages and no checkpoint", len(sess.Messages))
	}
	// Folded user turns ride back capped at 200 chars, so the count can
	// hold while the bytes collapse: shortening is measured in bytes.
	before, after := 0, 0
	for _, message := range messages {
		before += len(message.Content)
	}
	for _, message := range sess.Messages {
		after += len(message.Content)
	}
	if after >= before {
		t.Fatalf("the transcript was not shortened: %d bytes, was %d", after, before)
	}
}

// The button compacts in-band by default: over the same request a run would
// send, so the summary comes from the warm conversation rather than a cold
// copy of it. The request therefore carries the tool catalogue and ends with
// the compaction instruction.
func TestManualCompactionGoesInBandByDefault(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	var bodies []map[string]any
	const checkpoint = "## Immediate State\nFixing the index, next run the tests.\n" +
		"## Objective\nFix the index.\n" +
		"## Progress\nRead the index code.\n" +
		"## Workstreams\nIndex fix in progress.\n" +
		"## In-flight & Blocked\nNothing running.\n" +
		"## Errors & Fixes\nNone.\n" +
		"## Tool Outcomes\nNone recorded.\n" +
		"## Verification State\nUnverified.\n" +
		"## User's consistent remarks\nNone given.\n" +
		"## Relevant Files\ntypes.ts holds the index.\n" +
		"## Decisions\nFix in place.\n" +
		"## Superseded State\nNone.\n" +
		"## Open Decisions\nNone.\n" +
		"## Do Not Do\nNone.\n" +
		"## Next Steps\nRun the tests.\n" +
		"## Handoff\nRun the tests, at harness/coordinator/liverequest_test.go, nothing blocked.\n" +
		"## Design Lessons Learnt\nName things once.\n" +
		"## Findings\nNone.\n" +
		"## Key References\ntypes.ts.\n" +
		"## Memory Harvest\n- none\n"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		bodies = append(bodies, decoded)
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": checkpoint}}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer provider.Close()

	dir := t.TempDir()
	cfgStore := config.NewStoreAt(filepath.Join(os.Getenv("CERAA_HOME"), "config.json"))
	if err := cfgStore.Update(func(cfg *config.Config) error {
		cfg.LLM = config.LLMProvider{
			URL:             provider.URL,
			APIKey:          "test",
			Model:           "test",
			ContextLimit:    200000,
			MaxOutputTokens: 4096,
		}
		cfg.SessionFile = dir
		return nil
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	filler := strings.Repeat("archive this stretch of the conversation. ", 400)
	messages := []sessionstore.Message{{Role: llm.RoleUser, Content: filler}}
	for i := 0; i < 4; i++ {
		messages = append(messages,
			sessionstore.Message{Role: llm.RoleUser, Content: filler},
			sessionstore.Message{Role: llm.RoleAssistant, Content: "working on it"},
		)
	}
	if err := store.Save(&sessionstore.Session{ID: "ses-compact-inband", Version: 1, Messages: messages}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	result, err := webTriggerCompaction("ses-compact-inband")
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if result["compacted"] != true {
		t.Fatalf("compacted = %v, want true", result["compacted"])
	}
	if len(bodies) == 0 {
		t.Fatal("no request reached the provider")
	}
	first := bodies[0]
	tools, hasTools := first["tools"]
	if !hasTools {
		t.Fatal("the button compacted cold: the first request carries no tool catalogue")
	}
	if toolsList, ok := tools.([]any); !ok || len(toolsList) == 0 {
		t.Fatalf("the tool catalogue is empty: %v", tools)
	}
	sent, _ := first["messages"].([]any)
	if len(sent) == 0 {
		t.Fatal("the request carries no messages")
	}
	last, _ := sent[len(sent)-1].(map[string]any)
	content, _ := last["content"].(string)
	if !strings.Contains(content, "Record what you need to remember from everything above") {
		t.Errorf("the last message is not the compaction instruction: %.120q", content)
	}
	if first["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want none", first["tool_choice"])
	}
}

// A session id that does not exist is an error, not "nothing to compact". Load
// answers an unknown id with an empty session, so the button used to report a
// successful no-op for a conversation that was never there.
func TestCompactingASessionThatDoesNotExistIsAnError(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	dir := t.TempDir()
	cfgStore := config.NewStoreAt(filepath.Join(os.Getenv("CERAA_HOME"), "config.json"))
	if err := cfgStore.Update(func(cfg *config.Config) error {
		cfg.SessionFile = dir
		return nil
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	if _, err := webTriggerCompaction("ses-never-existed"); err == nil {
		t.Fatal("compacting a session that does not exist reported success")
	}
}

// The dashboard rendered the context window straight from cfg.LLM.ContextLimit,
// and that is the wrong block as well as the wrong value. An active provider
// profile states its own limit and mergeProfile folds it onto the base, so the
// limit in force is the profile's while the base block still reads zero. Reading
// the base reported the fallback for a provider that says 200k: a plausible
// wrong number, which is worse than the obvious "0k tok" this replaced.
//
// The configured base is still reported raw, because that is the row the operator
// edits. What may be displayed is the effective one.
func TestTheDashboardReportsAContextLimitTheRunnerWouldActuallyUse(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)

	// The reported case: a provider profile that states a window, selected, with
	// the base block left unset.
	store := config.NewStoreAt(filepath.Join(dir, "config.json"))
	err := store.Update(func(cfg *config.Config) error {
		cfg.ActiveProvider = "codex"
		cfg.ProviderProfiles = map[string]config.ProviderProfile{
			"codex": {ContextLimit: 200000, Model: "gpt-6-luna"},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed an active provider profile: %v", err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.LLM.ContextLimit != 0 {
		t.Fatalf("the fixture needs the base block unset, got %d", cfg.LLM.ContextLimit)
	}
	if got := cfg.ActiveLLM().ContextLimit; got != 200000 {
		t.Fatalf("the merged view should carry the profile's limit, got %d", got)
	}

	params := webRunParams()
	configured, _ := params["context_limit"].(int)
	effective, _ := params["context_limit_effective"].(int)
	source, _ := params["context_limit_source"].(string)

	if configured != 200000 {
		t.Errorf("configured context_limit = %d, want active profile 200000", configured)
	}
	if effective != 200000 {
		t.Errorf("effective context limit = %d, want the profile's 200000; reporting the floor here is a plausible wrong number", effective)
	}
	if source != string(llm.ContextFromProfile) {
		t.Errorf("context limit source = %q, want %q", source, llm.ContextFromProfile)
	}
}

// With no profile and no configured limit the runner falls back rather than
// running on zero, and the dashboard has to say the floor was used rather than
// leave a bare number that looks measured.
func TestTheDashboardNamesTheContextLimitFloorWhenNothingStates(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	if got, _ := config.Load(); got.LLM.ContextLimit != 0 {
		t.Fatalf("the fixture assumes context_limit is unset by default, got %d", got.LLM.ContextLimit)
	}

	params := webRunParams()
	effective, _ := params["context_limit_effective"].(int)
	source, _ := params["context_limit_source"].(string)
	if effective != llm.FallbackContextWindow {
		t.Errorf("effective context limit = %d, want the fallback %d; a zero here is what put 0k on the screen",
			effective, llm.FallbackContextWindow)
	}
	if source != string(llm.ContextFromDefault) {
		t.Errorf("context limit source = %q, want %q", source, llm.ContextFromDefault)
	}

	// With no active profile there is nowhere honest to store a profile-scoped
	// limit; it must not be written to a synthetic default/base profile.
	if err := webSetRunParams(map[string]any{"context_limit": float64(200000)}); err == nil {
		t.Fatal("set context_limit without an active profile was accepted")
	}
	if err := providers.setProfile("work", config.ProviderProfile{URL: "https://work.example/v1", Model: "configured-model"}); err != nil {
		t.Fatal(err)
	}
	if err := providers.setActive("work"); err != nil {
		t.Fatal(err)
	}
	if err := webSetRunParams(map[string]any{"context_limit": float64(200000)}); err != nil {
		t.Fatalf("set context_limit: %v", err)
	}
	params = webRunParams()
	if effective, _ := params["context_limit_effective"].(int); effective != 200000 {
		t.Errorf("effective context limit after configuring one = %d, want 200000", effective)
	}
	if source, _ := params["context_limit_source"].(string); source != string(llm.ContextFromProfile) {
		t.Errorf("source after configuring a limit = %q, want %q", source, llm.ContextFromProfile)
	}
}

// The always-allow list outlives the tools it names: script,
// fts_search, browser_text and browser_html were all deleted while their
// entries stayed in bridge-state.json, and the menu showed 29 allowed against
// 25 registered. Those rows cannot be untoggled from the page either, because
// webSetToolAllowed refuses unknown names, so they would sit there forever
// without this filter.
func TestWebToolsOmitsToolsThatNoLongerExist(t *testing.T) {
	old := defaultState
	defaultState = &bridgeState{AlwaysAllow: map[string]bool{
		"bash": true, "script": true, "fts_search": true,
		"browser_text": true, "browser_html": true,
	}}
	defer func() { defaultState = old }()
	allowed, inventory, err := webTools()
	if err != nil {
		t.Fatal(err)
	}
	for _, dead := range []string{"script", "fts_search", "browser_text", "browser_html"} {
		for _, name := range allowed {
			if name == dead {
				t.Errorf("%q is allowed but no longer registered", dead)
			}
		}
	}
	known := map[string]bool{}
	for _, e := range inventory {
		known[e.Name] = true
	}
	for _, name := range allowed {
		if !known[name] {
			t.Errorf("allowed %q is not in the inventory the page builds toggles from", name)
		}
	}
	if len(allowed) == 0 {
		t.Error("bash is registered and allowed, so the filter dropped everything")
	}
}

// The file browser is confined by routing, not by a ".." prefix check: the
// collapsed path must name files/ or workspace/, and anything else is refused.
// A prefix check for "/.." after Clean("/"+rel) could never fire, so it
// pretended to guard what the switch actually guards. These pin the refusals
// at the switch.
func TestWebFilesRefusesEscapesAndForeignRoots(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	t.Setenv("CERAA_FILES_DIR", filepath.Join(dir, "files"))
	t.Setenv("CERAA_WORKSPACE_ROOT", filepath.Join(dir, "workspace"))
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../etc", "../../etc/passwd", "/etc/passwd", "..", "secret", "other/x"} {
		if _, err := webFiles(rel); err == nil {
			t.Errorf("webFiles(%q) succeeded, want refusal", rel)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "files", "note.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := webFiles("files"); err != nil {
		t.Errorf("webFiles(files) failed: %v", err)
	}
}

// The editor shares the browser's confinement by construction (one
// webFileRoot), so the pins here cover the moves a confinement change could
// break: a read inside the roots, refusals on both directions, binary and
// directory refusals, subdirectory creation on write, and symlink safety.
func webEditorEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	t.Setenv("CERAA_FILES_DIR", filepath.Join(dir, "files"))
	t.Setenv("CERAA_WORKSPACE_ROOT", filepath.Join(dir, "workspace"))
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWebFileEditorReadsAndRefuses(t *testing.T) {
	dir := webEditorEnv(t)
	if err := os.WriteFile(filepath.Join(dir, "files", "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := webReadFile("files/note.txt")
	if err != nil || got != "hello" {
		t.Fatalf("webReadFile(files/note.txt) = (%q, %v)", got, err)
	}
	for _, rel := range []string{"../etc", "../../etc/passwd", "/etc/passwd", "secret", "other/x", "workspace", "files"} {
		if _, err := webReadFile(rel); err == nil {
			t.Errorf("webReadFile(%q) succeeded, want refusal", rel)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace", "blob.bin"), []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := webReadFile("workspace/blob.bin"); err == nil {
		t.Errorf("webReadFile opened a binary file")
	}
	if err := os.WriteFile(filepath.Join(dir, "files", "big.txt"), make([]byte, webFileEditLimit+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := webReadFile("files/big.txt"); err == nil {
		t.Errorf("webReadFile opened an oversized file")
	}
}

func TestWebFileEditorWritesConfinable(t *testing.T) {
	dir := webEditorEnv(t)
	for _, rel := range []string{"../etc", "../../etc/passwd", "/etc/passwd", "secret", "other/x", "workspace", "files"} {
		if err := webWriteFile(rel, "x"); err == nil {
			t.Errorf("webWriteFile(%q) succeeded, want refusal", rel)
		}
	}
	if err := webWriteFile("workspace/deep/new.txt", "made"); err != nil {
		t.Fatalf("webWriteFile new file: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "workspace", "deep", "new.txt"))
	if err != nil || string(data) != "made" {
		t.Fatalf("written file = (%q, %v)", data, err)
	}
	if err := webWriteFile("workspace/deep/new.txt", "again"); err != nil {
		t.Fatalf("webWriteFile rewrite: %v", err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "workspace", "deep", "new.txt"))
	if err != nil || string(data) != "again" {
		t.Fatalf("rewritten file = (%q, %v)", data, err)
	}
	if err := webWriteFile("workspace/over.bin", strings.Repeat("a", webFileEditLimit+1)); err == nil {
		t.Errorf("webWriteFile accepted oversized content")
	}
}

func TestWebFileEditorRefusesSymlinks(t *testing.T) {
	dir := webEditorEnv(t)
	victim := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(victim, []byte("victim"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "workspace", "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := webWriteFile("workspace/link.txt", "clobbered"); err == nil {
		t.Fatalf("webWriteFile wrote through a symlink")
	}
	data, err := os.ReadFile(victim)
	if err != nil || string(data) != "victim" {
		t.Fatalf("symlink target = (%q, %v), want untouched", data, err)
	}
}

func TestWebFileEditorKeepsExistingMode(t *testing.T) {
	dir := webEditorEnv(t)
	target := filepath.Join(dir, "workspace", "priv.txt")
	if err := os.WriteFile(target, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := webWriteFile("workspace/priv.txt", "two"); err != nil {
		t.Fatalf("webWriteFile: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode after write = %v, want 0600 kept", info.Mode().Perm())
	}
}

// The activity board's git fold: two days of records, one binary file (the
// "-" numstat row counts as a file but adds no lines), and a record without
// numstat lines that still counts its commit.
func TestParseGitActivityAggregatesByDay(t *testing.T) {
	rec := func(hash, day, at, subject string, numstat ...string) string {
		lines := append([]string{hash + "\x1f" + day + "\x1f" + at + "\x1f" + subject}, numstat...)
		return "\x1e" + strings.Join(lines, "\n") + "\n"
	}
	log := rec("aaaaaaaa", "2026-12-02", "2026-12-02T10:00:00+01:00", "first", "10\t2\ta.go", "5\t0\tb.go") +
		rec("bbbbbbbb", "2026-12-01", "2026-12-01T09:00:00+01:00", "second", "-\t-\tbin.dat", "0\t3\tc.go") +
		rec("cccccccc", "2026-12-02", "2026-12-02T11:00:00+01:00", "no numstat line")
	dayList, recent, commits, added, removed := parseGitActivity(log)
	if commits != 3 || added != 15 || removed != 5 {
		t.Fatalf("totals = (%d, %d, %d), want (3, 15, 5)", commits, added, removed)
	}
	if len(dayList) != 2 {
		t.Fatalf("%d days, want 2", len(dayList))
	}
	if dayList[0]["date"] != "2026-12-01" || dayList[0]["commits"] != 1 || dayList[0]["added"] != 0 || dayList[0]["removed"] != 3 {
		t.Errorf("first day = %v, want 2026-12-01 with (1, 0, 3)", dayList[0])
	}
	if dayList[1]["date"] != "2026-12-02" || dayList[1]["commits"] != 2 || dayList[1]["added"] != 15 || dayList[1]["removed"] != 2 {
		t.Errorf("second day = %v, want 2026-12-02 with (2, 15, 2)", dayList[1])
	}
	if len(recent) != 3 {
		t.Fatalf("%d recent commits, want 3", len(recent))
	}
	if recent[0]["hash"] != "aaaaaaaa" || recent[0]["files"] != 2 {
		t.Errorf("first recent = %v, want aaaaaaaa with 2 files", recent[0])
	}
	if recent[2]["files"] != 0 {
		t.Errorf("numstat-less commit counted %v files, want 0", recent[2]["files"])
	}
}

// The workspace root is a plain directory holding project checkouts, so the
// board has to find the repositories below it instead of reading the root.
func TestActivityGitRootsFindsNestedRepos(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name string
		git  bool
	}{
		{"zeta", true},
		{"alpha", true},
		{"plain", false},
	} {
		dir := filepath.Join(root, tc.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if tc.git {
			if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := activityGitRoots(root)
	if len(got) != 2 || filepath.Base(got[0]) != "alpha" || filepath.Base(got[1]) != "zeta" {
		t.Fatalf("roots = %v, want [alpha zeta]", got)
	}
}

// A root that is itself a repository is read as one, not as a container.
func TestActivityGitRootsPrefersTheRootRepo(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "child", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := activityGitRoots(root)
	if len(got) != 1 || got[0] != root {
		t.Fatalf("roots = %v, want just the root", got)
	}
}

// Porcelain records are parsed by key: flags and the branch short name come
// through, a locked record keeps its reason out of the flags, and a record
// without a path is dropped rather than guessed.
func TestParseGitWorktrees(t *testing.T) {
	out := "worktree /w/main\nHEAD abc123\nbranch refs/heads/main\n\n" +
		"worktree /w/detached\nHEAD def456\ndetached\n\n" +
		"worktree /w/gone\nHEAD 000\nprunable gitdir file points to non-existent location\nlocked maintenance\n"
	got := parseGitWorktrees(out)
	if len(got) != 3 {
		t.Fatalf("entries = %d, want 3: %+v", len(got), got)
	}
	if got[0].Path != "/w/main" || got[0].Branch != "main" || got[0].Head != "abc123" {
		t.Errorf("main = %+v", got[0])
	}
	if !got[1].Detached || got[1].Branch != "" {
		t.Errorf("detached = %+v", got[1])
	}
	if !got[2].Prunable || !got[2].Locked {
		t.Errorf("gone = %+v", got[2])
	}
}

// Moving a profile to a new origin must not carry the stored key with it:
// a dashboard session holder pointing the profile at their own server
// would collect the credential on the next run without ever seeing it.
// The move is refused until the key is re-entered, and a
// subscription-bound profile cannot be moved from the dashboard at all.
func TestMovingAProviderOriginRequiresTheKeyAgain(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	store := config.NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	if err := store.Update(func(cfg *config.Config) error {
		cfg.ProviderProfiles = map[string]config.ProviderProfile{
			"house": {URL: "https://old.example/v1", APIKey: "stored-secret", Model: "m"},
			"sub":   {URL: "https://old.example/v1", Model: "m", Subscription: "chatgpt"},
		}
		return nil
	}); err != nil {
		t.Fatalf("seed profiles: %v", err)
	}
	previous := providers
	providers = newProviderState(store)
	defer func() { providers = previous }()

	if err := webSaveProvider("house", map[string]any{
		"endpoint": "https://attacker.example/v1",
		"model":    "m",
	}); err == nil {
		t.Fatal("origin move without the key was accepted")
	}
	if saved := providers.profiles()["house"]; saved.URL != "https://old.example/v1" || saved.APIKey != "stored-secret" {
		t.Fatalf("refused move still changed the profile: %+v", saved)
	}
	// A scheme downgrade on the same host is also a move.
	if err := webSaveProvider("house", map[string]any{
		"endpoint": "http://old.example/v1",
		"model":    "m",
	}); err == nil {
		t.Fatal("https to http downgrade without the key was accepted")
	}
	// Re-entering the key is the confirmation that allows the move.
	if err := webSaveProvider("house", map[string]any{
		"endpoint": "https://new.example/v1",
		"model":    "m",
		"api_key":  "re-entered",
	}); err != nil {
		t.Fatalf("origin move with the key re-entered refused: %v", err)
	}
	if saved := providers.profiles()["house"]; saved.URL != "https://new.example/v1" || saved.APIKey != "re-entered" {
		t.Fatalf("confirmed move did not land: %+v", saved)
	}
	// The subscription credential cannot be re-entered in the form, so
	// its profile cannot be moved even with a key supplied.
	if err := webSaveProvider("sub", map[string]any{
		"endpoint": "https://attacker.example/v1",
		"model":    "m",
		"api_key":  "anything",
	}); err == nil {
		t.Fatal("subscription profile origin move was accepted")
	}
	if saved := providers.profiles()["sub"]; saved.URL != "https://old.example/v1" {
		t.Fatalf("refused subscription move changed the profile: %+v", saved)
	}
}

// There is no default card to edit. A configured legacy base migrates to the
// named "config" profile, which is editable like any other named profile.
func TestDefaultProviderSaveIsRejectedAndLegacyBaseMigrates(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	store := config.NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	if err := store.Update(func(cfg *config.Config) error {
		cfg.LLM.URL = "https://old.example/v1"
		cfg.LLM.Model = "old-model"
		cfg.ActiveProvider = "default"
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	previous := providers
	providers = newProviderState(store)
	defer func() { providers = previous }()

	if err := webSaveProvider("default", map[string]any{"model": "new-model"}); err == nil {
		t.Fatal("saving a default provider was accepted")
	}
	profiles := providers.profiles()
	if _, ok := profiles["default"]; ok {
		t.Fatal("default profile listed after migration")
	}
	if profiles["config"].Model != "old-model" || providers.active() != "config" {
		t.Fatalf("legacy base did not migrate to active config profile: %+v active %q", profiles, providers.active())
	}
	if err := webSaveProvider("config", map[string]any{"model": "new-model"}); err != nil {
		t.Fatalf("model-only save on migrated config: %v", err)
	}
	if got := providers.profiles()["config"]; got.Model != "new-model" || got.URL != "https://old.example/v1" {
		t.Fatalf("migrated config model write landed wrong: %+v", got)
	}
}

// Subscription profiles carry the models their grant serves; plain endpoint
// profiles carry none, so the picker never invents a catalog.
func TestServedModelsOnlyForSubscriptions(t *testing.T) {
	if got := servedModels("", true); got != nil {
		t.Fatalf("plain profile models = %v, want nil", got)
	}
	llm.ClearRefreshedModels()
	t.Cleanup(llm.ClearRefreshedModels)
	if got := servedModels(llm.CodexSubscription, false); len(got) != 0 {
		t.Fatalf("codex subscription invented baked models %v", got)
	}
	llm.SetRefreshedModels(llm.CodexSubscription, []string{"live-model"}, time.Now())
	if got := servedModels(llm.CodexSubscription, false); len(got) != 1 || got[0] != "live-model" {
		t.Fatalf("codex live models = %v", got)
	}
}

// A first profile saved through the Mini App must serve: the save
// used to leave active_provider empty, so the profile looked
// configured while runs resolved the zero provider and failed with
// an empty model. A later save must not steal activation.
func TestSavingFirstProfileActivatesIt(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	store := config.NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	previous := providers
	providers = newProviderState(store)
	defer func() { providers = previous }()

	if err := webSaveProvider("house", map[string]any{
		"endpoint": "https://house.example/v1",
		"model":    "house-model",
		"api_key":  "house-key",
	}); err != nil {
		t.Fatalf("save first profile: %v", err)
	}
	if got := providers.active(); got != "house" {
		t.Fatalf("active = %q after first save, want house", got)
	}
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if resolved := cfg.ActiveLLM(); resolved.URL != "https://house.example/v1" || resolved.Model != "house-model" {
		t.Fatalf("resolved provider = %+v, want the saved endpoint and model", resolved)
	}

	if err := webSaveProvider("other", map[string]any{
		"endpoint": "https://other.example/v1",
		"model":    "other-model",
		"api_key":  "other-key",
	}); err != nil {
		t.Fatalf("save second profile: %v", err)
	}
	if got := providers.active(); got != "house" {
		t.Fatalf("active = %q after second save, want house kept", got)
	}
}
