package telegram

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBridgeStatePersistsSessionAndProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	workspace := t.TempDir()
	t.Setenv("CERAA_WORKSPACE_ROOT", workspace)
	project := filepath.Join(workspace, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	state := loadBridgeStateFromFile(path)
	if err := state.setSession(42, "session-a"); err != nil {
		t.Fatal(err)
	}
	if err := state.setProject(42, project); err != nil {
		t.Fatal(err)
	}
	if err := state.setTimezone(42, "Africa/Nairobi"); err != nil {
		t.Fatal(err)
	}
	loaded := loadBridgeStateFromFile(path)
	if loaded.sessionID(42) != "session-a" {
		t.Fatalf("session = %q", loaded.sessionID(42))
	}
	if loaded.project(42) == "" {
		t.Fatal("expected persisted project")
	}
	if loaded.projectForSession("session-a") == "" {
		t.Fatal("expected session project")
	}
	if loaded.timezone(42) != "Africa/Nairobi" {
		t.Fatalf("timezone = %q", loaded.timezone(42))
	}
	if loaded.timezoneForSession("session-a") != "Africa/Nairobi" {
		t.Fatalf("timezone for session = %q", loaded.timezoneForSession("session-a"))
	}
}

func TestBridgeStateDefaultsToWorkspaceRoot(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv("CERAA_WORKSPACE_ROOT", workspace)
	state := loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	if state.project(42) != workspace {
		t.Fatalf("implicit project = %q", state.project(42))
	}
	if state.projectForSession("session-a") != workspace {
		t.Fatalf("implicit session project = %q", state.projectForSession("session-a"))
	}
}

func TestBridgeStateRejectsMalformedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	if err := os.WriteFile(path, []byte(`{"allowed_user_id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if state := loadBridgeStateFromFile(path); state.loadErr == nil {
		t.Fatal("malformed bridge state must fail closed")
	}
}

func TestBridgeStateRejectsNegativeAllowedUserID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	if err := os.WriteFile(path, []byte(`{"allowed_user_id":-1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if state := loadBridgeStateFromFile(path); state.loadErr == nil {
		t.Fatal("negative bridge-state allowlist must fail closed")
	}
}

func TestBridgeStateClaimIsSingleOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	state := loadBridgeStateFromFile(path)
	claimed, err := state.claimAllowedUserID(42)
	if err != nil || !claimed {
		t.Fatalf("first claim = %t, %v", claimed, err)
	}
	claimed, err = state.claimAllowedUserID(99)
	if err != nil || claimed {
		t.Fatalf("second claim = %t, %v", claimed, err)
	}
}

func TestBridgeStateRuntimeValues(t *testing.T) {
	t.Setenv("CERAA_MODEL", "test/model")
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	state := loadBridgeStateFromFile(path)
	if err := state.setModel("test/model"); err != nil {
		t.Fatal(err)
	}
	if err := state.setAgent("plan"); err != nil {
		t.Fatal(err)
	}
	model, agent := state.values()
	if model != "test/model" || agent != "plan" {
		t.Fatalf("runtime values = %q %q", model, agent)
	}
}

// TestSetReasoningValidatesAndPersists pins that a bad level is rejected instead
// of being sent to the provider, and that "default" clears the override.
func TestSetReasoningValidatesAndPersists(t *testing.T) {
	state := loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	if err := state.setReasoning("high"); err != nil {
		t.Fatalf("setReasoning: %v", err)
	}
	if state.reasoning() != "high" {
		t.Fatalf("reasoning = %q", state.reasoning())
	}
	if err := state.setReasoning("turbo"); err == nil {
		t.Fatal("an unknown level must be rejected")
	}
	if err := state.setReasoning(""); err != nil {
		t.Fatalf("clearing: %v", err)
	}
	if state.reasoning() != "" {
		t.Fatalf("reasoning = %q, want cleared", state.reasoning())
	}
}

// TestExpectAnswerRoutesTheNextMessageToTheQuestion pins that a typed answer is
// claimed by the question that asked for it, and only once.
//
// Without this, a free-form answer is indistinguishable from a new task, so the
// answer would be run as a prompt and the question would time out.
func TestExpectAnswerRoutesTheNextMessageToTheQuestion(t *testing.T) {
	state := loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	state.expectAnswer("q-1", 4242)

	if _, waiting := state.takeAnswer(9999); waiting {
		t.Fatal("another chat must not claim this answer")
	}
	if requestID, waiting := state.takeAnswer(4242); !waiting || requestID != "q-1" {
		t.Fatalf("takeAnswer = %q, %v", requestID, waiting)
	}
	if _, waiting := state.takeAnswer(4242); waiting {
		t.Fatal("a second message must be treated as a new task, not another answer")
	}
}

// TestClearAnswerDropsAStaleExpectation pins the fix for a question answered
// by a button: the typed-answer expectation must not survive it, or the next
// plain message is eaten and misreported as an expired question.
func TestClearAnswerDropsAStaleExpectation(t *testing.T) {
	state := loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	state.expectAnswer("q-1", 4242)
	state.clearAnswer("q-1")
	if requestID, waiting := state.takeAnswer(4242); waiting {
		t.Fatalf("a cleared expectation still claimed the message: %q", requestID)
	}
}

// A file the user sends must reach the next run as context, or "check that
// file out" resolves against stale conversation. This is the regression test
// for a run that read "that file" as .gitignore minutes after a zip arrived,
// because the save notice was a chat message no run ever saw.
func TestPendingUploadsReachTheNextPromptOnce(t *testing.T) {
	state := loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	state.noteUpload(uploadKey{chatID: 4242, userID: 4242}, "document", "/tmp/ceraa-uploads/file_0.zip", "app-designer.zip")
	state.noteUpload(uploadKey{chatID: 4242, userID: 4242}, "photo", "/tmp/ceraa-uploads/photo.jpg", "")

	notes := state.takeUploads(uploadKey{chatID: 4242, userID: 4242})
	if len(notes) != 2 {
		t.Fatalf("takeUploads = %d notes, want 2", len(notes))
	}
	if notes[0].name != "app-designer.zip" || notes[1].kind != "photo" {
		t.Fatalf("notes out of order or misrecorded: %+v", notes)
	}
	if again := state.takeUploads(uploadKey{chatID: 4242, userID: 4242}); len(again) != 0 {
		t.Fatalf("the next prompt would be told about the same upload twice: %+v", again)
	}
	if other := state.takeUploads(uploadKey{chatID: 9999, userID: 9999}); len(other) != 0 {
		t.Fatal("another chat must not see this chat's uploads")
	}
}

func TestPendingUploadsAreBoundedPerChat(t *testing.T) {
	state := loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	for i := 0; i < maxPendingUploads+3; i++ {
		state.noteUpload(uploadKey{chatID: 4242, userID: 4242}, "document", "/tmp/f.zip", "f.zip")
	}
	if notes := state.takeUploads(uploadKey{chatID: 4242, userID: 4242}); len(notes) != maxPendingUploads {
		t.Fatalf("takeUploads = %d notes, want the %d most recent", len(notes), maxPendingUploads)
	}
}

func TestUploadContextNamesThePathAndTheReferent(t *testing.T) {
	// uploadContext reads defaultState, so this test borrows it and drains it.
	// Anything left behind would leak into the next prompt of the live bot in
	// tests that share the process, which is why the take is asserted empty.
	defaultState.noteUpload(uploadKey{chatID: 4242, userID: 4242}, "document", "/tmp/ceraa-uploads/file_0.zip", "app-designer.zip")
	context := uploadContext(uploadKey{chatID: 4242, userID: 4242})
	for _, want := range []string{"/tmp/ceraa-uploads/file_0.zip", "app-designer.zip", "that file", "Files the user sent since your last reply"} {
		if !strings.Contains(context, want) {
			t.Errorf("upload context missing %q:\n%s", want, context)
		}
	}
	if strings.HasPrefix(context, "[") {
		t.Errorf("upload context still opens with a bracketed stage direction:\n%s", context)
	}
	if leftover := defaultState.takeUploads(uploadKey{chatID: 4242, userID: 4242}); len(leftover) != 0 {
		t.Fatalf("upload context did not consume the notes: %+v", leftover)
	}
	if withUploadContext(uploadKey{chatID: 4242, userID: 4242}, "hello") != "hello" {
		t.Error("a prompt with no uploads must pass through unchanged")
	}
}

func TestBridgeStateForgetSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	state := loadBridgeStateFromFile(path)
	if err := state.setSession(42, "session-a"); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.SessionProjects["session-a"] = "/tmp/proj"
	state.Groups["-100"] = &groupConfig{Sessions: map[string]string{"0": "session-a", "7": "session-b"}}
	state.mu.Unlock()
	if err := state.forgetSessions([]string{"session-a"}); err != nil {
		t.Fatal(err)
	}
	if got := state.sessionID(42); got == "session-a" || got == "" || got == "42" {
		t.Fatalf("private binding after forget = %q, want a fresh id", got)
	}
	if _, ok := state.SessionProjects["session-a"]; ok {
		t.Fatal("session project pin retained")
	}
	group := state.Groups["-100"]
	if _, ok := group.Sessions["0"]; ok {
		t.Fatal("group binding retained")
	}
	if group.Sessions["7"] != "session-b" {
		t.Fatal("other topic binding lost")
	}
	loaded := loadBridgeStateFromFile(path)
	if loaded.sessionID(42) == "session-a" {
		t.Fatal("forgotten binding persisted")
	}
}

