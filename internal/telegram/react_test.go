package telegram

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ceraa/harness/tool"
)

func TestReactionTargetsRememberAndLookup(t *testing.T) {
	targets := &reactionTargets{user: map[int64]int64{}, bot: map[int64]int64{}}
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
	targets := &reactionTargets{user: map[int64]int64{}, bot: map[int64]int64{}}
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
