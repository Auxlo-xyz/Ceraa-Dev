package miniapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// The control surface is the dashboard's whole backend, so every route gets a
// test here: an untested route is a 503 or a wrong shape discovered from the
// page. Stubs stand in for the bot's stores; the wiring of the real functions
// is covered by the packages that own them.

func controlFixture(t *testing.T) *Server {
	t.Helper()
	server, _, _ := newFixture(t, testUser)
	cfg := server.cfg
	cfg.Meta = func() map[string]any {
		return map[string]any{"reasoning_levels": []string{"off", "max"}}
	}
	cfg.Providers = func() (string, []ProviderEntry, error) {
		return "anthropic", []ProviderEntry{{ID: "anthropic", Endpoint: "https://api.anthropic.com", Model: "m", HasKey: true}}, nil
	}
	cfg.SetActiveProvider = func(id string) error { return nil }
	cfg.SaveProvider = func(id string, profile map[string]any) error { return nil }
	cfg.DeleteProvider = func(id string) error { return nil }
	cfg.Subscriptions = func() ([]SubscriptionEntry, error) {
		return []SubscriptionEntry{{ID: "codex", Label: "Codex", SignedIn: true}}, nil
	}
	cfg.SubscriptionAction = func(id, action, value string) (SubscriptionFlow, error) {
		return SubscriptionFlow{ID: id, Label: "Codex", SignedIn: true, Status: "signed_in"}, nil
	}
	cfg.Catalog = func() (map[string]any, error) {
		return map[string]any{"models": 412}, nil
	}
	cfg.RefreshCatalog = func() (map[string]any, error) {
		return map[string]any{"models": 420, "refreshed": true}, nil
	}
	cfg.RunParams = func() map[string]any {
		return map[string]any{"reasoning": "high"}
	}
	cfg.SetRunParams = func(update map[string]any) error { return nil }
	cfg.Tools = func() ([]string, []ToolEntry, error) {
		return []string{"read"}, []ToolEntry{{Name: "read", Description: "Read things"}}, nil
	}
	cfg.SetToolAllowed = func(name string, allowed bool) error { return nil }

	cfg.TriggerCompaction = func(sessionID string) (map[string]any, error) {
		return map[string]any{"session": sessionID, "compacted": true}, nil
	}
	cfg.Schedules = func() ([]ScheduleJob, error) {
		return []ScheduleJob{{ID: "j1", Cron: "0 * * * *", Task: "report"}}, nil
	}
	cfg.AddSchedule = func(job map[string]any) (string, error) { return "j2", nil }
	cfg.DeleteSchedule = func(id string) error { return nil }
	cfg.Stats = func() (map[string]any, error) {
		return map[string]any{"totals": map[string]any{"runs": 3}}, nil
	}
	cfg.Activity = func() (map[string]any, error) {
		return map[string]any{
			"git":  true,
			"days": []map[string]any{{"date": "2026-12-02", "commits": 2, "added": 10, "removed": 1}},
		}, nil
	}
	cfg.Files = func(rel string) ([]FileEntry, error) {
		return []FileEntry{{Name: "a.txt", Size: 3}}, nil
	}
	cfg.Status = func() (map[string]any, error) {
		return map[string]any{"version": "v9", "running": true}, nil
	}
	cfg.Snapshots = func() ([]SnapshotEntry, error) {
		return []SnapshotEntry{{ID: "h1", Label: "a.go", Time: "2026-01-01T00:00:00Z"}}, nil
	}
	cfg.RevertSnapshot = func(path string) (SnapshotEntry, error) {
		return SnapshotEntry{ID: "h1", Label: path, Time: "2026-01-01T00:00:00Z"}, nil
	}
	cfg.Worktrees = func() (WorktreeList, error) {
		return WorktreeList{Git: true, Root: "/w", Worktrees: []WorktreeEntry{{Path: "/w", Branch: "main", Head: "abc"}}}, nil
	}
	cfg.Todos = func(sessionID string) ([]TodoEntry, error) {
		return []TodoEntry{{ID: "td-1", Text: "write tests", Done: true}}, nil
	}
	cfg.RenameSession = func(id, title string) error { return nil }
	cfg.DeleteSession = func(id string) error { return nil }
	cfg.Todos = func(sessionID string) ([]TodoEntry, error) {
		return []TodoEntry{{ID: "td-1", Text: "write tests", Done: true}}, nil
	}
	cfg.Goal = func(sessionID string) (*GoalEntry, error) { return &GoalEntry{Objective: "Ship it", Plan: "- verify", Status: "active"}, nil }
	cfg.SetTodo = func(sessionID, content, status string) error { return nil }
	cfg.Projects = func() (map[string]any, error) {
		return map[string]any{"workspace": "/w", "current": "/w/a", "entries": []string{"a"}}, nil
	}
	cfg.SetProject = func(root string) error { return nil }
	cfg.StopActiveRun = func(chatID int64) (bool, string) { return true, "ses-live" }
	cfg.Groups = func() ([]GroupEntry, error) {
		return []GroupEntry{{ChatID: "-1001234567890", Title: "Builders", Enabled: true, Approved: true, Present: true, DailyCap: 50, CapIsDefault: true, UsedToday: 3, Sessions: 2, Topics: 1}}, nil
	}
	cfg.SetGroup = func(update GroupUpdate) error {
		if update.ChatID != "-1001234567890" {
			return errUnknownGroup
		}
		return nil
	}
	return New(cfg)
}

