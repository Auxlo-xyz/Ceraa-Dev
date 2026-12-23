package followthrough

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var noon = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

func testPolicy() Policy {
	p := DefaultPolicy()
	p.Location = time.UTC
	return p
}

func newTestStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	now := noon
	store := NewStore(filepath.Join(t.TempDir(), "followthrough.json"), testPolicy())
	store.SetClock(func() time.Time { return now })
	return store, &now
}

func mustCreate(t *testing.T, s *Store, it Item) Item {
	t.Helper()
	if it.Title == "" {
		it.Title = "Edgewise benchmark"
	}
	created, err := s.CreateItem(it)
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	return created
}

func dueItem(it Item) Item {
	it.NextCheckAt = noon.Add(-time.Minute)
	return it
}

func TestRegistryPersistsAtomicallyAt0600(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, Item{Title: "Runner watch", WatchKind: WatchCommand, WatchTarget: "runner"})
	info, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("registry mode = %o, want 600", info.Mode().Perm())
	}
	// A fresh store over the same file sees the record: restart safe.
	reopened := NewStore(store.Path(), testPolicy())
	got, err := reopened.GetItem(it.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Runner watch" || got.AuthorityLevel != AuthorityPrepare || got.State != StateWatching {
		t.Fatalf("unexpected reloaded item: %+v", got)
	}
	if got.ExpiresAt.IsZero() || got.NextCheckAt.IsZero() {
		t.Fatal("defaults for expiry and next check must be set")
	}
}

func TestCorruptRegistryIsNotReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "followthrough.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(path, testPolicy())
	if _, err := store.CreateItem(Item{Title: "x"}); err == nil {
		t.Fatal("corrupt registry must error, not silently reset")
	}
	data, _ := os.ReadFile(path)
	if string(data) != "{not json" {
		t.Fatal("corrupt registry file was overwritten")
	}
}

func TestCreateDefaultsAndValidation(t *testing.T) {
	store, _ := newTestStore(t)
	if _, err := store.CreateItem(Item{}); !errors.Is(err, ErrInvalidItem) {
		t.Fatalf("empty title err = %v", err)
	}
	if _, err := store.CreateItem(Item{Title: "x", State: "bogus"}); !errors.Is(err, ErrInvalidItem) {
		t.Fatalf("bogus state err = %v", err)
	}
	if _, err := store.CreateItem(Item{Title: "x", WatchKind: "bogus"}); !errors.Is(err, ErrInvalidItem) {
		t.Fatalf("bogus watch err = %v", err)
	}
	if _, err := store.CreateItem(Item{Title: "x", OwnerScope: ScopeShared}); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("shared scope err = %v", err)
	}
	if _, err := store.CreateItem(Item{Title: "x", CreatorRole: RoleMember}); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("member owner item err = %v", err)
	}
	it := mustCreate(t, store, Item{
		Title: "Service", WatchKind: WatchHTTPStatus,
		WatchTarget: "https://user:secret@example.com/health?token=abc",
	})
	if strings.Contains(it.WatchTargetRedacted, "secret") || strings.Contains(it.WatchTargetRedacted, "token") {
		t.Fatalf("redacted target leaks: %s", it.WatchTargetRedacted)
	}
	if _, err := store.CreateItem(Item{ID: it.ID, Title: "dupe"}); !errors.Is(err, ErrItemExists) {
		t.Fatalf("duplicate id err = %v", err)
	}
}

func TestUpsertBySourceDedupesOpenCommitment(t *testing.T) {
	store, _ := newTestStore(t)
	first, created, err := store.UpsertBySource(Item{Title: "Goal", SourceKind: SourceGoal, SourceID: "g1"})
	if err != nil || !created {
		t.Fatalf("first upsert: created=%v err=%v", created, err)
	}
	second, created, err := store.UpsertBySource(Item{Title: "Goal again", SourceKind: SourceGoal, SourceID: "g1"})
	if err != nil || created || second.ID != first.ID {
		t.Fatalf("second upsert duplicated: %+v created=%v err=%v", second, created, err)
	}
	if _, err := store.Transition(first.ID, StateDone, "owner", "finished"); err != nil {
		t.Fatal(err)
	}
	third, created, err := store.UpsertBySource(Item{Title: "Goal new", SourceKind: SourceGoal, SourceID: "g1"})
	if err != nil || !created || third.ID == first.ID {
		t.Fatalf("closed source should re-register: %+v created=%v err=%v", third, created, err)
	}
}

func TestStateMachineValidated(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, Item{})
	if _, err := store.Transition(it.ID, StatePreparing, "test", "prep"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Transition(it.ID, StateReady, "test", "ready"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Transition(it.ID, StateDone, "test", "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Transition(it.ID, StateWatching, "test", "revive"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("done to watching err = %v", err)
	}
	got, _ := store.GetItem(it.ID)
	if got.State != StateDone {
		t.Fatalf("illegal transition changed state to %s", got.State)
	}
	if len(got.Transitions) != 3 {
		t.Fatalf("audit transitions = %d, want 3", len(got.Transitions))
	}
	if got.Transitions[0].From != StateWatching || got.Transitions[0].To != StatePreparing {
		t.Fatalf("audit entry wrong: %+v", got.Transitions[0])
	}
	// Same-state is a harmless no-op for duplicate events.
	if _, err := store.Transition(it.ID, StateDone, "test", "again"); err != nil {
		t.Fatal(err)
	}
	if !CanTransition(StateBlocked, StateWatching) || CanTransition(StateExpired, StateWatching) {
		t.Fatal("transition table wrong at the edges")
	}
}

func TestBackoffScheduleAndIntervalClamp(t *testing.T) {
	p := testPolicy()
	want := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute,
		80 * time.Minute, 160 * time.Minute, 320 * time.Minute, 6 * time.Hour, 6 * time.Hour}
	for level, w := range want {
		if got := p.Backoff(level); got != w {
			t.Fatalf("Backoff(%d) = %v, want %v", level, got, w)
		}
	}
	if got := p.IntervalFor(Item{CheckInterval: time.Second}); got != 5*time.Minute {
		t.Fatalf("interval below floor = %v", got)
	}
	if got := p.IntervalFor(Item{CheckInterval: 24 * time.Hour}); got != 6*time.Hour {
		t.Fatalf("interval above ceiling = %v", got)
	}
	if got := p.IntervalFor(Item{CheckInterval: time.Hour}); got != time.Hour {
		t.Fatalf("explicit interval = %v", got)
	}
}

