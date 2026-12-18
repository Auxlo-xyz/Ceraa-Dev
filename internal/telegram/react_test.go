package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ceraa/harness/tool"
)

func TestReactionTargetsRememberAndLookup(t *testing.T) {
	targets := &reactionTargets{user: map[reactionKey]int64{}, bot: map[reactionKey]int64{}}
	targets.rememberUser(1, 100)
	targets.rememberBot(1, 200)

	if id, ok := targets.lookup(1, tool.ReactionTargetReply); !ok || id != 100 {
		t.Errorf("reply = %d, %v, want 100, true", id, ok)
	}
	if id, ok := targets.lookup(1, tool.ReactionTargetSelf); !ok || id != 200 {
		t.Errorf("self = %d, %v, want 200, true", id, ok)
	}
	if _, ok := targets.lookup(2, tool.ReactionTargetReply); ok {
		t.Error("unknown chat: want miss")
	}
	if _, ok := targets.lookup(1, "bogus"); ok {
		t.Error("unknown target: want miss")
	}
}

func TestTelegramReactorSendsSetMessageReaction(t *testing.T) {
	oldBase := telegramAPIBase
	defer func() { telegramAPIBase = oldBase }()

	var gotPath string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	telegramAPIBase = server.URL + "/bot"

	chatReactionTargets.rememberUser(42, 77)
	reactor := &telegramReactor{token: "tok", chatID: 42}
	out, err := reactor.React(context.Background(), tool.ReactionTargetReply, "👍")
	if err != nil {
		t.Fatalf("React: %v", err)
	}
	if out != "set 👍 on the message" {
		t.Errorf("output = %q", out)
	}
	if !strings.HasSuffix(gotPath, "/bottok/setMessageReaction") {
		t.Errorf("path = %q", gotPath)
	}
	body := string(gotBody)
	for _, want := range []string{`"chat_id":42`, `"message_id":77`, `"emoji":"👍"`, `"type":"emoji"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func TestTelegramReactorReportsTelegramRefusal(t *testing.T) {
	oldBase := telegramAPIBase
	defer func() { telegramAPIBase = oldBase }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: REACTION_INVALID"}`)
	}))
	defer server.Close()
	telegramAPIBase = server.URL + "/bot"

	chatReactionTargets.rememberBot(7, 88)
	reactor := &telegramReactor{token: "tok", chatID: 7}
	if _, err := reactor.React(context.Background(), tool.ReactionTargetSelf, "🔥"); err == nil || !strings.Contains(err.Error(), "REACTION_INVALID") {
		t.Errorf("want refusal error naming REACTION_INVALID, got %v", err)
	}
}

func TestTelegramReactorNeedsTargetAndConfig(t *testing.T) {
	targets := &reactionTargets{user: map[reactionKey]int64{}, bot: map[reactionKey]int64{}}
	if _, ok := targets.lookup(5, tool.ReactionTargetReply); ok {
		t.Fatal("fresh tracker: want miss")
	}

	reactor := &telegramReactor{token: "tok", chatID: 5}
	if _, err := reactor.React(context.Background(), tool.ReactionTargetReply, "👍"); err == nil || !strings.Contains(err.Error(), "nothing to react to yet") {
		t.Errorf("no target: want nothing-to-react error, got %v", err)
	}

	empty := &telegramReactor{}
	if _, err := empty.React(context.Background(), tool.ReactionTargetReply, "👍"); err == nil || !strings.Contains(err.Error(), "no Telegram destination") {
		t.Errorf("no config: want no-destination error, got %v", err)
	}
}

func TestSilentToolsCoverOnlyReactions(t *testing.T) {
	if !silentTools["tg_react"] {
		t.Error("tg_react must be silent")
	}
	if len(silentTools) != 1 {
		t.Errorf("silentTools = %v, want only tg_react", silentTools)
	}
}