func TestAdoptOrphanSessionBindingHealsZeroChatSwitch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	state := loadBridgeStateFromFile(path)
	// The dashboard switch that landed on chat "0" while the chat itself
	// stayed bound to the older session.
	if err := state.setSession(42, "session-old"); err != nil {
		t.Fatal(err)
	}
	if err := state.setSession(0, "session-picked"); err != nil {
		t.Fatal(err)
	}
	if err := state.adoptOrphanSessionBinding(42); err != nil {
		t.Fatal(err)
	}
	if got := state.sessionID(42); got != "session-picked" {
		t.Fatalf("chat session = %q, want the picked session", got)
	}
	loaded := loadBridgeStateFromFile(path)
	if got := loaded.sessionID(42); got != "session-picked" {
		t.Fatalf("persisted chat session = %q", got)
	}
	if _, ok := loaded.ActiveSessions["0"]; ok {
		t.Fatal("orphan zero-chat binding survived adoption")
	}
	// No orphan: adoption is a no-op and never clobbers the binding.
	if err := state.adoptOrphanSessionBinding(42); err != nil {
		t.Fatal(err)
	}
	if got := state.sessionID(42); got != "session-picked" {
		t.Fatalf("session after no-op adoption = %q", got)
	}
}

func TestOwnerChatIDUsesResolvedOwnerOverBridgeState(t *testing.T) {
	previous := resolvedOwnerID.Load()
	defer resolvedOwnerID.Store(previous)
	// Owner configured by env or config: resolved, but bridge state may
	// carry no allowed id at all.
	resolvedOwnerID.Store(42)
	if got := ownerChatID(0); got != 42 {
		t.Fatalf("ownerChatID = %d, want resolved owner 42", got)
	}
	resolvedOwnerID.Store(0)
	if got := ownerChatID(7); got != 7 {
		t.Fatalf("ownerChatID fallback = %d, want 7", got)
	}
}