func TestQuietHoursAndCapDefaults(t *testing.T) {
	p := testPolicy()
	if p.DailyCap != 3 || p.DecisionExpiry != 7*24*time.Hour {
		t.Fatalf("defaults drifted: cap %d expiry %v", p.DailyCap, p.DecisionExpiry)
	}
	cases := map[int]bool{21: false, 22: true, 23: true, 0: true, 6: true, 7: false, 12: false}
	for hour, want := range cases {
		at := time.Date(2026, 12, 21, hour, 30, 0, 0, time.UTC)
		if got := p.InQuietHours(at); got != want {
			t.Fatalf("InQuietHours(%02d:30) = %v, want %v", hour, got, want)
		}
	}
	late := time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC)
	if end := p.QuietEndsAt(late); end.Hour() != 7 || end.Day() != 22 {
		t.Fatalf("QuietEndsAt(23:00) = %v", end)
	}
	early := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	if end := p.QuietEndsAt(early); end.Hour() != 7 || end.Day() != 21 {
		t.Fatalf("QuietEndsAt(03:00) = %v", end)
	}
}

func TestFingerprintStableAndBoundarySafe(t *testing.T) {
	if Fingerprint("a", "bc") == Fingerprint("ab", "c") {
		t.Fatal("fingerprint boundaries collide")
	}
	if Fingerprint("x", "y") != Fingerprint("x", "y") {
		t.Fatal("fingerprint is not stable")
	}
}

func TestScopeIsolationHelpers(t *testing.T) {
	owner := Item{OwnerScope: ScopeOwner}
	group := Item{OwnerScope: "telegram-group:-9"}
	if VisibleInScope(owner, "telegram-group:-9") {
		t.Fatal("owner item leaked into group scope")
	}
	if VisibleInScope(group, ScopeOwner) {
		t.Fatal("group item promoted into owner scope")
	}
	if !VisibleInScope(group, "telegram-group:-9") || !VisibleInScope(owner, ScopeOwner) {
		t.Fatal("same-scope visibility broken")
	}
	if VisibleInScope(owner, ScopeNone) || VisibleInScope(owner, ScopeShared) {
		t.Fatal("none or shared scope must see no items")
	}
	if !CanNotifyOwner(owner) {
		t.Fatal("owner item should notify owner")
	}
	if CanNotifyOwner(group) {
		t.Fatal("group item must not notify owner")
	}
	member := Item{OwnerScope: "telegram-group:-9", CreatorRole: RoleMember}
	if CanNotifyOwner(member) {
		t.Fatal("member item must not notify owner")
	}
	if CanCreateInScope("telegram-group:-9", ScopeOwner, RoleMember) {
		t.Fatal("member created owner work")
	}
	if CanCreateInScope(ScopeOwner, "telegram-group:-9", RoleOwner) {
		t.Fatal("cross-scope creation allowed")
	}
	if !CanCreateInScope("telegram-group:-9", "telegram-group:-9", RoleMember) {
		t.Fatal("member cannot create in own group")
	}
	store, _ := newTestStore(t)
	mustCreate(t, store, Item{Title: "Owner thing"})
	mustCreate(t, store, Item{Title: "Group thing", OwnerScope: "telegram-group:-9", CreatorRole: RoleMember})
	ownerItems, _ := store.ListItems(ScopeOwner)
	groupItems, _ := store.ListItems("telegram-group:-9")
	if len(ownerItems) != 1 || ownerItems[0].Title != "Owner thing" {
		t.Fatalf("owner list leaked: %+v", ownerItems)
	}
	if len(groupItems) != 1 || groupItems[0].Title != "Group thing" {
		t.Fatalf("group list leaked: %+v", groupItems)
	}
}

