package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/supervisor"
)

const (
	testOwnerID = int64(4242)
	testBotID   = int64(777000)
	testGroupID = int64(-1001234567890)
)

// groupTestState swaps in a fresh bridge state and bot identity for one
// test, restoring both after.
func groupTestState(t *testing.T) {
	t.Helper()
	previous := defaultState
	defaultState = loadBridgeStateFromFile(filepath.Join(t.TempDir(), "bridge-state.json"))
	previousIdentity := botSelf()
	setBotIdentity(botIdentity{ID: testBotID, Username: "CeraaBot"})
	previousOwner := resolvedOwnerID.Load()
	setResolvedOwnerID(testOwnerID)
	groupRateMu.Lock()
	groupRateHits = map[int64][]time.Time{}
	groupRateNotice = map[int64]time.Time{}
	groupRateMu.Unlock()
	t.Cleanup(func() {
		defaultState = previous
		setBotIdentity(previousIdentity)
		resolvedOwnerID.Store(previousOwner)
	})
}

func decodeUpdate(t *testing.T, raw string) update {
	t.Helper()
	var u update
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	return u
}

func TestGroupUpdateDecoding(t *testing.T) {
	// The emoji before the mention is two UTF-16 units: offset 3, not 2.
	u := decodeUpdate(t, `{"update_id":1,"message":{"message_id":9,
		"chat":{"id":-1001234567890,"type":"supergroup","title":"Builders","is_forum":true},
		"from":{"id":99,"first_name":"Ada","username":"ada"},
		"message_thread_id":12,"is_topic_message":true,
		"text":"🔥 @CeraaBot summarise this",
		"entities":[{"type":"mention","offset":3,"length":9}],
		"reply_to_message":{"message_id":8,"from":{"id":777000,"is_bot":true,"first_name":"Ceraa"},
			"forum_topic_created":{"name":"Releases"}}}}`)
	msg := u.Message
	if msg == nil || msg.Chat.Type != "supergroup" || msg.Chat.Title != "Builders" || !msg.Chat.IsForum {
		t.Fatalf("chat = %+v", msg)
	}
	if msg.MessageThreadID != 12 || !msg.IsTopicMessage {
		t.Fatalf("thread = %d topic=%v", msg.MessageThreadID, msg.IsTopicMessage)
	}
	if got := utf16Slice(msg.Text, 3, 9); got != "@CeraaBot" {
		t.Fatalf("mention slice = %q", got)
	}
	if topicNameOf(msg) != "Releases" {
		t.Fatalf("topic name = %q", topicNameOf(msg))
	}

	join := decodeUpdate(t, `{"update_id":2,"my_chat_member":{
		"chat":{"id":-1001234567890,"type":"supergroup","title":"Builders"},
		"from":{"id":4242},
		"old_chat_member":{"status":"left","user":{"id":777000,"is_bot":true}},
		"new_chat_member":{"status":"member","user":{"id":777000,"is_bot":true}}}}`)
	if join.MyChatMember == nil || join.MyChatMember.NewChatMember.Status != "member" {
		t.Fatalf("my_chat_member = %+v", join.MyChatMember)
	}

	mig := decodeUpdate(t, `{"update_id":3,"message":{"message_id":1,
		"chat":{"id":-555,"type":"group","title":"Old"},
		"from":{"id":4242},"migrate_to_chat_id":-100999}}`)
	if mig.Message.MigrateToChatID != -100999 {
		t.Fatalf("migrate_to = %d", mig.Message.MigrateToChatID)
	}
	mig2 := decodeUpdate(t, `{"update_id":4,"message":{"message_id":1,
		"chat":{"id":-100999,"type":"supergroup","title":"Old"},
		"from":{"id":4242},"migrate_from_chat_id":-555}}`)
	if mig2.Message.MigrateFromChatID != -555 {
		t.Fatalf("migrate_from = %d", mig2.Message.MigrateFromChatID)
	}
}

