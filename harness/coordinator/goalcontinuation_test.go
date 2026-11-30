package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/llm"
	"ceraa/harness/question"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// runGoalContinuation drives one whole run against a fake provider that answers
// every turn with a final answer and no tool calls, so the only thing that can
// end the run early is the goal continuation loop itself. The goal is seeded
// before the run; the returned goal is what was loaded back afterwards.
func runGoalContinuation(t *testing.T, sessionID string, seed goal.Goal, cfg func(*RunnerConfig)) (goal.Goal, *sessionstore.Session, Result) {
	t.Helper()
	goalDir := t.TempDir()
	gs, err := goal.New(goalDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	seed.CreatedAt, seed.UpdatedAt = now, now
	// The runner reads the owner's one goal, so the seed has to land on the
	// The session's own record: the continuation gate reads the session's
	// goal, not a shared one.
	if _, err := gs.Save(goal.SessionKey(sessionID), seed); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}},
			// Reported so the run carries a real spend figure, as a live provider
			// does. Nothing acts on it any more; it is what the owner is shown.
			"usage": map[string]any{"prompt_tokens": 60, "completion_tokens": 40, "total_tokens": 100},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := RunnerConfig{
		SessionID:       sessionID,
		SystemPrompt:    "test",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         t.TempDir(),
		GoalDir:         goalDir,
	}
	if cfg != nil {
		cfg(&config)
	}
	result, err := New(config, store, tool.DefaultRegistry()).Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	loaded, exists, err := gs.Load(goal.SessionKey(sessionID))
	if err != nil || !exists {
		t.Fatalf("goal reload: exists=%v err=%v", exists, err)
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return loaded, sess, result
}

func hasContinuationMessage(sess *sessionstore.Session) bool {
	for _, m := range sess.Messages {
		if strings.Contains(m.Content, "Continue working autonomously") {
			return true
		}
	}
	return false
}

// A plan run touches no files by definition, so a continuation in plan mode can
// only produce more plan text: the one shape guaranteed to spend turns without
// converging.
func TestPlanModeDoesNotContinueAnActiveGoal(t *testing.T) {
	g, sess, _ := runGoalContinuation(t, "plan", goal.Goal{
		Objective: "plan the migration",
		Status:    goal.StatusActive,
	}, func(c *RunnerConfig) { c.PlanMode = true })

	if g.Status != goal.StatusActive {
		t.Errorf("goal status = %q, want active: a refusal is not a state change", g.Status)
	}
	if g.Iterations != 0 {
		t.Errorf("goal iterations = %d, want 0: plan mode must not continue", g.Iterations)
	}
	if hasContinuationMessage(sess) {
		t.Error("plan mode continued an active goal")
	}
}

// An open question is the run waiting on the human. Continuing would answer it
// with the model's own guess, which is the fabrication the question exists to
// prevent.
func TestAPendingQuestionDoesNotContinueAnActiveGoal(t *testing.T) {
	const sessionID = "question"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go func() {
		_, _ = question.Default.CreateWithContext(ctx, sessionID, "q-1", "which approach?", nil, time.Hour, func() {
			close(ready)
		})
	}()
	<-ready
	if len(question.Default.Pending(sessionID)) == 0 {
		t.Fatal("fixture did not register a pending question")
	}

	g, sess, _ := runGoalContinuation(t, sessionID, goal.Goal{
		Objective: "answer the question",
		Status:    goal.StatusActive,
	}, nil)

	if g.Status != goal.StatusActive {
		t.Errorf("goal status = %q, want active: a refusal is not a state change", g.Status)
	}
	if g.Iterations != 0 {
		t.Errorf("goal iterations = %d, want 0: a pending question must not continue", g.Iterations)
	}
	if hasContinuationMessage(sess) {
		t.Error("the loop continued while a question was still pending")
	}
}

// The positive case, so a guard that accidentally disables the loop outright
// cannot pass: an active goal with no blocker keeps continuing. There is no
// token budget to stop it: a long coding objective is the normal case, and the
// owner ends it by completing or pausing the goal. The continuation count is the
// only ceiling, and this test runs to it.
func TestAnActiveGoalWithNoBlockerStillContinues(t *testing.T) {
	g, _, _ := runGoalContinuation(t, "continue", goal.Goal{
		Objective: "keep going",
		Status:    goal.StatusActive,
	}, nil)

	if g.Iterations < 1 {
		t.Fatalf("goal iterations = %d, want the loop to have continued at least once", g.Iterations)
	}
	// The continuation now rides the request instead of persisting into the
	// session's history, so the loop's own progress is the assertion:
	// iterations advanced past one only because a continuation was delivered.
	if g.Status != goal.StatusActive {
		t.Errorf("goal status = %q, want active: nothing paused a goal that was making progress", g.Status)
	}
}