func TestAuthorityGuardPrepareOnlyDefault(t *testing.T) {
	prepare := Item{AuthorityLevel: AuthorityPrepare}
	for _, ok := range []ActionKind{ActionObserve, ActionReadOnlyCheck, ActionDraftPatch,
		ActionDraftPlan, ActionDraftMessage, ActionCompareOptions, ActionPreparePack, ActionCollectLogs} {
		if err := CheckAuthority(prepare, ok); err != nil {
			t.Fatalf("prepare authority refused %s: %v", ok, err)
		}
	}
	for _, forbidden := range []ActionKind{ActionPublish, ActionPost, ActionSubmit, ActionSpend,
		ActionBuy, ActionDeploy, ActionPush, ActionMessageThirdParty, ActionDelete,
		ActionOverwrite, ActionWidenScope, ActionBypassPreference, ActionClaimUnmeasured} {
		if err := CheckAuthority(prepare, forbidden); !errors.Is(err, ErrAuthorityViolation) {
			t.Fatalf("prepare authority allowed %s", forbidden)
		}
		// No authority level in this package grants these.
		resume := Item{AuthorityLevel: AuthorityResumeApprovedWork}
		if err := CheckAuthority(resume, forbidden); !errors.Is(err, ErrAuthorityViolation) {
			t.Fatalf("resume authority allowed %s", forbidden)
		}
	}
	if err := CheckAuthority(prepare, ActionResumeApproved); !errors.Is(err, ErrAuthorityViolation) {
		t.Fatal("prepare authority allowed resume")
	}
	resume := Item{AuthorityLevel: AuthorityResumeApprovedWork}
	if err := CheckAuthority(resume, ActionResumeApproved); err != nil {
		t.Fatalf("resume authority refused resume: %v", err)
	}
	observe := Item{AuthorityLevel: AuthorityObserve}
	if err := CheckAuthority(observe, ActionDraftPatch); !errors.Is(err, ErrAuthorityViolation) {
		t.Fatal("observe authority allowed drafting")
	}
	if err := GuardPreparation(prepare, []ActionKind{ActionDraftPatch, ActionPublish}); err == nil {
		t.Fatal("guard let a forbidden action through in a batch")
	}
	// Empty authority reads as prepare, the safe default.
	if err := CheckAuthority(Item{}, ActionDraftPlan); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionLifecycleSupersedeAndAnswer(t *testing.T) {
	store, now := newTestStore(t)
	it := mustCreate(t, store, Item{State: StateBlocked, BlockerKind: BlockerExternalService})
	first, updated, err := store.CreateDecision(Decision{
		FollowThroughID: it.ID,
		Question:        "Runner is still down. Approve a local compile?",
		Options: []Option{
			{ID: "local", Label: "Approve local compile", Reversible: true},
			{ID: "wait", Label: "Keep waiting", NextState: StateWatching, Reversible: true},
			{ID: "hold", Label: "Hold", NextState: StateHeld, Reversible: true},
		},
		RecommendedOptionID: "wait",
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != StateDecisionPending || updated.DecisionID != first.ID {
		t.Fatalf("item not decision pending: %+v", updated)
	}
	if first.ExpiresAt.Sub(*now) != 7*24*time.Hour {
		t.Fatalf("decision expiry = %v, want 7 days", first.ExpiresAt.Sub(*now))
	}
	// A newer decision supersedes the pending one.
	second, _, err := store.CreateDecision(Decision{
		FollowThroughID: it.ID,
		Question:        "Runner is back. Run the benchmark?",
		Options: []Option{
			{ID: "run", Label: "Run benchmark"},
			{ID: "hold", Label: "Hold", NextState: StateHeld},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	old, _ := store.GetDecision(first.ID)
	if old.State != DecisionSuperseded || old.SupersededBy != second.ID {
		t.Fatalf("supersede not recorded: %+v", old)
	}
	if _, _, _, err := store.AnswerDecision(first.ID, "local", ScopeOwner, "owner"); !errors.Is(err, ErrDecisionNotPending) {
		t.Fatalf("superseded decision executed: %v", err)
	}
	// Wrong scope cannot answer.
	if _, _, _, err := store.AnswerDecision(second.ID, "run", "telegram-group:-9", "member"); !errors.Is(err, ErrScopeViolation) {
		t.Fatalf("group answered owner decision: %v", err)
	}
	answered, item, option, err := store.AnswerDecisionEvent("evt-1", second.ID, "run", ScopeOwner, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if answered.State != DecisionAnswered || item.State != StateResumed || option.ID != "run" {
		t.Fatalf("answer not applied: %+v %+v", answered, item)
	}
	// Duplicate delivery does not resume twice.
	if _, _, _, err := store.AnswerDecisionEvent("evt-1", second.ID, "run", ScopeOwner, "owner"); !errors.Is(err, ErrDuplicateEvent) {
		t.Fatalf("duplicate event err = %v", err)
	}
	if _, _, _, err := store.AnswerDecision(second.ID, "hold", ScopeOwner, "owner"); !errors.Is(err, ErrDecisionNotPending) {
		t.Fatalf("answered decision re-answered: %v", err)
	}
}

func TestDecisionValidation(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, Item{})
	tooMany := Decision{FollowThroughID: it.ID, Question: "q?", Options: []Option{
		{ID: "a", Label: "A"}, {ID: "b", Label: "B"}, {ID: "c", Label: "C"}, {ID: "d", Label: "D"},
	}}
	if _, _, err := store.CreateDecision(tooMany); !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("four options err = %v", err)
	}
	badRec := Decision{FollowThroughID: it.ID, Question: "q?",
		Options: []Option{{ID: "a", Label: "A"}}, RecommendedOptionID: "nope"}
	if _, _, err := store.CreateDecision(badRec); !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("bad recommendation err = %v", err)
	}
	dupe := Decision{FollowThroughID: it.ID, Question: "q?",
		Options: []Option{{ID: "a", Label: "A"}, {ID: "a", Label: "Again"}}}
	if _, _, err := store.CreateDecision(dupe); !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("duplicate option err = %v", err)
	}
}

func TestDecisionExpiryHoldsItem(t *testing.T) {
	store, now := newTestStore(t)
	it := mustCreate(t, store, Item{State: StateBlocked})
	decision, _, err := store.CreateDecision(Decision{
		FollowThroughID: it.ID, Question: "Proceed?",
		Options: []Option{{ID: "yes", Label: "Yes"}, {ID: "hold", Label: "Hold", NextState: StateHeld}},
	})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(8 * 24 * time.Hour)
	if _, _, _, err := store.AnswerDecision(decision.ID, "yes", ScopeOwner, "owner"); !errors.Is(err, ErrDecisionNotPending) {
		t.Fatalf("expired decision executed: %v", err)
	}
	got, _ := store.GetItem(it.ID)
	if got.State != StateHeld {
		t.Fatalf("expired decision left item in %s, want held", got.State)
	}
	d, _ := store.GetDecision(decision.ID)
	if d.State != DecisionExpired {
		t.Fatalf("decision state = %s", d.State)
	}
}

func TestExpireDueItemsAndDecisions(t *testing.T) {
	store, _ := newTestStore(t)
	stale := mustCreate(t, store, Item{Title: "Stale", ExpiresAt: noon.Add(-time.Hour)})
	decided := mustCreate(t, store, Item{Title: "Decided", State: StateBlocked})
	if _, _, err := store.CreateDecision(Decision{
		FollowThroughID: decided.ID, Question: "q?",
		Options:   []Option{{ID: "a", Label: "A"}},
		ExpiresAt: noon.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	expiredDecisions, expiredItems, err := store.ExpireDue(noon)
	if err != nil {
		t.Fatal(err)
	}
	if len(expiredDecisions) != 1 || len(expiredItems) != 1 || expiredItems[0].ID != stale.ID {
		t.Fatalf("expiry wrong: decisions %+v items %+v", expiredDecisions, expiredItems)
	}
	got, _ := store.GetItem(decided.ID)
	if got.State != StateHeld {
		t.Fatalf("decision expiry left item %s", got.State)
	}
}

func TestNotificationPolicyDedupeQuietCapCooldown(t *testing.T) {
	p := testPolicy()
	it := Item{OwnerScope: ScopeOwner}
	// Same fingerprint never repeats.
	it.NotifiedFingerprints = []string{"fp1"}
	if v := p.EvaluateNotification(it, NotifyChanged, "fp1", false, noon, 0); !v.Suppress {
		t.Fatalf("repeat fingerprint verdict = %+v", v)
	}
	if v := p.EvaluateNotification(it, NotifyChanged, "", false, noon, 0); !v.Suppress {
		t.Fatal("empty fingerprint must suppress")
	}
	// Quiet hours pend ordinary messages; urgent safety bypasses.
	late := time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC)
	if v := p.EvaluateNotification(it, NotifyReady, "fp2", false, late, 0); !v.Pend {
		t.Fatalf("quiet verdict = %+v", v)
	}
	if v := p.EvaluateNotification(it, NotifySafety, "fp2", true, late, 99); !v.Send {
		t.Fatalf("urgent verdict = %+v", v)
	}
	// Daily cap pends.
	if v := p.EvaluateNotification(it, NotifyReady, "fp2", false, noon, 3); !v.Pend {
		t.Fatalf("cap verdict = %+v", v)
	}
	// Cooldown pends a changed fingerprint.
	it.LastNotifiedAt = noon.Add(-10 * time.Minute)
	if v := p.EvaluateNotification(it, NotifyChanged, "fp2", false, noon, 0); !v.Pend {
		t.Fatalf("cooldown verdict = %+v", v)
	}
	it.LastNotifiedAt = noon.Add(-2 * time.Hour)
	if v := p.EvaluateNotification(it, NotifyChanged, "fp2", false, noon, 0); !v.Send {
		t.Fatalf("send verdict = %+v", v)
	}
	// Recovery only closes announced items.
	quiet := Item{OwnerScope: ScopeOwner}
	if v := p.EvaluateNotification(quiet, NotifyRecovery, "fp9", false, noon, 0); !v.Suppress {
		t.Fatal("unannounced recovery must suppress")
	}
	quiet.Announced = true
	if v := p.EvaluateNotification(quiet, NotifyRecovery, "fp9", false, noon, 0); !v.Send {
		t.Fatal("announced recovery must send")
	}
}

func TestClaimConfirmFailNotification(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, Item{})
	verdict, _, err := store.ClaimNotification(it.ID, NotifyReady, "fp1", "Ready.", false, noon)
	if err != nil || !verdict.Send {
		t.Fatalf("claim = %+v err=%v", verdict, err)
	}
	// Claimed fingerprint dedupes before confirmation, so a second tick or
	// a restart cannot repeat it.
	verdict, _, err = store.ClaimNotification(it.ID, NotifyReady, "fp1", "Ready.", false, noon)
	if err != nil || !verdict.Suppress {
		t.Fatalf("second claim = %+v err=%v", verdict, err)
	}
	if sent, _ := store.SentToday(ScopeOwner, noon); sent != 1 {
		t.Fatalf("sent today = %d, want 1", sent)
	}
	// Failed delivery pends and returns the cap slot; owner not marked told.
	if err := store.FailNotification(it.ID, "fp1", "Ready.", noon); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetItem(it.ID)
	if !got.PendingNotification || got.Announced {
		t.Fatalf("failed send state wrong: %+v", got)
	}
	if sent, _ := store.SentToday(ScopeOwner, noon); sent != 0 {
		t.Fatalf("failed send kept cap slot: %d", sent)
	}
	// Retry after cooldown-free pend sends, then confirms.
	verdict, _, err = store.ClaimNotification(it.ID, NotifyReady, "fp1", "Ready.", false, noon)
	if err != nil || !verdict.Send {
		t.Fatalf("retry claim = %+v err=%v", verdict, err)
	}
	if err := store.ConfirmNotification(it.ID, "fp1", noon); err != nil {
		t.Fatal(err)
	}
	got, _ = store.GetItem(it.ID)
	if !got.Announced || got.NotificationCount != 1 || got.LastNotifiedPrint != "fp1" {
		t.Fatalf("confirmed state wrong: %+v", got)
	}
	verdict, _, _ = store.ClaimNotification(it.ID, NotifyReady, "fp1", "Ready.", false, noon.Add(2*time.Hour))
	if !verdict.Suppress {
		t.Fatal("confirmed fingerprint repeated")
	}
}

func TestDailyCapAcrossItems(t *testing.T) {
	store, _ := newTestStore(t)
	for i := 0; i < 4; i++ {
		it := mustCreate(t, store, Item{Title: "Item"})
		verdict, _, err := store.ClaimNotification(it.ID, NotifyReady, Fingerprint("fp", it.ID), "Ready.", false, noon)
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 && !verdict.Send {
			t.Fatalf("claim %d = %+v, want send", i, verdict)
		}
		if i == 3 && !verdict.Pend {
			t.Fatalf("fourth claim = %+v, want pend at cap 3", verdict)
		}
	}
	// Next day the cap resets.
	it := mustCreate(t, store, Item{Title: "Tomorrow"})
	verdict, _, err := store.ClaimNotification(it.ID, NotifyReady, "fp-next", "Ready.", false, noon.Add(24*time.Hour))
	if err != nil || !verdict.Send {
		t.Fatalf("next day claim = %+v err=%v", verdict, err)
	}
}

func TestWatcherNoChangeSendsNothingAndBacksOff(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{
		State: StateBlocked, WatchKind: WatchJobState, WatchTarget: "job-1",
		BlockerKind: BlockerExternalService, BlockerSummary: "Runner unavailable.",
	}))
	watcher := &Watcher{Store: store, Probes: Probes{
		Job: func(string) (StateProbe, error) {
			return StateProbe{State: "waiting", Summary: "Runner still unavailable."}, nil
		},
	}}
	now := noon
	for tick := 0; tick < 3; tick++ {
		result, err := watcher.Tick(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Notifications) != 0 {
			t.Fatalf("tick %d notified on no change: %+v", tick, result.Notifications)
		}
		got, _ := store.GetItem(it.ID)
		now = got.NextCheckAt.Add(time.Second)
	}
	got, _ := store.GetItem(it.ID)
	if got.BackoffLevel == 0 {
		t.Fatal("backoff never grew on repeated no-change checks")
	}
	if got.State != StateBlocked {
		t.Fatalf("state moved on no change: %s", got.State)
	}
}

func TestWatcherChangedFingerprintSendsOnce(t *testing.T) {
	store, _ := newTestStore(t)
	target := filepath.Join(t.TempDir(), "result.txt")
	it := mustCreate(t, store, dueItem(Item{
		State: StateBlocked, WatchKind: WatchFile, WatchTarget: target,
		BlockerKind: BlockerMissingInput, BlockerSummary: "Benchmark output missing.",
	}))
	watcher := &Watcher{Store: store, FileRoots: []string{filepath.Dir(target)}}
	// Baseline: file missing, silence.
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 0 {
		t.Fatalf("baseline tick notified: %+v err=%v", result.Notifications, err)
	}
	if err := os.WriteFile(target, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetItem(it.ID)
	result, err = watcher.Tick(context.Background(), got.NextCheckAt.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notifications) != 1 || result.Notifications[0].Kind != NotifyBlockerCleared {
		t.Fatalf("cleared tick notifications = %+v", result.Notifications)
	}
	if strings.Contains(result.Notifications[0].Text, it.ID) {
		t.Fatal("notification text leaks internal ID")
	}
	got, _ = store.GetItem(it.ID)
	if got.State != StateReady {
		t.Fatalf("cleared item state = %s, want ready", got.State)
	}
	// Confirm delivery, then further ticks stay silent.
	n := result.Notifications[0]
	if err := store.ConfirmNotification(it.ID, n.Fingerprint, noon); err != nil {
		t.Fatal(err)
	}
	result, err = watcher.Tick(context.Background(), noon.Add(24*time.Hour))
	if err != nil || len(result.Notifications) != 0 {
		t.Fatalf("repeat tick notified: %+v err=%v", result.Notifications, err)
	}
}

func TestWatcherQuietHoursPendThenFlush(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{
		State: StateWatching, WatchKind: WatchTaskState, WatchTarget: "task-1",
	}))
	done := false
	watcher := &Watcher{Store: store, Probes: Probes{
		Task: func(string) (StateProbe, error) {
			if done {
				return StateProbe{State: "done", Summary: "Helper finished.", Done: true}, nil
			}
			return StateProbe{State: "running", Summary: "Helper running."}, nil
		},
	}}
	if _, err := watcher.Tick(context.Background(), noon); err != nil {
		t.Fatal(err)
	}
	done = true
	late := time.Date(2026, 12, 21, 23, 30, 0, 0, time.UTC)
	// Force due during quiet hours.
	_, _ = store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.NextCheckAt = late.Add(-time.Minute)
		return nil
	})
	result, err := watcher.Tick(context.Background(), late)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notifications) != 0 || result.Pended != 1 {
		t.Fatalf("quiet tick = %+v, want one pended", result)
	}
	got, _ := store.GetItem(it.ID)
	if !got.PendingNotification {
		t.Fatal("quiet change was dropped instead of pended")
	}
	morning := time.Date(2026, 12, 22, 7, 5, 0, 0, time.UTC)
	result, err = watcher.Tick(context.Background(), morning)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notifications) != 1 {
		t.Fatalf("morning flush notifications = %+v", result.Notifications)
	}
}

