package tool

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/followthrough"
	"ceraa/harness/operation"
)

// goalFollowThroughSpec builds a goal spec the way the runner stamps
// it: session, goal dir, and the resolved memory scope.
func goalFollowThroughSpec(dir string, args map[string]any) operation.Spec {
	base := map[string]any{"goal_dir": dir, "session_id": "s1", "memory_scope": "owner"}
	for k, v := range args {
		base[k] = v
	}
	return operation.Spec{Type: "goal", Args: base}
}

func goalFollowThroughItems(t *testing.T, path, scope string) []followthrough.Item {
	t.Helper()
	items, err := followthrough.NewStore(path, followthrough.DefaultPolicy()).ListItems(scope)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestGoalBlockedRegistersFollowThrough(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "")
	dir := t.TempDir()
	spec := func(args map[string]any) operation.Spec { return goalFollowThroughSpec(dir, args) }

	if _, err := runGoal(spec(map[string]any{"objective": "ship the runner fix", "plan": "- build"})); err != nil {
		t.Fatal(err)
	}
	if items := goalFollowThroughItems(t, registry, "owner"); len(items) != 0 {
		t.Fatalf("active goal registered an item: %+v", items)
	}
	if _, err := runGoal(spec(map[string]any{
		"status": "blocked", "reason": "command lgr is missing on this host",
	})); err != nil {
		t.Fatal(err)
	}
	items := goalFollowThroughItems(t, registry, "owner")
	if len(items) != 1 {
		t.Fatalf("blocked goal items = %d, want 1", len(items))
	}
	item := items[0]
	if item.State != followthrough.StateWatching || item.SourceKind != followthrough.SourceGoal ||
		item.SourceID != "session:s1" || item.SessionID != "s1" || item.OwnerScope != "owner" {
		t.Fatalf("item identity wrong: %+v", item)
	}
	if item.Title != "ship the runner fix" || item.BlockerSummary != "command lgr is missing on this host" {
		t.Fatalf("item title/blocker wrong: %+v", item)
	}
	if item.WatchKind != followthrough.WatchManual || item.WatchTarget != "lgr" {
		t.Fatalf("watch = %s/%q, want manual/lgr", item.WatchKind, item.WatchTarget)
	}
	if item.AuthorityLevel != followthrough.AuthorityPrepare ||
		!strings.Contains(item.PrepareHint, "next-step pack") {
		t.Fatalf("authority/hint wrong: %+v", item)
	}

	// Re-blocking refreshes the same item instead of duplicating it.
	if _, err := runGoal(spec(map[string]any{
		"status": "blocked", "reason": "waiting on the vendor reply",
	})); err != nil {
		t.Fatal(err)
	}
	items = goalFollowThroughItems(t, registry, "owner")
	if len(items) != 1 || items[0].ID != item.ID || items[0].BlockerSummary != "waiting on the vendor reply" ||
		items[0].WatchTarget != "" {
		t.Fatalf("re-block did not refresh in place: %+v", items)
	}

	// Pause holds it; blocking again revives the held item to watching.
	if _, err := runGoal(spec(map[string]any{"status": "paused", "reason": "later"})); err != nil {
		t.Fatal(err)
	}
	if items = goalFollowThroughItems(t, registry, "owner"); items[0].State != followthrough.StateHeld {
		t.Fatalf("paused goal item = %s, want held", items[0].State)
	}
	if _, err := runGoal(spec(map[string]any{"status": "blocked", "reason": "still waiting"})); err != nil {
		t.Fatal(err)
	}
	if items = goalFollowThroughItems(t, registry, "owner"); len(items) != 1 ||
		items[0].State != followthrough.StateWatching {
		t.Fatalf("re-blocked held item not revived: %+v", items)
	}

	// Completion closes it, and a fresh active goal does not reopen it.
	if _, err := runGoal(spec(map[string]any{"status": "completed", "reason": "done"})); err != nil {
		t.Fatal(err)
	}
	if items = goalFollowThroughItems(t, registry, "owner"); items[0].State != followthrough.StateDone {
		t.Fatalf("completed goal item = %s, want done", items[0].State)
	}
}