func groupMsg(fromID int64, text string, entities ...tgEntity) *tgMessage {
	return &tgMessage{
		Chat:     tgChat{ID: testGroupID, Type: "supergroup", Title: "Builders"},
		From:     tgUser{ID: fromID, FirstName: "Ada"},
		Text:     text,
		Entities: entities,
	}
}

func mentionEntity(offset int) tgEntity {
	return tgEntity{Type: "mention", Offset: offset, Length: 9}
}

func TestGroupGatingMatrix(t *testing.T) {
	self := botIdentity{ID: testBotID, Username: "CeraaBot"}
	enabled := &groupConfig{Approved: true, Present: true}
	answerAll := &groupConfig{Approved: true, Present: true, AnswerAll: true}
	pending := &groupConfig{Present: true}
	disabled := &groupConfig{Approved: true, Present: true, Disabled: true}
	member := int64(99)

	reply := groupMsg(member, "and this?")
	reply.ReplyToMessage = &struct {
		MessageID         int    `json:"message_id"`
		From              tgUser `json:"from"`
		ForumTopicCreated *struct {
			Name string `json:"name"`
		} `json:"forum_topic_created"`
	}{MessageID: 1, From: tgUser{ID: testBotID, IsBot: true}}

	cases := []struct {
		name string
		msg  *tgMessage
		cfg  *groupConfig
		want groupAction
	}{
		{"member plain enabled", groupMsg(member, "hello all"), enabled, groupDrop},
		{"member mention enabled", groupMsg(member, "@CeraaBot hi", mentionEntity(0)), enabled, groupPrompt},
		{"member reply enabled", reply, enabled, groupPrompt},
		{"member plain answerall", groupMsg(member, "hello all"), answerAll, groupPrompt},
		{"member command addressed", groupMsg(member, "/help@CeraaBot"), enabled, groupCommand},
		{"member command bare", groupMsg(member, "/help"), enabled, groupDrop},
		{"member command other bot", groupMsg(member, "/help@OtherBot"), enabled, groupDrop},
		{"member command answerall bare", groupMsg(member, "/deploy"), answerAll, groupDrop},
		{"member mention pending", groupMsg(member, "@CeraaBot hi", mentionEntity(0)), pending, groupDrop},
		{"member mention disabled", groupMsg(member, "@CeraaBot hi", mentionEntity(0)), disabled, groupDrop},
		{"member mention unknown group", groupMsg(member, "@CeraaBot hi", mentionEntity(0)), nil, groupDrop},
		{"owner mention pending", groupMsg(testOwnerID, "@CeraaBot hi", mentionEntity(0)), pending, groupOwnerHint},
		{"owner command pending", groupMsg(testOwnerID, "/group@CeraaBot enable"), pending, groupCommand},
		{"owner plain enabled", groupMsg(testOwnerID, "hello all"), enabled, groupDrop},
		{"owner mention enabled", groupMsg(testOwnerID, "@CeraaBot hi", mentionEntity(0)), enabled, groupPrompt},
		{"quoted mention no entity", groupMsg(member, "he said @CeraaBot hi"), enabled, groupDrop},
		{"other bot mention", groupMsg(member, "@OtherBot hi", tgEntity{Type: "mention", Offset: 0, Length: 9}), enabled, groupDrop},
	}
	for _, tc := range cases {
		action, _, _, _ := classifyGroupMessage(tc.msg, tc.cfg, self, testOwnerID)
		if action != tc.want {
			t.Errorf("%s: action = %v, want %v", tc.name, action, tc.want)
		}
	}

	// Mention stripping survives astral characters before the span.
	msg := groupMsg(member, "🔥 @CeraaBot summarise", mentionEntity(3))
	action, prompt, _, _ := classifyGroupMessage(msg, enabled, self, testOwnerID)
	if action != groupPrompt || prompt != "🔥  summarise" {
		t.Errorf("strip: action=%v prompt=%q", action, prompt)
	}
	// A text_mention carrying the bot id counts without a username match.
	tm := groupMsg(member, "Ceraa summarise", tgEntity{Type: "text_mention", Offset: 0, Length: 5, User: &tgUser{ID: testBotID}})
	if action, _, _, _ := classifyGroupMessage(tm, enabled, self, testOwnerID); action != groupPrompt {
		t.Errorf("text_mention: action=%v", action)
	}
	// Private chat never classifies as group work.
	priv := &tgMessage{Chat: tgChat{ID: testOwnerID, Type: "private"}, From: tgUser{ID: testOwnerID}, Text: "hi"}
	if action, _, _, _ := classifyGroupMessage(priv, enabled, self, testOwnerID); action != groupDrop {
		t.Errorf("private: action=%v", action)
	}
}

