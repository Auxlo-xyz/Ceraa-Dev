package miniapp

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/followthrough"
)

// Follow-through routes are owner-only, owner-scoped, and a decision
// tap settles exactly once: a second answer, an answer to a
// superseded decision, and a stranger all fail without moving state.
// A nil store answers 503 instead of an empty account.
func TestFollowThroughRoutesOwnerOnlyAndAnswerOnce(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	handler := server.Handler()
	owner := initDataFor(t, testToken, testUser, 0)
	stranger := initDataFor(t, testToken, testUser+1, 0)

	// No store wired: owner gets 503, stranger still gets 403 first.
	if rec := do(t, handler, http.MethodGet, "/api/followthrough", owner); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("nil store list = %d, want 503", rec.Code)
	}
	if rec := do(t, handler, http.MethodGet, "/api/followthrough", stranger); rec.Code != http.StatusForbidden {
		t.Errorf("stranger nil store list = %d, want 403", rec.Code)
	}

	store := followthrough.NewStore(
		filepath.Join(t.TempDir(), "followthrough.json"),
		followthrough.DefaultPolicy(),
	)
	server.cfg.FollowThrough = store

	watching, err := store.CreateItem(followthrough.Item{
		Title:       "Watch the deploy",
		OwnerScope:  followthrough.ScopeOwner,
		WatchKind:   followthrough.WatchHTTPStatus,
		WatchTarget: "https://user:secret@example.com/health?token=abc",
	})
	if err != nil {
		t.Fatalf("CreateItem watching: %v", err)
	}
	held, err := store.CreateItem(followthrough.Item{
		Title:          "Held commitment",
		OwnerScope:     followthrough.ScopeOwner,
		State:          followthrough.StateHeld,
		BlockerSummary: "waiting on input",
	})
	if err != nil {
		t.Fatalf("CreateItem held: %v", err)
	}
	_ = held
	// A group-scoped item must never surface on the owner card.
	if _, err := store.CreateItem(followthrough.Item{
		Title:      "Group commitment",
		OwnerScope: "telegram-group:-100",
	}); err != nil {
		t.Fatalf("CreateItem group: %v", err)
	}
	decision, _, err := store.CreateDecision(followthrough.Decision{
		FollowThroughID: watching.ID,
		Question:        "Deploy is green. Ship it?",
		Options: []followthrough.Option{
			{ID: "ship", Label: "Ship it"},
			{ID: "wait", Label: "Wait", NextState: followthrough.StateHeld},
		},
		RecommendedOptionID: "ship",
	})
	if err != nil {
		t.Fatalf("CreateDecision: %v", err)
	}

	if rec := do(t, handler, http.MethodGet, "/api/followthrough", stranger); rec.Code != http.StatusForbidden {
		t.Errorf("stranger list = %d, want 403", rec.Code)
	}
	rec := do(t, handler, http.MethodGet, "/api/followthrough", owner)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("owner list = %d, body %s", rec.Code, body)
	}
	for _, want := range []string{"Watch the deploy", "Held commitment", "Ship it?", decision.ID} {
		if !strings.Contains(body, want) {
			t.Errorf("owner list missing %q, body %s", want, body)
		}
	}
	for _, leak := range []string{"Group commitment", "secret", "token=abc", "watch_target\":"} {
		if strings.Contains(body, leak) {
			t.Errorf("owner list leaked %q, body %s", leak, body)
		}
	}

	answer := "/api/followthrough/decisions/" + decision.ID
	if rec := doBody(t, handler, http.MethodPost, answer, stranger, strings.NewReader(`{"option_id":"ship"}`)); rec.Code != http.StatusForbidden {
		t.Errorf("stranger answer = %d, want 403", rec.Code)
	}
	if rec := doBody(t, handler, http.MethodPost, answer, owner, strings.NewReader(`{}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("empty option = %d, want 400", rec.Code)
	}
	if rec := doBody(t, handler, http.MethodPost, answer, owner, strings.NewReader(`{"option_id":"nope"}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown option = %d, want 400, body %s", rec.Code, rec.Body.String())
	}
	if rec := doBody(t, handler, http.MethodPost, "/api/followthrough/decisions/missing", owner, strings.NewReader(`{"option_id":"ship"}`)); rec.Code != http.StatusNotFound {
		t.Errorf("missing decision = %d, want 404", rec.Code)
	}
	rec = doBody(t, handler, http.MethodPost, answer, owner, strings.NewReader(`{"option_id":"ship"}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"answered"`) {
		t.Fatalf("answer = %d, body %s", rec.Code, rec.Body.String())
	}
	// Answered decisions conflict on a second tap and leave the list.
	if rec := doBody(t, handler, http.MethodPost, answer, owner, strings.NewReader(`{"option_id":"wait"}`)); rec.Code != http.StatusConflict {
		t.Errorf("second answer = %d, want 409", rec.Code)
	}
	rec = do(t, handler, http.MethodGet, "/api/followthrough", owner)
	if strings.Contains(rec.Body.String(), decision.ID) {
		t.Errorf("answered decision still listed, body %s", rec.Body.String())
	}

	// A superseded decision conflicts too and can never execute.
	first, _, err := store.CreateDecision(followthrough.Decision{
		FollowThroughID: held.ID,
		Question:        "First question?",
		Options:         []followthrough.Option{{ID: "yes", Label: "Yes"}},
	})
	if err != nil {
		t.Fatalf("CreateDecision first: %v", err)
	}
	if _, _, err := store.CreateDecision(followthrough.Decision{
		FollowThroughID: held.ID,
		Question:        "Second question?",
		Options:         []followthrough.Option{{ID: "yes", Label: "Yes"}},
	}); err != nil {
		t.Fatalf("CreateDecision second: %v", err)
	}
	superseded := "/api/followthrough/decisions/" + first.ID
	if rec := doBody(t, handler, http.MethodPost, superseded, owner, strings.NewReader(`{"option_id":"yes"}`)); rec.Code != http.StatusConflict {
		t.Errorf("superseded answer = %d, want 409, body %s", rec.Code, rec.Body.String())
	}
}
