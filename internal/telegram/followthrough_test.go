package telegram

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/followthrough"
)

const followThroughTestOwner = int64(424242)

// followThroughTestSetup points the singleton at a scratch registry,
// pins the owner, and stubs the edit and wake seams. It returns the
// registry path and pointers to the recorded edits and wakes.
func followThroughTestSetup(t *testing.T) (string, *[]string, *[]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", path)
	t.Setenv("CERAA_PROACTIVITY", "")

	previousOwner := resolvedOwnerID.Load()
	setResolvedOwnerID(followThroughTestOwner)
	t.Cleanup(func() { resolvedOwnerID.Store(previousOwner) })

	edits := &[]string{}
	wakes := &[]string{}
	previousEdit, previousWake := followThroughEdit, followThroughWake
	followThroughEdit = func(token string, chatID int64, messageID int, text string, markup map[string]any) {
		*edits = append(*edits, text)
		if markup != nil {
			*edits = append(*edits, "<keyboard kept>")
		}
	}
	followThroughWake = func(token string, owner int64, item followthrough.Item, decision followthrough.Decision, option followthrough.Option) {
		*wakes = append(*wakes, followThroughWakePrompt(item, decision, option))
	}
	t.Cleanup(func() { followThroughEdit, followThroughWake = previousEdit, previousWake })
	return path, edits, wakes
}

