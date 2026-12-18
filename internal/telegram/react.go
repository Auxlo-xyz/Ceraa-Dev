package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"ceraa/harness/tool"
)

// reactionTargets remembers the two message ids a tg_react call can aim at:
// the newest message the user sent in a chat and the newest answer the bot
// published there. The ids are runtime state, never a tool argument: the tool
// names a target, the transport resolves it.
// reactionKey binds a target to its chat and topic: a run in one topic
// must not react to a message in another.
type reactionKey struct {
	chatID   int64
	threadID int
}

type reactionTargets struct {
	mu   sync.Mutex
	user map[reactionKey]int64
	bot  map[reactionKey]int64
}

var chatReactionTargets = &reactionTargets{user: map[reactionKey]int64{}, bot: map[reactionKey]int64{}}

func (t *reactionTargets) rememberUser(chatID, messageID int64) {
	t.rememberUserThread(chatID, 0, messageID)
}

func (t *reactionTargets) rememberUserThread(chatID int64, threadID int, messageID int64) {
	t.mu.Lock()
	t.user[reactionKey{chatID, threadID}] = messageID
	t.mu.Unlock()
}

func (t *reactionTargets) rememberBot(chatID, messageID int64) {
	t.rememberBotThread(chatID, 0, messageID)
}

func (t *reactionTargets) rememberBotThread(chatID int64, threadID int, messageID int64) {
	t.mu.Lock()
	t.bot[reactionKey{chatID, threadID}] = messageID
	t.mu.Unlock()
}

// lookup resolves a tool.ReactionTarget for one chat. reply is the newest user
// message, self the newest published answer; a missing entry means the run
// started from something the tracker never saw, and the caller reports that
// rather than reacting to a guess.
func (t *reactionTargets) lookup(chatID int64, target string) (int64, bool) {
	return t.lookupThread(chatID, 0, target)
}

func (t *reactionTargets) lookupThread(chatID int64, threadID int, target string) (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := reactionKey{chatID, threadID}
	switch target {
	case tool.ReactionTargetReply:
		id, ok := t.user[key]
		return id, ok && id > 0
	case tool.ReactionTargetSelf:
		id, ok := t.bot[key]
		return id, ok && id > 0
	}
	return 0, false
}

// telegramReactor sets reactions on behalf of the tg_react tool.
//
// The token and the chat id live here, on the bridge side, and are never
// passed through a tool argument.
type telegramReactor struct {
	token    string
	chatID   int64
	threadID int
}

func newTelegramReactor(token string, chatID int64) tool.Reactor {
	return newTelegramReactorThread(token, chatID, 0)
}

func newTelegramReactorThread(token string, chatID int64, threadID int) tool.Reactor {
	return &telegramReactor{token: token, chatID: chatID, threadID: threadID}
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
	messageID, ok := chatReactionTargets.lookupThread(s.chatID, s.threadID, target)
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

// incomingReaction is one reaction update the poll loop decoded, stripped to
// what a note needs. newEmoji is empty when the user took their reaction off,
// and oldEmoji is what it was.
type incomingReaction struct {
	chatID    int64
	messageID int64
	oldEmoji  string
	newEmoji  string
}

// firstEmojiType picks the emoji out of a Telegram reaction list, ignoring
// custom-emoji reactions which carry no plain emoji.
func firstEmojiType(reactions []struct {
	Type  string `json:"type"`
	Emoji string `json:"emoji"`
}) string {
	for _, r := range reactions {
		if r.Type == "emoji" && r.Emoji != "" {
			return r.Emoji
		}
	}
	return ""
}

// reactionNote is one reaction the user made that the next run should see.
type reactionNote struct {
	at      time.Time
	emoji   string
	removed bool
	target  string
}

// maxReactionNotes bounds the notes kept per chat. Reactions arriving with no
// following prompt are abandoned like uploads, and an unbounded queue would
// let a burst of taps pile up.
const maxReactionNotes = 8

// reactionNoteTTL retires a note no prompt ever claimed.
const reactionNoteTTL = 24 * time.Hour

// reactionNoteQueue keeps pending reaction notes per chat.
type reactionNoteQueue struct {
	mu    sync.Mutex
	notes map[int64][]reactionNote
}

var pendingReactionNotes = &reactionNoteQueue{notes: map[int64][]reactionNote{}}

func (q *reactionNoteQueue) add(chatID int64, note reactionNote) {
	q.mu.Lock()
	defer q.mu.Unlock()
	list := q.notes[chatID]
	for len(list) > 0 && time.Since(list[0].at) > reactionNoteTTL {
		list = list[1:]
	}
	list = append(list, note)
	if len(list) > maxReactionNotes {
		list = list[len(list)-maxReactionNotes:]
	}
	q.notes[chatID] = list
}

// drain returns the chat's pending notes and clears it, dropping anything the
// TTL already retired.
func (q *reactionNoteQueue) drain(chatID int64) []reactionNote {
	q.mu.Lock()
	defer q.mu.Unlock()
	list := q.notes[chatID]
	delete(q.notes, chatID)
	kept := list[:0]
	for _, note := range list {
		if time.Since(note.at) <= reactionNoteTTL {
			kept = append(kept, note)
		}
	}
	return kept
}

// recordIncomingReaction turns one reaction update into a note for the next
// run. It starts nothing and sends nothing: the reaction is a signal to the
// model's context, never a conversation turn.
func recordIncomingReaction(inr incomingReaction) {
	note := reactionNote{at: time.Now(), target: reactionTargetPhrase(inr)}
	if inr.newEmoji == "" {
		if inr.oldEmoji == "" {
			// A custom-emoji reaction in, a custom-emoji reaction out: no
			// plain emoji to name, so nothing to say.
			return
		}
		note.emoji = inr.oldEmoji
		note.removed = true
	} else {
		note.emoji = inr.newEmoji
	}
	pendingReactionNotes.add(inr.chatID, note)
}

// reactionTargetPhrase says which message the reaction landed on. The bot's
// newest published answer is the one the user is usually reacting to; any
// other target stays vague rather than quoting an id at the model.
func reactionTargetPhrase(inr incomingReaction) string {
	if botID, ok := chatReactionTargets.lookup(inr.chatID, tool.ReactionTargetSelf); ok && botID == inr.messageID {
		return "your last message"
	}
	return "one of your messages"
}

// withReactionNotes appends the reactions the user made since the last run to
// the prompt. The block rides inside the user message content, the way the
// upload context and the related-memory block do, so the persisted replay
// stays byte-identical and the provider cache prefix survives it.
func withReactionNotes(chatID int64, prompt string) string {
	notes := pendingReactionNotes.drain(chatID)
	if len(notes) == 0 {
		return prompt
	}
	lines := make([]string, 0, len(notes))
	var last string
	for _, note := range notes {
		text := fmt.Sprintf("The user reacted %s to %s.", note.emoji, note.target)
		if note.removed {
			text = fmt.Sprintf("The user removed their %s reaction.", note.emoji)
		}
		if text == last {
			continue // a burst of identical taps reads as one
		}
		last = text
		lines = append(lines, text)
	}
	if len(lines) == 0 {
		return prompt
	}
	return prompt + "\n\n[reaction note]\n" + strings.Join(lines, "\n")
}