func getJSON(t *testing.T, server *Server, target string) (int, map[string]any) {
	t.Helper()
	initData := initDataFor(t, testToken, testUser, 0)
	rec := do(t, server.Handler(), http.MethodGet, target, initData)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s returned non-JSON: %s", target, rec.Body.String())
	}
	return rec.Code, body
}

func TestControlReadsEverySurface(t *testing.T) {
	server := controlFixture(t)
	for target, key := range map[string]string{
		"/api/meta":      "meta",
		"/api/providers": "providers",
		"/api/runparams": "params",
		"/api/tools":     "inventory",
		"/api/schedules": "jobs",
		"/api/stats":     "stats",
		"/api/activity":  "activity",
		"/api/files":     "files",
		"/api/status":    "status",
		"/api/catalog":   "catalog",
		"/api/sessions":  "sessions",
		"/api/snapshots": "snapshots",
		"/api/worktrees": "worktrees",
		"/api/todos":     "todos",
		"/api/groups":    "groups",
	} {
		code, body := getJSON(t, server, target)
		if code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", target, code)
			continue
		}
		if _, ok := body[key]; !ok {
			t.Errorf("GET %s missing %q in %v", target, key, body)
		}
	}
}

func TestControlWritesRoundTrip(t *testing.T) {
	server := controlFixture(t)
	initData := initDataFor(t, testToken, testUser, 0)
	cases := []struct {
		method  string
		target  string
		payload string
	}{
		{http.MethodPost, "/api/providers", `{"active":"anthropic"}`},
		{http.MethodPost, "/api/providers/x", `{"endpoint":"https://x","model":"m"}`},
		{http.MethodDelete, "/api/providers/x", ``},
		{http.MethodPost, "/api/runparams", `{"params":{"reasoning":"low"}}`},
		{http.MethodPost, "/api/tools", `{"name":"read","allowed":true}`},
		{http.MethodPost, "/api/compaction", `{"session_id":"s"}`},
		{http.MethodPost, "/api/schedules", `{"cron":"0 * * * *","task":"report"}`},
		{http.MethodDelete, "/api/schedules/j1", ``},
		{http.MethodPost, "/api/catalog/refresh", ``},
		{http.MethodPost, "/api/sessions/abc", `{"title":"renamed"}`},
		{http.MethodDelete, "/api/sessions/abc", ``},
		{http.MethodPost, "/api/todos", `{"session":"s","content":"t","status":"completed"}`},
		{http.MethodPost, "/api/todos", `{"session":"s","content":"t","status":"bogus"}`},
		{http.MethodPost, "/api/snapshots/revert", `{"path":"a.go"}`},
		{http.MethodPost, "/api/projects", `{"root":"/w/a"}`},
		{http.MethodPost, "/api/stop", `{"chat":42}`},
		{http.MethodPost, "/api/groups", `{"chat_id":"-1001234567890","enabled":true,"answer_all":false,"daily_cap":25}`},
		{http.MethodPost, "/api/subscriptions/codex", `{"action":"status"}`},
	}
	for _, c := range cases {
		rec := sendJSON(t, server.Handler(), c.method, c.target, initData, c.payload)
		want := http.StatusOK
		if strings.Contains(c.payload, "bogus") {
			want = http.StatusBadRequest
		}
		if rec.Code != want {
			t.Errorf("%s %s = %d, want %d: %s", c.method, c.target, rec.Code, want, rec.Body.String())
		}
	}
}