func TestGroupSilentRejection(t *testing.T) {
	groupTestState(t)
	cap := beginCapture(t)
	// Member in a group the bot was never approved for.
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 1, Message: groupMsg(99, "@CeraaBot hi", mentionEntity(0))})
	// Member reaching for an owner command in an enabled group.
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 2, Message: groupMsg(99, "/restart@CeraaBot")})
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 3, Message: groupMsg(99, "/group@CeraaBot cap 5")})
	if got := cap.text(); got != "" {
		t.Fatalf("group refusals were not silent: %q", got)
	}
}

func TestGroupJoinEnableKickRejoin(t *testing.T) {
	groupTestState(t)
	cap := beginCapture(t)
	join := decodeUpdate(t, fmt.Sprintf(`{"update_id":1,"my_chat_member":{
		"chat":{"id":%d,"type":"supergroup","title":"Builders"},
		"from":{"id":%d},
		"old_chat_member":{"status":"left","user":{"id":%d,"is_bot":true}},
		"new_chat_member":{"status":"member","user":{"id":%d,"is_bot":true}}}}`,
		testGroupID, testOwnerID, testBotID, testBotID))
	handleMyChatMember("tok", testOwnerID, join)
	if !strings.Contains(cap.text(), "not enabled in this group yet") {
		t.Fatalf("welcome missing: %q", cap.text())
	}
	if defaultState.group(testGroupID).enabled() {
		t.Fatal("group enabled before owner approval")
	}

	// A member tap on the enable button does nothing.
	q := &callbackQuery{ID: "cb1", Data: "group:enable"}
	q.From.ID = 99
	q.Message = &tgCallbackMessage{Chat: tgChat{ID: testGroupID, Type: "supergroup", Title: "Builders"}, MessageID: 5}
	handleGroupCallback("tok", testOwnerID, q)
	if defaultState.group(testGroupID).enabled() {
		t.Fatal("member tap enabled the group")
	}
	// The owner tap enables and opens the session.
	q.From.ID = testOwnerID
	handleGroupCallback("tok", testOwnerID, q)
	cfg := defaultState.group(testGroupID)
	if !cfg.enabled() || cfg.Sessions["0"] == "" {
		t.Fatalf("after owner enable: %+v", cfg)
	}
	sessionID := cfg.Sessions["0"]

	// Kick suspends approval and archives the binding. Membership may
	// change while the bot is away, so re-add revives neither approval
	// nor the old session: members get silence until the owner
	// re-enables, and re-enabling starts a fresh session.
	kick := decodeUpdate(t, fmt.Sprintf(`{"update_id":2,"my_chat_member":{
		"chat":{"id":%d,"type":"supergroup","title":"Builders"},
		"from":{"id":99},
		"old_chat_member":{"status":"member","user":{"id":%d,"is_bot":true}},
		"new_chat_member":{"status":"kicked","user":{"id":%d,"is_bot":true}}}}`,
		testGroupID, testBotID, testBotID))
	handleMyChatMember("tok", testOwnerID, kick)
	cfg = defaultState.group(testGroupID)
	if cfg.enabled() || cfg.Approved || !cfg.Suspended {
		t.Fatalf("kick did not suspend approval: %+v", cfg)
	}
	if cfg.Sessions["0"] != "" || cfg.ArchivedSessions["0"] != sessionID {
		t.Fatalf("kick did not archive binding: %+v", cfg)
	}
	handleMyChatMember("tok", testOwnerID, join)
	cfg = defaultState.group(testGroupID)
	if cfg.enabled() || cfg.Approved || !cfg.Suspended || !cfg.Present {
		t.Fatalf("re-add revived approval: %+v", cfg)
	}
	if cfg.Sessions["0"] != "" {
		t.Fatalf("re-add rebound old session: %+v", cfg)
	}
	if !strings.Contains(cap.text(), "Membership may have changed") {
		t.Fatalf("re-add welcome missing: %q", cap.text())
	}
	// A member prompt before re-enable runs nothing and hears nothing.
	before := cap.text()
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 3, Message: groupMsg(99, "@CeraaBot hi", mentionEntity(0))})
	if cap.text() != before {
		t.Fatalf("member prompt answered before re-enable: %q", cap.text()[len(before):])
	}
	// Owner re-enable opens a fresh session; the old one stays archived.
	q.From.ID = testOwnerID
	handleGroupCallback("tok", testOwnerID, q)
	cfg = defaultState.group(testGroupID)
	if !cfg.enabled() || cfg.Suspended || cfg.Sessions["0"] == "" || cfg.Sessions["0"] == sessionID {
		t.Fatalf("re-enable did not start fresh: %+v", cfg)
	}
	if cfg.ArchivedSessions["0"] != sessionID {
		t.Fatalf("archived session lost on re-enable: %+v", cfg)
	}
}

