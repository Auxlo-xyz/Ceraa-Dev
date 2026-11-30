package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"ceraa/harness/tool"
)

// reactionTargets remembers the two message ids a tg_react call can aim at:
// the newest message the user sent in a chat and the newest answer the bot
// published there. The ids are runtime state, never a tool argument: the tool
// names a target, the transport resolves it.
type reactionTargets struct {
	mu   sync.Mutex
	user map[int64]int64
	bot  map[int64]int64
}

var chatReactionTargets = &reactionTargets{user: map[int64]int64{}, bot: map[int64]int64{}}

func (t *reactionTargets) rememberUser(chatID, messageID int64) {
	t.mu.Lock()
	t.user[chatID] = messageID
	t.mu.Unlock()
}

func (t *reactionTargets) rememberBot(chatID, messageID int64) {
	t.mu.Lock()
	t.bot[chatID] = messageID
	t.mu.Unlock()
}

// lookup resolves a tool.ReactionTarget for one chat. reply is the newest user
// message, self the newest published answer; a missing entry means the run
// started from something the tracker never saw, and the caller reports that
// rather than reacting to a guess.
func (t *reactionTargets) lookup(chatID int64, target string) (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch target {
	case tool.ReactionTargetReply:
		id, ok := t.user[chatID]
		return id, ok && id > 0
	case tool.ReactionTargetSelf:
		id, ok := t.bot[chatID]
		return id, ok && id > 0
	}
	return 0, false
}

// telegramReactor sets reactions on behalf of the tg_react tool.
//
// The token and the chat id live here, on the bridge side, and are never
// passed through a tool argument.
type telegramReactor struct {
	token  string
	chatID int64
}

func newTelegramReactor(token string, chatID int64) tool.Reactor {
	return &telegramReactor{token: token, chatID: chatID}
}

// setMessageReactionBody is the payload setMessageReaction takes. Bots set one
// reaction per message; the is_big flag is left unset.
type setMessageReactionBody struct {
	ChatID    int64           `json:"chat_id"`
	MessageID int64           `json:"message_id"`
	Reaction  []reactionEmoji `json:"reaction"`
}

type reactionEmoji struct {
	Type  string `json:"type"`
	Emoji string `json:"emoji"`
}

func (s *telegramReactor) React(ctx context.Context, target, emoji string) (string, error) {
	if s.token == "" || s.chatID == 0 {
		return "", fmt.Errorf("no Telegram destination is configured")
	}
	messageID, ok := chatReactionTargets.lookup(s.chatID, target)
	if !ok {
		return "", fmt.Errorf("nothing to react to yet")
	}
	body, err := json.Marshal(setMessageReactionBody{
		ChatID:    s.chatID,
		MessageID: messageID,
		Reaction:  []reactionEmoji{{Type: "emoji", Emoji: emoji}},
	})
	if err != nil {
		return "", fmt.Errorf("setMessageReaction: %w", err)
	}
	url := api("setMessageReaction", s.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("setMessageReaction: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := telegramClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("setMessageReaction: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		OK          bool   `json:"ok"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("setMessageReaction: %w", err)
	}
	if !out.OK {
		return "", fmt.Errorf("setMessageReaction: telegram refused (%s)", out.Description)
	}
	return fmt.Sprintf("set %s on the message", emoji), nil
}

// reactContextTimeout bounds one reaction call. The tool inherits the harness
// run context, so a cancelled run cancels the HTTP request with it; the
// timeout only guards a hanging connection.
const reactContextTimeout = 10 * time.Second