// Reproduces the Nemotron loop: an active goal plus repeated invalid
// update_goal calls exhausts the corrective retry and forces tool_choice="none".
// Once tool calls are forbidden to finish cleanly, re-arming continueGoal traps
// the run in an autonomous loop because the model is barred from closing the goal.
func TestForcedFinalAfterInvalidUpdateGoalDoesNotContinueActiveGoal(t *testing.T) {
	sessionID := "forced-final-active-goal"
	goalDir := t.TempDir()
	gs, err := goal.New(goalDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := gs.Save(goal.SessionKey(sessionID), goal.Goal{
		Objective: "finish signup",
		Status:    goal.StatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var reqCount int
	var sawToolsNoneOnThird bool
	var sawPausedHint bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqCount++
		if reqCount == 2 {
			msgs, _ := body["messages"].([]any)
			for _, rawMsg := range msgs {
				msgMap, _ := rawMsg.(map[string]any)
				if content, _ := msgMap["content"].(string); strings.Contains(content, `"blocked"`) && strings.Contains(content, "without todos") {
					sawPausedHint = true
				}
			}
		}
		if reqCount == 3 && body["tool_choice"] == "none" {
			sawToolsNoneOnThird = true
		}
		var payload map[string]any
		if reqCount <= 2 {
			payload = map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    fmt.Sprintf("call-%d", reqCount),
							"function": map[string]any{
								"name":      "update_goal",
								"arguments": `{"status":"blocked","todos":[{"content":"signup","status":"blocked","priority":"high"}]}`,
							},
						}},
					},
				}},
			}
		} else {
			payload = map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": "blocked at signup"}}},
			}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err := New(RunnerConfig{
		SessionID:       sessionID,
		SystemPrompt:    "test",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         t.TempDir(),
		GoalDir:         goalDir,
	}, store, tool.DefaultRegistry()).Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !sawPausedHint {
		t.Error("invalid update_goal result did not tell the model it can pause/block without todos")
	}
	if !sawToolsNoneOnThird {
		t.Error("expected third request to force tool_choice=none")
	}
	if reqCount != 3 {
		t.Fatalf("requests = %d, want 3 (active goal continued past forced final)", reqCount)
	}
	if res.Final != "blocked at signup" {
		t.Fatalf("final = %q, want blocked at signup", res.Final)
	}
	loaded, exists, err := gs.Load(goal.SessionKey(sessionID))
	if err != nil || !exists {
		t.Fatalf("goal reload: exists=%v err=%v", exists, err)
	}
	if loaded.Iterations != 0 {
		t.Errorf("goal iterations = %d, want 0 after forced final", loaded.Iterations)
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if hasContinuationMessage(sess) {
		t.Error("goal continuation fired after forced final response")
	}
}

// Once a run hits yieldAt and orders "Do not call more tools", continueGoal
// must not override the budget stop and restart autonomous work up to hardAt.
func TestBudgetYieldedDoesNotContinueActiveGoal(t *testing.T) {
	sessionID := "budget-yield-active-goal"
	goalDir := t.TempDir()
	gs, err := goal.New(goalDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := gs.Save(goal.SessionKey(sessionID), goal.Goal{
		Objective: "finish work",
		Status:    goal.StatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var reqCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqCount++
		var payload map[string]any
		if body["tool_choice"] == "none" {
			payload = map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": "partial summary"}}},
			}
		} else {
			payload = map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index":    0,
							"id":       fmt.Sprintf("call-%d", reqCount),
							"function": map[string]any{"name": "get_goal", "arguments": `{}`},
						}},
					},
				}},
			}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err := New(RunnerConfig{
		SessionID:       sessionID,
		SystemPrompt:    "test",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         t.TempDir(),
		GoalDir:         goalDir,
		MaxRequests:     1,
		YieldAt:         2,
		HardGrace:       4,
	}, store, tool.DefaultRegistry()).Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if reqCount != 3 {
		t.Fatalf("requests = %d, want 3 (yieldAt=2 -> final on step 2)", reqCount)
	}
	if res.Final != "partial summary" {
		t.Fatalf("final = %q, want partial summary", res.Final)
	}
	loaded, exists, err := gs.Load(goal.SessionKey(sessionID))
	if err != nil || !exists {
		t.Fatalf("goal reload: exists=%v err=%v", exists, err)
	}
	if loaded.Iterations != 0 {
		t.Errorf("goal iterations = %d, want 0 after budget yield", loaded.Iterations)
	}
}

