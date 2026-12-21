package telegram

import (
	"encoding/json"
	"io"
	"strconv"

	"ceraa/internal/logger"
)

// The Telegram Bot API has no endpoint for flushing what a client has cached
// about a chat's reply keyboard. There is nothing to invalidate server-side, and
// no sequence of API calls that reaches into a phone and clears its UI state.
//
// What does work is sending ReplyKeyboardRemove on a message that stays
// in the transcript. Deleting that carrier immediately lets the client
// fall back to the previous keyboard, which is exactly how the retired
// Mode/Status/Hub/Reasoning keyboard survived its first migration.

// removeKeyboardMarkup is ReplyKeyboardRemove, which takes the keyboard down.
func removeKeyboardMarkup() map[string]any {
	return map[string]any{"remove_keyboard": true}
}

// sendKeyboardRemoval takes the reply keyboard down for a chat.
func sendKeyboardRemoval(token string, chatID int64) int {
	body, err := json.Marshal(map[string]any{
		"chat_id":      chatID,
		"text":         "Keyboard removed. Configuration lives in the Mini App; /hub still works here.",
		"reply_markup": removeKeyboardMarkup(),
	})
	if err != nil {
		return 0
	}
	resp, err := doTelegramPost(api("sendMessage", token), body)
	if err != nil || resp == nil {
		if err != nil {
			logger.Warn("keyboard removal send failed: " + err.Error())
		}
		return 0
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("keyboard removal returned HTTP " + strconv.Itoa(resp.StatusCode))
		return 0
	}
	var sent struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageID int `json:"message_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil || !sent.OK || sent.Result.MessageID == 0 {
		return 0
	}
	// The carrier stays in the transcript on purpose. Deleting it at once
	// was the v1 bug: the client never settled on the removal and the
	// previous keyboard came back, with the one-time marker already spent.
	return sent.Result.MessageID
}

// handleKeyboard takes the retired reply keyboard down on demand. The
// persistent keyboard is gone; /keyboard remains for a chat where an old
// client still shows it after the one-time migration.
func handleKeyboard(token string, chatID int64) {
	if sendKeyboardRemoval(token, chatID) != 0 {
		defaultState.markKeyboardRemoval(chatID)
	}
}