func TestGoalActiveHoldsFollowThrough(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "")
	dir := t.TempDir()
	spec := func(args map[string]any) operation.Spec { return goalFollowThroughSpec(dir, args) }
	if _, err := runGoal(spec(map[string]any{"objective": "ship it"})); err != nil {
		t.Fatal(err)
	}
	if _, err := runGoal(spec(map[string]any{"status": "blocked", "reason": "waiting"})); err != nil {
		t.Fatal(err)
	}
	// Re-declaring the objective reactivates the goal; the item holds
	// instead of watching work that is moving again.
	if _, err := runGoal(spec(map[string]any{"objective": "ship it"})); err != nil {
		t.Fatal(err)
	}
	items := goalFollowThroughItems(t, registry, "owner")
	if len(items) != 1 || items[0].State != followthrough.StateHeld {
		t.Fatalf("active goal item = %+v, want one held", items)
	}
}

func TestGoalFollowThroughFailClosedScopeAndOffSwitch(t *testing.T) {
	for _, scope := range []string{"", "none", "shared"} {
		registry := filepath.Join(t.TempDir(), "followthrough.json")
		t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
		t.Setenv("CERAA_PROACTIVITY", "")
		dir := t.TempDir()
		spec := goalFollowThroughSpec(dir, map[string]any{
			"objective": "ship it", "status": "blocked", "reason": "waiting",
			"memory_scope": scope,
		})
		if _, err := runGoal(spec); err != nil {
			t.Fatal(err)
		}
		if items := goalFollowThroughItems(t, registry, "owner"); len(items) != 0 {
			t.Fatalf("scope %q registered an owner item: %+v", scope, items)
		}
	}

	registry := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "off")
	dir := t.TempDir()
	if _, err := runGoal(goalFollowThroughSpec(dir, map[string]any{
		"objective": "ship it", "status": "blocked", "reason": "waiting",
	})); err != nil {
		t.Fatal(err)
	}
	if items := goalFollowThroughItems(t, registry, "owner"); len(items) != 0 {
		t.Fatalf("proactivity off registered an item: %+v", items)
	}
}

func TestGoalFollowThroughGroupScopeStaysInGroup(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "")
	dir := t.TempDir()
	if _, err := runGoal(goalFollowThroughSpec(dir, map[string]any{
		"objective": "group work", "status": "blocked", "reason": "waiting",
		"memory_scope": "telegram-group:-100",
	})); err != nil {
		t.Fatal(err)
	}
	if items := goalFollowThroughItems(t, registry, "owner"); len(items) != 0 {
		t.Fatalf("group goal leaked into owner scope: %+v", items)
	}
	items := goalFollowThroughItems(t, registry, "telegram-group:-100")
	if len(items) != 1 || items[0].CreatorRole != followthrough.RoleMember {
		t.Fatalf("group item wrong: %+v", items)
	}
	if followthrough.CanNotifyOwner(items[0]) {
		t.Fatal("group item must never notify the owner")
	}
}

func TestInferGoalWatch(t *testing.T) {
	cases := []struct{ reason, target string }{
		{"command lgr is missing on this host", "lgr"},
		{"the `go` command is missing", "go"},
		{"missing command: rg", "rg"},
		{"runner is unavailable", "runner"},
		{"waiting on the lgr runner", "lgr"},
		{"command missing", ""},
		{"waiting on the vendor reply", ""},
		{"needs the owner's decision", ""},
	}
	for _, tc := range cases {
		kind, target := inferGoalWatch(tc.reason)
		if kind != followthrough.WatchManual || target != tc.target {
			t.Fatalf("inferGoalWatch(%q) = %s/%q, want manual/%q", tc.reason, kind, target, tc.target)
		}
	}
}