// A group approved and kicked before suspension existed (approved, not
// present, old binding intact) is suspended on rejoin, not revived.
func TestGroupRejoinSuspendsLegacyApproval(t *testing.T) {
	groupTestState(t)
	cap := beginCapture(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present, g.AnswerAll = true, false, true
		g.Sessions["0"] = "tg-legacy-session"
	})
	join := decodeUpdate(t, fmt.Sprintf(`{"update_id":1,"my_chat_member":{
		"chat":{"id":%d,"type":"supergroup","title":"Builders"},
		"from":{"id":99},
		"old_chat_member":{"status":"left","user":{"id":%d,"is_bot":true}},
		"new_chat_member":{"status":"member","user":{"id":%d,"is_bot":true}}}}`,
		testGroupID, testBotID, testBotID))
	handleMyChatMember("tok", testOwnerID, join)
	cfg := defaultState.group(testGroupID)
	if cfg.enabled() || cfg.Approved || !cfg.Suspended || cfg.AnswerAll {
		t.Fatalf("legacy approval revived: %+v", cfg)
	}
	if cfg.Sessions["0"] != "" || cfg.ArchivedSessions["0"] != "tg-legacy-session" {
		t.Fatalf("legacy binding not archived: %+v", cfg)
	}
	if !strings.Contains(cap.text(), "Membership may have changed") {
		t.Fatalf("re-add welcome missing: %q", cap.text())
	}
}

func TestGroupMigrationRebinds(t *testing.T) {
	groupTestState(t)
	beginCapture(t)
	oldID := int64(-555)
	_ = defaultState.mutateGroup(oldID, "Old", func(g *groupConfig) {
		g.Approved, g.Present = true, true
		g.Sessions["0"] = "tg-session-1"
		g.UsageDay, g.UsageRuns = groupToday(time.Now()), 7
	})
	_ = defaultState.setSession(oldID, "tg-session-1")
	msg := &tgMessage{
		Chat: tgChat{ID: testGroupID, Type: "supergroup", Title: "Old"},
		From: tgUser{ID: testOwnerID}, MigrateFromChatID: oldID,
	}
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 1, Message: msg})
	cfg := defaultState.group(testGroupID)
	if cfg == nil || !cfg.enabled() || cfg.Sessions["0"] != "tg-session-1" || cfg.UsageRuns != 7 {
		t.Fatalf("migrated config = %+v", cfg)
	}
	if defaultState.group(oldID) != nil {
		t.Fatal("old group config survived migration")
	}
	if got := defaultState.sessionID(testGroupID); got != "tg-session-1" {
		t.Fatalf("active session = %q", got)
	}
}