func TestWatcherCooldownPendsChangedFingerprint(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{
		State: StateBlocked, WatchKind: WatchHealthState, WatchTarget: "companion",
	}))
	state := "degraded"
	watcher := &Watcher{Store: store, Probes: Probes{
		Health: func(string) (StateProbe, error) {
			return StateProbe{State: state, Summary: "Companion is " + state + "."}, nil
		},
	}}
	if _, err := watcher.Tick(context.Background(), noon); err != nil {
		t.Fatal(err)
	}
	state = "worse"
	_, _ = store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.NextCheckAt = noon.Add(-time.Minute)
		return nil
	})
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 1 {
		t.Fatalf("first change notifications = %+v err=%v", result.Notifications, err)
	}
	if err := store.ConfirmNotification(it.ID, result.Notifications[0].Fingerprint, noon); err != nil {
		t.Fatal(err)
	}
	state = "critical"
	_, _ = store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.NextCheckAt = noon.Add(9 * time.Minute)
		return nil
	})
	result, err = watcher.Tick(context.Background(), noon.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notifications) != 0 || result.Pended != 1 {
		t.Fatalf("cooldown tick = %+v, want pended not dropped", result)
	}
	result, err = watcher.Tick(context.Background(), noon.Add(2*time.Hour))
	if err != nil || len(result.Notifications) != 1 {
		t.Fatalf("post-cooldown flush = %+v err=%v", result.Notifications, err)
	}
}