// One early schema error in a long run must not permanently disarm the
// corrective retry for an unrelated schema error many turns later.
func TestCorrectiveRetryResetsAfterValidToolTurn(t *testing.T) {
	sessionID := "corrective-retry-reset"
	goalDir := t.TempDir()
	gs, err := goal.New(goalDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := gs.Save(goal.SessionKey(sessionID), goal.Goal{
		Objective: "pause cleanly later",
		Status:    goal.StatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var reqCount int
	var fourthToolsDisabled bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqCount++
		if reqCount == 4 && body["tool_choice"] == "none" {
			fourthToolsDisabled = true
		}
		var payload map[string]any
		switch reqCount {
		case 1:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c1", "function": map[string]any{"name": "update_goal", "arguments": `{"status":"paused","todos":[{"content":"x","status":"paused","priority":"high"}]}`},
			}}}}}}
		case 2:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c2", "function": map[string]any{"name": "get_goal", "arguments": `{}`},
			}}}}}}
		case 3:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c3", "function": map[string]any{"name": "update_goal", "arguments": `{"status":"paused","todos":[{"content":"x","status":"paused","priority":"high"}]}`},
			}}}}}}
		case 4:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c4", "function": map[string]any{"name": "update_goal", "arguments": `{"status":"paused","reason":"done for now"}`},
			}}}}}}
		default:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "paused cleanly"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err := New(RunnerConfig{
		SessionID:       sessionID,
		SystemPrompt:    "test",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         t.TempDir(),
		GoalDir:         goalDir,
	}, store, tool.DefaultRegistry()).Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if fourthToolsDisabled {
		t.Fatal("stale correctiveToolRetryUsed disabled tools on turn 4 even after valid turn 2")
	}
	if res.Final != "paused cleanly" {
		t.Fatalf("final = %q, want paused cleanly", res.Final)
	}
	loaded, exists, err := gs.Load(goal.SessionKey(sessionID))
	if err != nil || !exists {
		t.Fatalf("goal reload: exists=%v err=%v", exists, err)
	}
	if loaded.Status != goal.StatusPaused {
		t.Errorf("goal status = %q, want paused", loaded.Status)
	}
}

// The continuation nudge is one-shot for the resumed turn. Leaving it in
// promptTail after the model starts calling tools again repeats a synthetic user
// "continue" after every tool result for the rest of the run.
func TestContinueGoalNudgeDoesNotStickAcrossLaterToolTurns(t *testing.T) {
	sessionID := "continue-nudge-oneshot"
	goalDir := t.TempDir()
	gs, err := goal.New(goalDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := gs.Save(goal.SessionKey(sessionID), goal.Goal{
		Objective: "finish check",
		Status:    goal.StatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var reqCount int
	var tailFlags [4]bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		if len(msgs) > 0 {
			last, _ := msgs[len(msgs)-1].(map[string]any)
			if text, _ := last["content"].(string); strings.Contains(text, "Continue working autonomously") {
				if reqCount < len(tailFlags) {
					tailFlags[reqCount] = true
				}
			}
		}
		reqCount++
		var payload map[string]any
		switch reqCount {
		case 1:
			// Idle text triggers continueGoal.
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "thinking through next step"}}}}
		case 2:
			// Resumes with a valid tool call.
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c1", "function": map[string]any{"name": "get_goal", "arguments": `{}`},
			}}}}}}
		case 3:
			// Receives tool result; closes the goal.
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "c2", "function": map[string]any{"name": "update_goal", "arguments": `{"status":"paused","reason":"done"}`},
			}}}}}}
		default:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "all done"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err := New(RunnerConfig{
		SessionID:       sessionID,
		SystemPrompt:    "test",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         t.TempDir(),
		GoalDir:         goalDir,
	}, store, tool.DefaultRegistry()).Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Final != "all done" {
		t.Fatalf("final = %q, want all done", res.Final)
	}
	if tailFlags[0] || !tailFlags[1] || tailFlags[2] {
		t.Fatalf("continue tail presence by request = %v, want [false true false ...]", tailFlags)
	}
}