func TestGroupSessionsTopicsAndNew(t *testing.T) {
	groupTestState(t)
	beginCapture(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	main, err := ensureGroupSession(testGroupID, "Builders", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	topic, err := ensureGroupSession(testGroupID, "Builders", 12, "Releases")
	if err != nil {
		t.Fatal(err)
	}
	if main == topic {
		t.Fatal("topic shares the group session")
	}
	store, err := configuredStore()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load(topic)
	if err != nil || sess.Title != "Builders / Releases" {
		t.Fatalf("topic session title = %+v err=%v", sess, err)
	}
	// A member /new is silence: the session is shared, resetting it is
	// the owner's call.
	memberNew := groupMsg(99, "/new@CeraaBot")
	memberNew.IsTopicMessage, memberNew.MessageThreadID = true, 12
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 1, Message: memberNew})
	if cfg := defaultState.group(testGroupID); cfg.Sessions["12"] != topic {
		t.Fatalf("member /new reset the topic session: %+v", cfg.Sessions)
	}
	// /new in the topic replaces only that topic's session.
	msg := groupMsg(testOwnerID, "/new@CeraaBot")
	msg.IsTopicMessage, msg.MessageThreadID = true, 12
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 1, Message: msg})
	cfg := defaultState.group(testGroupID)
	if cfg.Sessions["12"] == topic || cfg.Sessions["0"] != main {
		t.Fatalf("after topic /new: %+v", cfg.Sessions)
	}
}

func TestGroupCapsAndRollover(t *testing.T) {
	groupTestState(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present, g.DailyCap = true, true, 2
	})
	day1 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local)
	for i := 0; i < 2; i++ {
		if ok, _ := admitGroupRun(testGroupID, day1); !ok {
			t.Fatalf("run %d refused under cap", i)
		}
	}
	ok, notify := admitGroupRun(testGroupID, day1)
	if ok || !notify {
		t.Fatalf("cap refusal: ok=%v notify=%v", ok, notify)
	}
	ok, notify = admitGroupRun(testGroupID, day1)
	if ok || notify {
		t.Fatalf("second cap refusal must be silent: ok=%v notify=%v", ok, notify)
	}
	// Rollover: the next day admits again.
	if ok, _ := admitGroupRun(testGroupID, day1.Add(24*time.Hour)); !ok {
		t.Fatal("run refused after day rollover")
	}
	// Raising the cap through the Mini App write reopens today.
	_ = defaultState.mutateGroup(testGroupID, "", func(g *groupConfig) {
		g.UsageDay, g.UsageRuns, g.CapNotifiedDay = groupToday(day1), 2, groupToday(day1)
	})
	cap50 := 50
	if err := applyGroupUpdate(GroupUpdate{ChatID: groupKey(testGroupID), DailyCap: &cap50}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := admitGroupRun(testGroupID, day1); !ok {
		t.Fatal("run refused after cap raise")
	}
	// Default and unlimited resolution.
	if got := (&groupConfig{}).capLimit(); got != defaultGroupDailyCap {
		t.Fatalf("default cap = %d", got)
	}
	if got := (&groupConfig{DailyCap: -1}).capLimit(); got != -1 {
		t.Fatalf("unlimited cap = %d", got)
	}
}

func TestGroupRateLimit(t *testing.T) {
	groupTestState(t)
	now := time.Now()
	for i := 0; i < groupRateLimit; i++ {
		if ok, _ := admitGroupRate(testGroupID, now); !ok {
			t.Fatalf("hit %d refused", i)
		}
	}
	ok, notify := admitGroupRate(testGroupID, now)
	if ok || !notify {
		t.Fatalf("rate refusal: ok=%v notify=%v", ok, notify)
	}
	if ok, notify := admitGroupRate(testGroupID, now); ok || notify {
		t.Fatalf("rate notice repeated: ok=%v notify=%v", ok, notify)
	}
	if ok, _ := admitGroupRate(testGroupID, now.Add(2*groupRateWindow)); !ok {
		t.Fatal("rate window did not slide")
	}
}