func TestWatcherCommandAllowlistOnly(t *testing.T) {
	store, _ := newTestStore(t)
	evil := mustCreate(t, store, dueItem(Item{
		Title: "Planted", State: StateWatching, WatchKind: WatchCommand,
		WatchTarget: "rm -rf /",
	}))
	watcher := &Watcher{Store: store, CommandTemplates: map[string][]string{
		"runner": {"/bin/true"},
	}}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) != 1 || !errors.Is(result.Errors[0].Err, ErrWatchNotAllowlisted) {
		t.Fatalf("allowlist errors = %+v", result.Errors)
	}
	if len(result.Notifications) != 0 {
		t.Fatal("planted command produced a notification")
	}
	got, _ := store.GetItem(evil.ID)
	if got.State != StateWatching {
		t.Fatalf("probe failure transitioned state to %s", got.State)
	}
	// Allowlisted template that succeeds clears the blocker.
	ok := mustCreate(t, store, dueItem(Item{
		Title: "Runner", State: StateBlocked, WatchKind: WatchCommand, WatchTarget: "runner",
	}))
	result, err = watcher.Tick(context.Background(), noon.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range result.Notifications {
		if n.ItemID == ok.ID && n.Kind == NotifyBlockerCleared {
			found = true
		}
	}
	if !found {
		t.Fatalf("allowlisted command did not clear: %+v", result.Notifications)
	}
}

func TestWatcherHTTPInjectableProbe(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{
		State: StateBlocked, WatchKind: WatchHTTPStatus,
		WatchTarget: "https://example.com/health?token=secret",
	}))
	status := 503
	watcher := &Watcher{Store: store, Probes: Probes{
		HTTP: func(_ context.Context, target string) (HTTPProbe, error) {
			return HTTPProbe{StatusCode: status, BodyHash: "abc"}, nil
		},
	}}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 0 {
		t.Fatalf("503 baseline notified: %+v", result.Notifications)
	}
	status = 200
	_, _ = store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.NextCheckAt = noon.Add(-time.Minute)
		return nil
	})
	result, err = watcher.Tick(context.Background(), noon.Add(2*time.Hour))
	if err != nil || len(result.Notifications) != 1 {
		t.Fatalf("recovery notifications = %+v err=%v", result.Notifications, err)
	}
	if strings.Contains(result.Notifications[0].Text, "secret") {
		t.Fatal("notification leaked watch target secret")
	}
	// No injected probe: error recorded, no alert, no transition.
	store2, _ := newTestStore(t)
	it2 := mustCreate(t, store2, dueItem(Item{State: StateBlocked, WatchKind: WatchHTTPStatus, WatchTarget: "https://example.com"}))
	bare := &Watcher{Store: store2}
	result, err = bare.Tick(context.Background(), noon)
	if err != nil || len(result.Errors) != 1 || len(result.Notifications) != 0 {
		t.Fatalf("bare http tick = %+v err=%v", result, err)
	}
	got, _ := store2.GetItem(it2.ID)
	if got.State != StateBlocked {
		t.Fatalf("missing probe transitioned state to %s", got.State)
	}
}

func TestWatcherTimeManualAndFileRoots(t *testing.T) {
	store, _ := newTestStore(t)
	review := mustCreate(t, store, dueItem(Item{
		Title: "Review held plan", State: StateWatching, WatchKind: WatchTime,
		WatchTarget: noon.Add(-time.Hour).Format(time.RFC3339),
	}))
	watcher := &Watcher{Store: store}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 1 || result.Notifications[0].ItemID != review.ID {
		t.Fatalf("time watch = %+v err=%v", result.Notifications, err)
	}
	// Manual watch with no probe is stable and silent.
	store2, _ := newTestStore(t)
	mustCreate(t, store2, dueItem(Item{
		Title: "Waiting on reply", State: StateWatching, WatchKind: WatchManual,
		BlockerSummary: "Waiting for an external reply.",
	}))
	bare := &Watcher{Store: store2}
	for i := 0; i < 2; i++ {
		result, err = bare.Tick(context.Background(), noon.Add(time.Duration(i)*time.Hour))
		if err != nil || len(result.Notifications) != 0 {
			t.Fatalf("manual tick %d notified: %+v", i, result.Notifications)
		}
	}
	// File watch outside approved roots is refused.
	store3, _ := newTestStore(t)
	mustCreate(t, store3, dueItem(Item{
		Title: "Outside", State: StateWatching, WatchKind: WatchFile, WatchTarget: "/etc/hostname",
	}))
	guarded := &Watcher{Store: store3, FileRoots: []string{t.TempDir()}}
	result, err = guarded.Tick(context.Background(), noon)
	if err != nil || len(result.Errors) != 1 || !errors.Is(result.Errors[0].Err, ErrScopeViolation) {
		t.Fatalf("file root guard = %+v err=%v", result.Errors, err)
	}
}