// A build without the wiring must report itself. Every control route with a
// nil function answers 503, so the page can show "not exposed" instead of an
// empty account that looks like the user owns nothing.
func TestControlWithoutWiringReportsItself(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)
	for _, target := range []string{
		"/api/meta", "/api/providers", "/api/runparams", "/api/tools",
		"/api/schedules", "/api/stats", "/api/activity",
		"/api/files", "/api/status", "/api/subscriptions", "/api/catalog",
		"/api/snapshots", "/api/todos", "/api/worktrees", "/api/groups",
	} {
		rec := do(t, server.Handler(), http.MethodGet, target, initData)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s = %d, want 503 without wiring", target, rec.Code)
		}
	}
}

// Stop must reach the run the status card is showing, which means the chat id
// from the request has to be the one handed to the bot's canceller. One user
// can have a run in more than one chat, so a route that stopped "the user"
// would stop whichever run the map happened to hold.
func TestStopTargetsTheRunOnTheNamedChat(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)
	var asked int64
	server.cfg.StopActiveRun = func(chatID int64) (bool, string) {
		asked = chatID
		return true, "ses-live"
	}
	rec := sendJSON(t, server.Handler(), http.MethodPost, "/api/stop", initData, `{"chat":4242}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/stop = %d: %s", rec.Code, rec.Body.String())
	}
	if asked != 4242 {
		t.Fatalf("the bot was asked to stop chat %d, want 4242", asked)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["session"] != "ses-live" {
		t.Fatalf("session = %v, want the run it stopped named back", body["session"])
	}
}

// A stop that found nothing must not read as a halt. This is the bug the button
// used to hide by staying disabled forever.
func TestStopWithNoRunIsAConflictNotASuccess(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)
	server.cfg.StopActiveRun = func(chatID int64) (bool, string) { return false, "" }
	rec := sendJSON(t, server.Handler(), http.MethodPost, "/api/stop", initData, `{"chat":42}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stopping nothing = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}

// A stop with no chat named cannot be acted on, and guessing one would stop a
// run the operator is not looking at.
func TestStopNeedsAChat(t *testing.T) {
	server := controlFixture(t)
	initData := initDataFor(t, testToken, testUser, 0)
	for _, payload := range []string{`{}`, `{"chat":0}`} {
		rec := sendJSON(t, server.Handler(), http.MethodPost, "/api/stop", initData, payload)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("stop %s = %d, want 400: %s", payload, rec.Code, rec.Body.String())
		}
	}
}

func TestStopWithoutWiringReportsItself(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)
	rec := sendJSON(t, server.Handler(), http.MethodPost, "/api/stop", initData, `{"chat":42}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("POST /api/stop without wiring = %d, want 503", rec.Code)
	}
}

var errUnknownGroup = errors.New("unknown group")

// The group write carries the chat id as a string end to end: a supergroup
// id rounded through a JSON number would toggle the wrong group.
func TestGroupWriteRejectsUnknownGroup(t *testing.T) {
	server := controlFixture(t)
	initData := initDataFor(t, testToken, testUser, 0)
	rec := sendJSON(t, server.Handler(), http.MethodPost, "/api/groups", initData, `{"chat_id":"-999","enabled":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown group write = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	rec = sendJSON(t, server.Handler(), http.MethodPost, "/api/groups", initData, `{"enabled":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("group write without id = %d, want 400", rec.Code)
	}
}

// The subscription action route starts sign-ins and signs out, so it sits
// behind the same owner gate as every data route: a stranger's initData is
// refused before the wiring ever runs.
func TestSubscriptionActionIsOwnerOnly(t *testing.T) {
	server := controlFixture(t)
	stranger := initDataFor(t, testToken, testUser+1, 0)
	rec := sendJSON(t, server.Handler(), http.MethodPost, "/api/subscriptions/codex", stranger, `{"action":"signout"}`)
	if rec.Code == http.StatusOK {
		t.Fatalf("stranger subscription action = 200: %s", rec.Body.String())
	}
	owner := initDataFor(t, testToken, testUser, 0)
	rec = sendJSON(t, server.Handler(), http.MethodPost, "/api/subscriptions/codex", owner, `{"action":"status"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner subscription action = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "token") {
		t.Fatalf("flow response carries credential material: %s", rec.Body.String())
	}
}
