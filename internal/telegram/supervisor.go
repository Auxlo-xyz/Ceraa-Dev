package telegram

import (
	"context"
	"strconv"
	"sync"

	"ceraa/harness/inbox"
	"ceraa/harness/supervisor"
)

// chatTokens remembers the send credential of each chat's last run, so a
// dispatched event can still render there after the run that queued it ended.
var chatTokens sync.Map

func sessionKey(chatID int64) string { return strconv.FormatInt(chatID, 10) }

// chatDispatcher is built in init because its hooks point at handlePrompt,
// and handlePrompt reaches back into the dispatcher through requeue. A var
// initializer would be an initialization cycle; init is not.
var chatDispatcher *supervisor.Supervisor

func init() {
	chatDispatcher = supervisor.New(supervisor.Hooks{
		Start: func(key string, ev supervisor.Event) {
			if ev.Run != nil {
				ev.Run()
				return
			}
			chatID, err := strconv.ParseInt(key, 10, 64)
			if err != nil {
				return
			}
			token, _ := chatTokens.Load(key)
			text, _ := token.(string)
			handlePrompt(text, chatID, ev.Text, ev.UpdateID)
		},
		Steer: func(key, text string) bool {
			chatID, err := strconv.ParseInt(key, 10, 64)
			if err != nil {
				return false
			}
			return steerPrompt(chatID, text)
		},
	})
}

// chatRuns keeps the call sites in chat terms while the dispatcher works in
// session keys. It is the only Telegram-specific glue left.
type chatRuns struct{}

var sessionRuns chatRuns

func (chatRuns) enqueue(token string, chatID int64, prompt string, updateID int) {
	chatTokens.Store(sessionKey(chatID), token)
	chatDispatcher.Enqueue(sessionKey(chatID), prompt, updateID)
}

func (chatRuns) requeue(chatID int64, prompt string) {
	chatDispatcher.Requeue(sessionKey(chatID), prompt)
}

func (chatRuns) submitTaskResult(chatID int64, report inbox.TaskReport) {
	chatDispatcher.SubmitTaskResult(sessionKey(chatID), report)
}

func (chatRuns) finish(token string, chatID int64) {
	chatTokens.Store(sessionKey(chatID), token)
	chatDispatcher.Finish(sessionKey(chatID))
}

func (chatRuns) clear(chatID int64) { chatDispatcher.Clear(sessionKey(chatID)) }

func (chatRuns) queued() int { return chatDispatcher.Queued() }

func (chatRuns) inbox(chatID int64) *inbox.Inbox {
	return chatDispatcher.Inbox(sessionKey(chatID))
}

func (chatRuns) workContext(chatID int64) context.Context {
	return chatDispatcher.WorkContext(sessionKey(chatID))
}

func (chatRuns) cancelWork(chatID int64) { chatDispatcher.CancelWork(sessionKey(chatID)) }