func TestWatcherFailedWorkAndDecisionCreation(t *testing.T) {
	store, _ := newTestStore(t)
	failed := mustCreate(t, store, dueItem(Item{
		Title: "Helper task", State: StateWatching, WatchKind: WatchTaskState, WatchTarget: "task-9",
	}))
	watcher := &Watcher{Store: store, Probes: Probes{
		Task: func(string) (StateProbe, error) {
			return StateProbe{State: "lost", Summary: "Helper was lost and left no report.", Failed: true}, nil
		},
	}}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 1 || result.Notifications[0].Kind != NotifyFailedWork {
		t.Fatalf("failed work tick = %+v err=%v", result.Notifications, err)
	}
	got, _ := store.GetItem(failed.ID)
	if got.State != StateBlocked || got.BlockerKind != BlockerFailedWork {
		t.Fatalf("failed item = %+v", got)
	}
	// Probe asking for a decision creates a durable decision record.
	store2, _ := newTestStore(t)
	it := mustCreate(t, store2, dueItem(Item{
		Title: "Experiment", State: StateBlocked, WatchKind: WatchManual,
	}))
	deciding := &Watcher{Store: store2, Probes: Probes{
		Manual: func(Item) (ProbeResult, error) {
			return ProbeResult{
				Fingerprint: "fp-decide", Summary: "Options are prepared.",
				DecisionNeeded: true, Question: "Run it locally or keep waiting?",
				Options: []Option{
					{ID: "local", Label: "Run locally"},
					{ID: "wait", Label: "Keep waiting", NextState: StateWatching},
				},
			}, nil
		},
	}}
	result, err = deciding.Tick(context.Background(), noon)
	if err != nil || len(result.DecisionsCreated) != 1 || len(result.Notifications) != 1 {
		t.Fatalf("decision tick = %+v err=%v", result, err)
	}
	if result.Notifications[0].Kind != NotifyDecision || len(result.Notifications[0].Options) != 2 {
		t.Fatalf("decision notification = %+v", result.Notifications[0])
	}
	got, _ = store2.GetItem(it.ID)
	if got.State != StateDecisionPending || got.DecisionID != result.DecisionsCreated[0].ID {
		t.Fatalf("decision item = %+v", got)
	}
}

func TestWatcherResumeAuthorityResumesOnClear(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{
		State: StateBlocked, WatchKind: WatchJobState, WatchTarget: "job-2",
		AuthorityLevel: AuthorityResumeApprovedWork,
	}))
	watcher := &Watcher{Store: store, Probes: Probes{
		Job: func(string) (StateProbe, error) {
			return StateProbe{State: "available", Summary: "Runner is back.", Cleared: true}, nil
		},
	}}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 1 {
		t.Fatalf("resume tick = %+v err=%v", result, err)
	}
	got, _ := store.GetItem(it.ID)
	if got.State != StateResumed {
		t.Fatalf("resume-authority item state = %s, want resumed", got.State)
	}
}

func TestPreparationCandidatesAndLifecycle(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{
		State: StateBlocked, WatchKind: WatchManual,
		PrepareHint: "Draft the benchmark plan.", BlockerSummary: "Runner down.",
	}))
	watcher := &Watcher{Store: store}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.PreparationCandidates) != 1 {
		t.Fatalf("candidates = %+v err=%v", result.PreparationCandidates, err)
	}
	// Observe-only items never become preparation candidates.
	observe := mustCreate(t, store, Item{
		Title: "Observe only", State: StateBlocked, WatchKind: WatchManual,
		PrepareHint: "Draft something.", AuthorityLevel: AuthorityObserve,
	})
	if _, err := store.BeginPreparation(observe.ID, "child-x", "attempt-x"); !errors.Is(err, ErrAuthorityViolation) {
		t.Fatalf("observe preparation err = %v", err)
	}
	if _, err := store.BeginPreparation(it.ID, "child-1", "attempt-1"); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetItem(it.ID)
	if got.State != StatePreparing || got.ChildID != "child-1" {
		t.Fatalf("preparing item = %+v", got)
	}
	// Stale attempt cannot complete over the live one.
	if _, err := store.CompletePreparation(it.ID, "attempt-old", StateReady, nil, "done"); err == nil {
		t.Fatal("stale attempt completed preparation")
	}
	done, err := store.CompletePreparation(it.ID, "attempt-1", StateReady,
		[]string{"artifacts/plan.md"}, "Benchmark plan drafted.")
	if err != nil {
		t.Fatal(err)
	}
	if done.State != StateReady || len(done.PreparedArtifactRefs) != 1 || done.ChildID != "" {
		t.Fatalf("completed preparation = %+v", done)
	}
}

func TestReconcileLostPreparation(t *testing.T) {
	store, _ := newTestStore(t)
	// Non-idempotent loss becomes a failed_work decision with exact loss.
	lost := mustCreate(t, store, Item{State: StateBlocked, PrepareHint: "Draft the pack."})
	if _, err := store.BeginPreparation(lost.ID, "child-lost", "attempt-7"); err != nil {
		t.Fatal(err)
	}
	// Idempotent loss reschedules a retry.
	retry := mustCreate(t, store, Item{
		Title: "Idempotent prep", State: StateBlocked,
		PrepareHint: "Collect logs.", IdempotentPreparation: true,
	})
	if _, err := store.BeginPreparation(retry.ID, "child-retry", "attempt-8"); err != nil {
		t.Fatal(err)
	}
	// Live child is left alone.
	live := mustCreate(t, store, Item{Title: "Live prep", State: StateBlocked, PrepareHint: "Draft."})
	if _, err := store.BeginPreparation(live.ID, "child-live", "attempt-9"); err != nil {
		t.Fatal(err)
	}
	results, err := store.Reconcile(noon, func(childID string) bool { return childID == "child-live" })
	if err != nil {
		t.Fatal(err)
	}
	byItem := map[string]ReconcileResult{}
	for _, r := range results {
		byItem[r.ItemID] = r
	}
	if byItem[lost.ID].Action != "decision_created" || strings.Contains(byItem[lost.ID].Loss, "child-lost") || strings.Contains(byItem[lost.ID].Loss, "attempt-7") || !strings.Contains(byItem[lost.ID].Loss, "did not survive") {
		t.Fatalf("lost reconcile = %+v", byItem[lost.ID])
	}
	got, _ := store.GetItem(lost.ID)
	if got.State != StateDecisionPending || got.BlockerKind != BlockerFailedWork {
		t.Fatalf("lost item = %+v", got)
	}
	decision, found, err := store.PendingDecision(lost.ID)
	if err != nil || !found || len(decision.Options) != 3 {
		t.Fatalf("loss decision = %+v found=%v err=%v", decision, found, err)
	}
	if byItem[retry.ID].Action != "retry_scheduled" {
		t.Fatalf("retry reconcile = %+v", byItem[retry.ID])
	}
	got, _ = store.GetItem(retry.ID)
	if got.State != StateWatching || got.BlockerKind != BlockerFailedWork {
		t.Fatalf("retry item = %+v", got)
	}
	if _, ok := byItem[live.ID]; ok {
		t.Fatal("live preparation was reconciled away")
	}
	got, _ = store.GetItem(live.ID)
	if got.State != StatePreparing {
		t.Fatalf("live item state = %s", got.State)
	}
	// Reconcile is idempotent: a second boot creates no second decision.
	results, err = store.Reconcile(noon, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.ItemID == lost.ID {
			t.Fatalf("second reconcile repeated loss handling: %+v", r)
		}
	}
}