func followThroughTestDecision(t *testing.T, decisionID string) (followthrough.Item, followthrough.Decision) {
	t.Helper()
	store := FollowThroughStore()
	if store == nil {
		t.Fatal("FollowThroughStore returned nil with proactivity on")
	}
	item, err := store.CreateItem(followthrough.Item{
		Title:      "Ship the benchmark",
		Objective:  "Publish measured numbers",
		OwnerScope: followthrough.ScopeOwner,
		SourceKind: followthrough.SourceGoal,
		SourceID:   "goal-1",
		WatchKind:  followthrough.WatchManual,
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	decision, _, err := store.CreateDecision(followthrough.Decision{
		ID:              decisionID,
		FollowThroughID: item.ID,
		Question:        "Retry the benchmark, or hold it?",
		Options: []followthrough.Option{
			{ID: "retry", Label: "Retry benchmark", Action: "rerun the bounded benchmark", Reversible: true},
			{ID: "hold", Label: "Hold", Action: "keep the commitment and stop checking", Reversible: true, NextState: followthrough.StateHeld},
		},
	})
	if err != nil {
		t.Fatalf("CreateDecision: %v", err)
	}
	return item, decision
}

func followThroughTap(data string, fromID, chatID int64) *callbackQuery {
	q := &callbackQuery{ID: "tap-" + data, Data: data}
	q.From.ID = fromID
	q.Message = &tgCallbackMessage{MessageID: 7, Text: "question"}
	q.Message.Chat.ID = chatID
	return q
}

func TestFollowThroughKeyboardByteLimit(t *testing.T) {
	followThroughTestSetup(t)
	_, decision := followThroughTestDecision(t, "")
	keyboard := followThroughKeyboard(decision.ID, decision.Options)
	rows := keyboard["inline_keyboard"].([][]map[string]string)
	if len(rows) != len(decision.Options) {
		t.Fatalf("keyboard rows = %d, want %d", len(rows), len(decision.Options))
	}
	for i, row := range rows {
		data := row[0]["callback_data"]
		if len(data) > 64 {
			t.Fatalf("callback_data %q is %d bytes, over the 64 byte limit", data, len(data))
		}
		if want := "ft:" + decision.ID + ":" + string(rune('0'+i)); data != want {
			t.Fatalf("callback_data = %q, want %q", data, want)
		}
	}

	// A caller-supplied ID far too long for callback_data falls back to
	// the short reference, still inside the limit, and still resolves.
	longID := "ftd_" + strings.Repeat("a", 200)
	data := followThroughCallbackData(longID, 1)
	if len(data) > 64 {
		t.Fatalf("long-ID callback_data %q is %d bytes, over the 64 byte limit", data, len(data))
	}
	store := FollowThroughStore()
	item, err := store.CreateItem(followthrough.Item{
		Title: "Long ID item", OwnerScope: followthrough.ScopeOwner,
		SourceKind: followthrough.SourceManual, SourceID: "manual-long",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if _, _, err := store.CreateDecision(followthrough.Decision{
		ID: longID, FollowThroughID: item.ID, Question: "Go?",
		Options: []followthrough.Option{{ID: "go", Label: "Go"}, {ID: "stop", Label: "Stop", NextState: followthrough.StateHeld}},
	}); err != nil {
		t.Fatalf("CreateDecision long ID: %v", err)
	}
	ref := strings.TrimSuffix(strings.TrimPrefix(data, "ft:"), ":1")
	resolved, err := resolveFollowThroughDecision(store, ref)
	if err != nil || resolved.ID != longID {
		t.Fatalf("resolve long ID = %q, %v; want %q", resolved.ID, err, longID)
	}
}

func TestFollowThroughCallbackAnswerDurableAcrossNewStore(t *testing.T) {
	path, edits, wakes := followThroughTestSetup(t)
	item, decision := followThroughTestDecision(t, "")

	handleFollowThroughCallback("token", followThroughTap(
		followThroughCallbackData(decision.ID, 0), followThroughTestOwner, followThroughTestOwner))

	if len(*wakes) != 1 {
		t.Fatalf("wakes = %d, want 1", len(*wakes))
	}
	if !strings.Contains((*wakes)[0], "Retry benchmark") || !strings.Contains((*wakes)[0], "Do only that, exactly as shown") {
		t.Fatalf("wake prompt is not bounded to the chosen option: %q", (*wakes)[0])
	}
	if len(*edits) != 1 || !strings.Contains((*edits)[0], "Retry benchmark it is.") {
		t.Fatalf("edits = %v, want one chosen edit with buttons stripped", *edits)
	}

	// A fresh store over the same file, as after a restart, sees the
	// answer and the resumed item.
	fresh := followthrough.NewStore(path, followthrough.DefaultPolicy())
	stored, err := fresh.GetDecision(decision.ID)
	if err != nil {
		t.Fatalf("GetDecision after restart: %v", err)
	}
	if stored.State != followthrough.DecisionAnswered || stored.AnswerOptionID != "retry" {
		t.Fatalf("stored decision = %s/%q, want answered/retry", stored.State, stored.AnswerOptionID)
	}
	storedItem, err := fresh.GetItem(item.ID)
	if err != nil {
		t.Fatalf("GetItem after restart: %v", err)
	}
	if storedItem.State != followthrough.StateResumed {
		t.Fatalf("stored item state = %s, want resumed", storedItem.State)
	}

	// A second tap on the same button runs nothing again.
	second := followThroughTap(followThroughCallbackData(decision.ID, 0), followThroughTestOwner, followThroughTestOwner)
	second.ID = "tap-second"
	handleFollowThroughCallback("token", second)
	if len(*wakes) != 1 {
		t.Fatalf("wakes after second tap = %d, want still 1", len(*wakes))
	}
	if last := (*edits)[len(*edits)-1]; !strings.Contains(last, "already answered") {
		t.Fatalf("second tap edit = %q, want already-answered fact", last)
	}
}

func TestFollowThroughSupersededTapDoesNotExecute(t *testing.T) {
	_, edits, wakes := followThroughTestSetup(t)
	item, first := followThroughTestDecision(t, "")
	store := FollowThroughStore()
	second, _, err := store.CreateDecision(followthrough.Decision{
		FollowThroughID: item.ID,
		Question:        "Newer question?",
		Options: []followthrough.Option{
			{ID: "retry", Label: "Retry benchmark", Reversible: true},
			{ID: "hold", Label: "Hold", NextState: followthrough.StateHeld},
		},
	})
	if err != nil {
		t.Fatalf("CreateDecision superseding: %v", err)
	}

	handleFollowThroughCallback("token", followThroughTap(
		followThroughCallbackData(first.ID, 0), followThroughTestOwner, followThroughTestOwner))

	if len(*wakes) != 0 {
		t.Fatalf("superseded tap woke the session %d times, want 0", len(*wakes))
	}
	if len(*edits) != 1 || !strings.Contains((*edits)[0], "newer question replaced") {
		t.Fatalf("edits = %v, want one plain replaced fact", *edits)
	}
	storedFirst, err := store.GetDecision(first.ID)
	if err != nil || storedFirst.State != followthrough.DecisionSuperseded {
		t.Fatalf("first decision = %s, %v; want superseded", storedFirst.State, err)
	}
	pending, found, err := store.PendingDecision(item.ID)
	if err != nil || !found || pending.ID != second.ID {
		t.Fatalf("pending decision = %q found=%v err=%v, want the newer decision", pending.ID, found, err)
	}
}

func TestFollowThroughCallbackOwnerOnly(t *testing.T) {
	_, edits, wakes := followThroughTestSetup(t)
	_, decision := followThroughTestDecision(t, "")
	data := followThroughCallbackData(decision.ID, 0)

	// A stranger in their own chat, and the owner tapping from a group
	// chat, both get silence and neither answers.
	handleFollowThroughCallback("token", followThroughTap(data, 999, 999))
	handleFollowThroughCallback("token", followThroughTap(data, followThroughTestOwner, -100123))

	if len(*wakes) != 0 || len(*edits) != 0 {
		t.Fatalf("non-owner taps produced wakes=%v edits=%v, want silence", *wakes, *edits)
	}
	stored, err := FollowThroughStore().GetDecision(decision.ID)
	if err != nil || stored.State != followthrough.DecisionPending {
		t.Fatalf("decision = %s, %v; want still pending", stored.State, err)
	}
}

func TestFollowThroughProactivityOffDisablesStore(t *testing.T) {
	followThroughTestSetup(t)
	if FollowThroughStore() == nil {
		t.Fatal("store is nil with proactivity on")
	}
	t.Setenv("CERAA_PROACTIVITY", "off")
	if FollowThroughStore() != nil {
		t.Fatal("store is not nil with CERAA_PROACTIVITY=off")
	}
}

func TestFollowThroughManualProbeCommandExists(t *testing.T) {
	available, err := followThroughManualProbe(followthrough.Item{
		SourceKind: followthrough.SourceGoal, WatchTarget: "sh", State: followthrough.StateWatching,
	})
	if err != nil || !available.Cleared {
		t.Fatalf("sh probe = %+v, %v; want cleared", available, err)
	}
	missing, err := followThroughManualProbe(followthrough.Item{
		SourceKind: followthrough.SourceGoal, WatchTarget: "ceraa-no-such-command-xyz", State: followthrough.StateWatching,
	})
	if err != nil || missing.Cleared || missing.Ready {
		t.Fatalf("missing probe = %+v, %v; want not cleared", missing, err)
	}
	// A target that is not a plain command name is never looked up.
	label, err := followThroughManualProbe(followthrough.Item{
		SourceKind: followthrough.SourceGoal, WatchTarget: "deploy the thing; rm -rf /", State: followthrough.StateWatching,
	})
	if err != nil || label.Cleared {
		t.Fatalf("label probe = %+v, %v; want silent manual fingerprint", label, err)
	}
}