func TestGroupCommandClassification(t *testing.T) {
	groupTestState(t)
	cap := beginCapture(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	// Member-safe help answers.
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 1, Message: groupMsg(99, "/help@CeraaBot")})
	if !strings.Contains(cap.text(), "Ceraa in this group") {
		t.Fatalf("member help: %q", cap.text())
	}
	// Owner config works; purge is refused in-group even for the owner.
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 2, Message: groupMsg(testOwnerID, "/group@CeraaBot cap 5")})
	if got := defaultState.group(testGroupID).DailyCap; got != 5 {
		t.Fatalf("cap after owner command = %d", got)
	}
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 3, Message: groupMsg(testOwnerID, "/purge@CeraaBot")})
	if !strings.Contains(cap.text(), "private chat") {
		t.Fatalf("purge refusal missing: %q", cap.text())
	}
	// Answer-all toggle by command.
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 4, Message: groupMsg(testOwnerID, "/group@CeraaBot answerall on")})
	if !defaultState.group(testGroupID).AnswerAll {
		t.Fatal("answerall not set")
	}
}

func TestGroupCallbackAllowlistMatrix(t *testing.T) {
	groupTestState(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	mk := func(from int64, data string) *callbackQuery {
		q := &callbackQuery{ID: "cb", Data: data}
		q.From.ID = from
		q.Message = &tgCallbackMessage{Chat: tgChat{ID: testGroupID, Type: "supergroup", Title: "Builders"}, MessageID: 5}
		return q
	}
	sendsTo := func(cap *capture, chatID int64) []capturedCall {
		var out []capturedCall
		for _, call := range cap.sends() {
			if id, ok := call.Body["chat_id"].(float64); ok && int64(id) == chatID {
				out = append(out, call)
			}
		}
		return out
	}

	// The allowlist itself: group-safe families only, default deny for
	// every private family and for families that do not exist yet.
	for _, data := range []string{"group:enable", "noop", "close", "close_menu", "menu:todos", "todo:0:toggle"} {
		if !groupCallbackSafe(data) {
			t.Errorf("group-safe callback denied: %q", data)
		}
	}
	private := []string{
		"menu:hub", "menu:provider", "menu:status", "menu:session", "menu:model",
		"provider:codex", "provider:custom", "provider:remove_confirm:x",
		"select_provider:x", "select_model:x", "model:1", "model_catalog_search",
		"codex:login", "codex:check:x", "hermes:check:x", "xai:cancel:x",
		"gemini:verified", "onboarding:provider:custom", "onboarding:claim",
		"title_key:set", "title_model:custom", "skill:view", "skill:show:x",
		"schedule:view", "schedule:remove:x", "snapshots:list", "revert:prompt",
		"attach_session:x", "open_session:x", "session_delete:x", "show_messages:5",
		"project:/tmp", "browse:/tmp", "tool:bash", "permission:reset",
		"perm:abc:a", "qans:abc", "qtype:abc", "new_session", "context:clear",
		"compact:now", "worktree:list", "run_command:/hub", "future_family:x", "",
	}
	for _, data := range private {
		if groupCallbackSafe(data) {
			t.Errorf("private callback allowed in group: %q", data)
		}
	}

	// Member taps: silence everywhere, whatever the callback names. In
	// particular a member cannot answer a permission prompt, race a
	// sign-in, or enable the group.
	for _, data := range append([]string{"group:enable", "close", "todo:0:toggle"}, private...) {
		cap := beginCapture(t)
		handleGroupCallback("tok", testOwnerID, mk(99, data))
		if got := cap.sends(); len(got) != 0 {
			t.Fatalf("member tap %q produced sends: %+v", data, got)
		}
	}
	if !defaultState.group(testGroupID).enabled() {
		t.Fatal("member taps changed group state")
	}

	// Owner taps on private families: nothing renders in the group, the
	// redirect lands in the private chat only.
	for _, data := range private {
		cap := beginCapture(t)
		handleGroupCallback("tok", testOwnerID, mk(testOwnerID, data))
		if got := sendsTo(cap, testGroupID); len(got) != 0 {
			t.Fatalf("owner tap %q rendered in group: %+v", data, got)
		}
		dm := sendsTo(cap, testOwnerID)
		if len(dm) != 1 || !strings.Contains(dm[0].Body["text"].(string), "private chat") {
			t.Fatalf("owner tap %q DM redirect = %+v", data, dm)
		}
	}

	// Defense in depth: the private handler itself refuses group taps,
	// so a dispatch path that forgets handleGroupCallback still cannot
	// render the hub into a group, for owner or member.
	for _, from := range []int64{testOwnerID, 99} {
		cap := beginCapture(t)
		handleCallback("tok", mk(from, "menu:hub"))
		if got := sendsTo(cap, testGroupID); len(got) != 0 {
			t.Fatalf("handleCallback group hub from %d rendered: %+v", from, got)
		}
		if strings.Contains(cap.text(), "Ceraa hub") {
			t.Fatalf("handleCallback group hub from %d leaked hub text: %q", from, cap.text())
		}
	}

	// Owner close in a group strips the keyboard without re-rendering
	// the menu root the private close path would replay.
	menuRootByMessage.Store(menuTriggerKey(testGroupID, 5), menuRoot{name: "hub", text: "📋 Ceraa hub"})
	defer menuRootByMessage.Delete(menuTriggerKey(testGroupID, 5))
	cap := beginCapture(t)
	handleGroupCallback("tok", testOwnerID, mk(testOwnerID, "close"))
	if strings.Contains(cap.text(), "Ceraa hub") {
		t.Fatalf("group close re-rendered hub: %q", cap.text())
	}
	if !calledMethod(cap.methods(), "editMessageReplyMarkup") {
		t.Fatalf("group close did not strip keyboard: %v", cap.methods())
	}

	// Owner private-furniture commands redirect to DM, silent in group.
	for _, cmd := range []string{"/hub@CeraaBot", "/model@CeraaBot", "/status@CeraaBot", "/provider@CeraaBot", "/codex-login@CeraaBot"} {
		cap := beginCapture(t)
		handleGroupMessage("tok", testOwnerID, update{UpdateID: 1, Message: groupMsg(testOwnerID, cmd)})
		if got := sendsTo(cap, testGroupID); len(got) != 0 {
			t.Fatalf("owner command %q rendered in group: %+v", cmd, got)
		}
		if dm := sendsTo(cap, testOwnerID); len(dm) != 1 {
			t.Fatalf("owner command %q DM redirect = %+v", cmd, dm)
		}
	}
	// Member reaching for the same commands: silence, no DM either.
	cap = beginCapture(t)
	handleGroupMessage("tok", testOwnerID, update{UpdateID: 2, Message: groupMsg(99, "/hub@CeraaBot")})
	if got := cap.sends(); len(got) != 0 {
		t.Fatalf("member hub command produced sends: %+v", got)
	}

	// A pending paste-back flow armed against the group is cancelled,
	// never completed, and the owner is redirected to DM.
	pendingProvider.Store(testGroupID, providerDraft{ID: "gemini", Stage: "code"})
	defer pendingProvider.Delete(testGroupID)
	cap = beginCapture(t)
	if !handlePendingInput("tok", testGroupID, 7, "pasted-code") {
		t.Fatal("group pending flow not consumed")
	}
	if _, ok := pendingProvider.Load(testGroupID); ok {
		t.Fatal("group pending flow survived")
	}
	if got := sendsTo(cap, testGroupID); len(got) != 0 {
		t.Fatalf("group pending flow rendered in group: %+v", got)
	}
	if dm := sendsTo(cap, testOwnerID); len(dm) != 1 {
		t.Fatalf("group pending flow DM redirect = %+v", dm)
	}
}

func TestGroupPromptDestinationAndKeyboard(t *testing.T) {
	groupTestState(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	chatID, prefix := promptDestination(testGroupID)
	if chatID != testOwnerID || !strings.Contains(prefix, "Builders") {
		t.Fatalf("group prompt destination = %d %q", chatID, prefix)
	}
	if chatID, prefix := promptDestination(testOwnerID); chatID != testOwnerID || prefix != "" {
		t.Fatalf("private prompt destination = %d %q", chatID, prefix)
	}
	if mainKeyboardFor(testGroupID) != nil {
		t.Fatal("group chat carries the reply keyboard")
	}
	if mainKeyboardFor(testOwnerID) != nil {
		t.Fatal("private chat still carries the retired reply keyboard")
	}
}

func TestGroupSendCarriesThreadAndNoKeyboard(t *testing.T) {
	groupTestState(t)
	cap := beginCapture(t)
	noteGroupThread(testGroupID, 12)
	defer groupThreads.Delete(testGroupID)
	send("tok", testGroupID, "hello topic")
	sends := cap.sends()
	if len(sends) != 1 {
		t.Fatalf("sends = %d", len(sends))
	}
	body := sends[0].Body
	if body["message_thread_id"] != float64(12) {
		t.Fatalf("thread id = %v", body["message_thread_id"])
	}
	if _, ok := body["reply_markup"]; ok {
		t.Fatal("group send carries reply markup")
	}
}

func TestFetchBotIdentity(t *testing.T) {
	groupTestState(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getMe") {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":777000,"username":"CeraaBot"}}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()
	id, err := fetchBotIdentity("tok")
	if err != nil || id.ID != testBotID || id.Username != "CeraaBot" {
		t.Fatalf("identity = %+v err=%v", id, err)
	}
}

func TestGroupEnqueueCapturesSessionAndSender(t *testing.T) {
	groupTestState(t)
	beginCapture(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	var gotText, gotKey string
	var gotRun func()
	previous := chatDispatcher
	chatDispatcher = supervisor.New(supervisor.Hooks{
		Start: func(key string, ev supervisor.Event) {
			gotKey, gotText, gotRun = key, ev.Text, ev.Run
		},
	})
	defer func() { chatDispatcher = previous }()

	msg := groupMsg(99, "@CeraaBot summarise", mentionEntity(0))
	if !enqueueGroupPrompt("tok", msg, "summarise", 1) {
		t.Fatal("prompt refused")
	}
	// The launch is a goroutine; wait for the hook.
	deadline := time.Now().Add(2 * time.Second)
	for gotText == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gotText != "[member:Ada#99] summarise" {
		t.Fatalf("queued prompt = %q", gotText)
	}
	if gotKey != sessionKey(testGroupID) || gotRun == nil {
		t.Fatalf("queue key=%q run set=%v", gotKey, gotRun != nil)
	}
	if used := groupUsageToday(defaultState.group(testGroupID), groupToday(time.Now())); used != 1 {
		t.Fatalf("usage = %d", used)
	}
}

func TestGroupStatePersistsAdditively(t *testing.T) {
	groupTestState(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present, g.AnswerAll = true, true, true
		g.Sessions["12"] = "tg-topic"
	})
	reloaded := loadBridgeStateFromFile(defaultState.path)
	cfg := reloaded.group(testGroupID)
	if cfg == nil || !cfg.enabled() || !cfg.AnswerAll || cfg.Sessions["12"] != "tg-topic" {
		t.Fatalf("reloaded group = %+v", cfg)
	}
	entries := groupEntries()
	if len(entries) != 1 || entries[0].ChatID != groupKey(testGroupID) || entries[0].Topics != 1 {
		t.Fatalf("entries = %+v", entries)
	}
}