func TestInvalidModelOutputNoTransition(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, Item{State: StatePreparing, ChildID: "c1", AttemptID: "a1"})
	bad := []string{
		`not json`,
		`{"verdict":"explode","next_state":"ready"}`,
		`{"verdict":"ready","next_state":"bogus"}`,
		`{"verdict":"ready","next_state":"resumed"}`, // no resume authority
		`{"verdict":"decision","next_state":"decision_pending","question":"q?","options":[{"id":"a","label":"A"},{"id":"b","label":"B"},{"id":"c","label":"C"},{"id":"d","label":"D"}]}`,
		`{"verdict":"ready","next_state":"ready","options":[{"id":"a","label":"A"}]}`,
		`{"verdict":"ready","next_state":"ready","surprise":true}`,
	}
	for _, payload := range bad {
		if _, _, err := store.ApplyModelOutput(it.ID, []byte(payload), "model"); !errors.Is(err, ErrInvalidModelOutput) {
			t.Fatalf("payload %s err = %v", payload, err)
		}
		got, _ := store.GetItem(it.ID)
		if got.State != StatePreparing {
			t.Fatalf("invalid output %s moved state to %s", payload, got.State)
		}
	}
	verdict, updated, err := store.ApplyModelOutput(it.ID,
		[]byte(`{"verdict":"ready","next_state":"ready","evidence":"Plan drafted.","artifact_ref":"artifacts/plan.md"}`), "model")
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Verdict != "ready" || updated.State != StateReady || len(updated.PreparedArtifactRefs) != 1 {
		t.Fatalf("valid output not applied: %+v %+v", verdict, updated)
	}
}

func TestSessionContextCappedAndScoped(t *testing.T) {
	p := testPolicy()
	items := []Item{
		{ID: "1", Title: "Owner decision", OwnerScope: ScopeOwner, SessionID: "s1", State: StateDecisionPending},
		{ID: "2", Title: "Group secret", OwnerScope: "telegram-group:-9", SessionID: "s1", State: StateReady},
		{ID: "3", Title: "Other session", OwnerScope: ScopeOwner, SessionID: "s2", State: StateReady},
		{ID: "4", Title: "Finished", OwnerScope: ScopeOwner, SessionID: "s1", State: StateDone},
		{ID: "5", Title: strings.Repeat("Long title ", 40), OwnerScope: ScopeOwner, SessionID: "s1",
			State: StateBlocked, BlockerSummary: strings.Repeat("blocked because reasons ", 20)},
	}
	ctx := p.SessionContext(items, ScopeOwner, "s1")
	if ctx == "" {
		t.Fatal("session context empty")
	}
	if len(ctx) > p.SessionContextCap {
		t.Fatalf("session context %d bytes over cap %d", len(ctx), p.SessionContextCap)
	}
	if strings.Contains(ctx, "Group secret") || strings.Contains(ctx, "Other session") || strings.Contains(ctx, "Finished") {
		t.Fatalf("session context leaked or included closed work:\n%s", ctx)
	}
	if !strings.Contains(ctx, "Things still open from earlier:") ||
		!strings.Contains(ctx, "waiting on you") {
		t.Fatalf("session context missing decision:\n%s", ctx)
	}
	for _, jargon := range []string{"follow-through", "decision pending", "ready for review", "held"} {
		if strings.Contains(ctx, jargon) {
			t.Fatalf("session context carries registry wording %q:\n%s", jargon, ctx)
		}
	}
	if strings.Contains(ctx, "\u2014") {
		t.Fatal("session context contains an em dash")
	}
	if got := p.SessionContext(nil, ScopeOwner, "s1"); got != "" {
		t.Fatalf("empty context = %q", got)
	}
}

func TestStatePacketCapped(t *testing.T) {
	p := testPolicy()
	it := Item{
		Title: "Edgewise benchmark", Objective: strings.Repeat("objective ", 200),
		State: StateBlocked, BlockerSummary: strings.Repeat("runner down ", 100),
		PrepareHint: "Draft the experiment pack.", AuthorityLevel: AuthorityPrepare,
	}
	packet := p.StatePacket(it, strings.Repeat("evidence ", 200))
	if len(packet) > p.StatePacketCap {
		t.Fatalf("state packet %d bytes over cap %d", len(packet), p.StatePacketCap)
	}
	for _, want := range []string{"While Edgewise benchmark is waiting", "it is stuck", "You may get things ready, nothing more.", "Reply with your judgement"} {
		if !strings.Contains(packet, want) {
			t.Fatalf("packet missing %q:\n%s", want, packet)
		}
	}
}