func TestReactionNoteQueueBoundsAndDrains(t *testing.T) {
	q := &reactionNoteQueue{notes: map[int64][]reactionNote{}}
	for i := 0; i < maxReactionNotes+3; i++ {
		q.add(1, reactionNote{at: time.Now(), emoji: "👍"})
	}
	if got := len(q.drain(1)); got != maxReactionNotes {
		t.Errorf("drained %d, want %d", got, maxReactionNotes)
	}
	if got := len(q.drain(1)); got != 0 {
		t.Errorf("second drain returned %d, want 0", got)
	}

	// Notes past the TTL never drain.
	stale := time.Now().Add(-2 * reactionNoteTTL)
	q.add(2, reactionNote{at: stale, emoji: "🔥"})
	q.add(2, reactionNote{at: time.Now(), emoji: "🔥"})
	notes := q.drain(2)
	if len(notes) != 1 {
		t.Errorf("drained %d, want 1", len(notes))
	}
}

func TestRecordIncomingReaction(t *testing.T) {
	oldQueue := pendingReactionNotes
	pendingReactionNotes = &reactionNoteQueue{notes: map[int64][]reactionNote{}}
	defer func() { pendingReactionNotes = oldQueue }()

	chatReactionTargets.rememberBot(9, 500)

	recordIncomingReaction(incomingReaction{chatID: 9, messageID: 500, newEmoji: "🔥"})
	notes := pendingReactionNotes.drain(9)
	if len(notes) != 1 || notes[0].emoji != "🔥" || notes[0].removed {
		t.Fatalf("add: got %+v", notes)
	}
	if notes[0].target != "your last message" {
		t.Errorf("target = %q, want your last message", notes[0].target)
	}

	recordIncomingReaction(incomingReaction{chatID: 9, messageID: 500, oldEmoji: "👍"})
	notes = pendingReactionNotes.drain(9)
	if len(notes) != 1 || !notes[0].removed || notes[0].emoji != "👍" {
		t.Fatalf("remove: got %+v", notes)
	}

	// A custom-emoji change carries no plain emoji and says nothing.
	recordIncomingReaction(incomingReaction{chatID: 9, messageID: 500})
	if got := len(pendingReactionNotes.drain(9)); got != 0 {
		t.Errorf("custom emoji: drained %d, want 0", got)
	}

	recordIncomingReaction(incomingReaction{chatID: 9, messageID: 501, newEmoji: "🤔"})
	notes = pendingReactionNotes.drain(9)
	if len(notes) != 1 || notes[0].target != "one of your messages" {
		t.Fatalf("other message: got %+v", notes)
	}
}

func TestWithReactionNotes(t *testing.T) {
	oldQueue := pendingReactionNotes
	pendingReactionNotes = &reactionNoteQueue{notes: map[int64][]reactionNote{}}
	defer func() { pendingReactionNotes = oldQueue }()

	if got := withReactionNotes(3, "do the thing"); got != "do the thing" {
		t.Errorf("empty queue: %q", got)
	}

	chatReactionTargets.rememberBot(3, 7)
	pendingReactionNotes.add(3, reactionNote{at: time.Now(), emoji: "👍", target: "your last message"})
	pendingReactionNotes.add(3, reactionNote{at: time.Now(), emoji: "👍", target: "your last message"})
	pendingReactionNotes.add(3, reactionNote{at: time.Now(), emoji: "🔥", target: "your last message", removed: true})

	got := withReactionNotes(3, "do the thing")
	want := "do the thing\n\n[reaction note]\nThe user reacted 👍 to your last message.\nThe user removed their 🔥 reaction."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := withReactionNotes(3, "again"); got != "again" {
		t.Errorf("notes not drained: %q", got)
	}
}

func TestUpdateDecodesMessageReaction(t *testing.T) {
	raw := []byte(`{"update_id":9,"message_reaction":{"chat":{"id":42},"from":{"id":42},"message_id":77,` +
		`"old_reaction":[{"type":"emoji","emoji":"👍"}],` +
		`"new_reaction":[{"type":"custom_emoji","custom_emoji_id":"x"},{"type":"emoji","emoji":"🔥"}]}}`)
	var u update
	if err := json.Unmarshal(raw, &u); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if u.MessageReaction == nil || u.MessageReaction.Chat.ID != 42 || u.MessageReaction.MessageID != 77 {
		t.Fatalf("decoded %+v", u.MessageReaction)
	}
	if got := firstEmojiType(u.MessageReaction.OldReaction); got != "👍" {
		t.Errorf("old = %q, want 👍", got)
	}
	if got := firstEmojiType(u.MessageReaction.NewReaction); got != "🔥" {
		t.Errorf("new = %q, want 🔥 (custom emoji skipped)", got)
	}
}