func TestDigestBuilderDedupesFingerprints(t *testing.T) {
	p := testPolicy()
	items := []Item{
		{ID: "1", Title: "Decision item", State: StateDecisionPending, DecisionID: "d1", LastFingerprint: "fp1"},
		{ID: "2", Title: "Ready item", State: StateReady, LastFingerprint: "fp2",
			PreparedArtifactRefs: []string{"artifacts/plan.md"}},
		{ID: "3", Title: "Blocked item", State: StateBlocked, LastFingerprint: "fp3",
			BlockerSummary: "Runner down.", LastChangedAt: noon},
		{ID: "4", Title: "Lost item", State: StateBlocked, LastFingerprint: "fp4",
			BlockerKind: BlockerFailedWork, BlockerSummary: "Child lost."},
		{ID: "5", Title: "Expired item", State: StateExpired, LastFingerprint: "fp5"},
	}
	decisions := []Decision{
		{ID: "d1", FollowThroughID: "1", Question: "Run it?", State: DecisionPending},
		{ID: "d2", FollowThroughID: "3", Question: "Old question?", State: DecisionExpired},
	}
	morning := p.BuildDigest(DigestMorning, items, decisions, noon, nil)
	if !strings.Contains(morning.Text, "Waiting on you") || !strings.Contains(morning.Text, "Ready to look at") {
		t.Fatalf("morning digest:\n%s", morning.Text)
	}
	if strings.Contains(morning.Text, "Blocked item") {
		t.Fatalf("morning digest included plain blocked item:\n%s", morning.Text)
	}
	// Already-sent fingerprints suppress repeats across surfaces.
	sent := map[string]bool{}
	for _, fp := range morning.Fingerprints {
		sent[fp] = true
	}
	again := p.BuildDigest(DigestMorning, items, decisions, noon, sent)
	if again.Text != "" {
		t.Fatalf("digest repeated sent fingerprints:\n%s", again.Text)
	}
	evening := p.BuildDigest(DigestEvening, items, decisions, noon, nil)
	if !strings.Contains(evening.Text, "Moved today") || !strings.Contains(evening.Text, "Needs your call") {
		t.Fatalf("evening digest:\n%s", evening.Text)
	}
	mistake := p.BuildDigest(DigestMistake, items, decisions, noon, nil)
	for _, want := range []string{"Work got lost", "Let go", "Questions that timed out"} {
		if !strings.Contains(mistake.Text, want) {
			t.Fatalf("mistake digest missing %q:\n%s", want, mistake.Text)
		}
	}
	if strings.Contains(morning.Text+evening.Text+mistake.Text, "\u2014") {
		t.Fatal("digest contains an em dash")
	}
	empty := p.BuildDigest(DigestMorning, nil, nil, noon, nil)
	if empty.Text != "" || len(empty.Fingerprints) != 0 {
		t.Fatalf("empty digest = %+v", empty)
	}
}

func TestHeldReviewPendsAndDedupes(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, dueItem(Item{Title: "Held plan", State: StateHeld}))
	watcher := &Watcher{Store: store}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil || len(result.Notifications) != 1 || result.Notifications[0].Kind != NotifyReview {
		t.Fatalf("held review = %+v err=%v", result.Notifications, err)
	}
	if err := store.ConfirmNotification(it.ID, result.Notifications[0].Fingerprint, noon); err != nil {
		t.Fatal(err)
	}
	// Same day again: fingerprint dedupe keeps it silent even if forced due.
	_, _ = store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.NextCheckAt = noon.Add(-time.Minute)
		return nil
	})
	result, err = watcher.Tick(context.Background(), noon.Add(2*time.Hour))
	if err != nil || len(result.Notifications) != 0 {
		t.Fatalf("held review repeated: %+v", result.Notifications)
	}
}

func TestDeleteBySessionCascades(t *testing.T) {
	store, _ := newTestStore(t)
	keep := mustCreate(t, store, Item{Title: "Keep", SessionID: "s-keep"})
	gone := mustCreate(t, store, Item{Title: "Gone", SessionID: "s-gone", State: StateBlocked})
	if _, _, err := store.CreateDecision(Decision{
		FollowThroughID: gone.ID, Question: "q?",
		Options: []Option{{ID: "a", Label: "A"}},
	}); err != nil {
		t.Fatal(err)
	}
	removed, err := store.DeleteBySessionIDs([]string{"s-gone"})
	if err != nil || removed != 1 {
		t.Fatalf("removed = %d err=%v", removed, err)
	}
	if _, err := store.GetItem(gone.ID); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("deleted item still present: %v", err)
	}
	decisions, _ := store.ListDecisions("")
	if len(decisions) != 0 {
		t.Fatalf("decisions survived cascade: %+v", decisions)
	}
	if _, err := store.GetItem(keep.ID); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateItemCannotChangeIdentityOrScope(t *testing.T) {
	store, _ := newTestStore(t)
	it := mustCreate(t, store, Item{})
	updated, err := store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.ID = "hijacked"
		cur.OwnerScope = "telegram-group:-9"
		cur.BlockerSummary = "New evidence."
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != it.ID || updated.OwnerScope != ScopeOwner {
		t.Fatalf("identity changed through update: %+v", updated)
	}
	if _, err := store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.State = StateExpired
		cur.State = StateDone
		return nil
	}); err != nil {
		// watching to done is legal; this only documents the path.
		t.Fatal(err)
	}
	if _, err := store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.State = StateWatching
		return nil
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("illegal update transition err = %v", err)
	}
}

func TestWatcherAcceptanceRunnerReturns(t *testing.T) {
	// The design acceptance scenario in miniature: a blocked goal with a
	// missing runner is watched, prepares a pack, sends nothing while
	// unchanged, and pushes once when the runner appears.
	store, _ := newTestStore(t)
	it, created, err := store.UpsertBySource(dueItem(Item{
		Title: "Edgewise offense defense experiment", SourceKind: SourceGoal, SourceID: "goal-1",
		State: StateBlocked, WatchKind: WatchCommand, WatchTarget: "runner",
		BlockerKind:    BlockerExternalService,
		BlockerSummary: "LagrangeCloud runner unavailable.",
		PrepareHint:    "Prepare the experiment patch and benchmark plan.",
		SessionID:      "s1", ChatID: 42,
	}))
	if err != nil || !created {
		t.Fatalf("register: created=%v err=%v", created, err)
	}
	watcher := &Watcher{Store: store, CommandTemplates: map[string][]string{
		"runner": {"/bin/false"},
	}}
	result, err := watcher.Tick(context.Background(), noon)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notifications) != 0 {
		t.Fatalf("unchanged blocker notified: %+v", result.Notifications)
	}
	if len(result.PreparationCandidates) != 1 {
		t.Fatalf("preparation candidates = %+v", result.PreparationCandidates)
	}
	// Prepare the pack while waiting.
	if _, err := store.BeginPreparation(it.ID, "child-1", "attempt-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompletePreparation(it.ID, "attempt-1", StateBlocked,
		[]string{"artifacts/experiment-pack.md"}, "Experiment pack prepared."); err != nil {
		t.Fatal(err)
	}
	// Runner returns.
	watcher.CommandTemplates["runner"] = []string{"/bin/true"}
	_, _ = store.UpdateItem(it.ID, "test", func(cur *Item) error {
		cur.NextCheckAt = noon.Add(-time.Minute)
		return nil
	})
	result, err = watcher.Tick(context.Background(), noon.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notifications) != 1 {
		t.Fatalf("runner return notifications = %+v", result.Notifications)
	}
	n := result.Notifications[0]
	if n.Kind != NotifyBlockerCleared || !strings.Contains(n.Text, "something ready to show you") {
		t.Fatalf("runner return notification = %+v", n)
	}
	got, _ := store.GetItem(it.ID)
	if got.State != StateReady {
		t.Fatalf("item state = %s, want ready", got.State)
	}
}
