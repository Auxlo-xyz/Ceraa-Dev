package telegram

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"ceraa/internal/logger"
	"ceraa/internal/paths"
)

// The self-update helper swaps the binary out from under the running bot and
// restarts it. The swap's outcome crosses the restart in this receipt file:
// the new image reads it at boot and reports to the owner's chat, so nobody
// has to message the bot to learn whether the update took. Same shape as the
// restart notice: a file, not the environment, because environment writes and
// reads race across a boot.
//
// Chat resolution: the helper may not know who the owner is, so an empty
// ChatID falls back to the bot's own allowed-user resolution at boot.

var selfupdateNoticeFile string

func selfupdateNoticePath() string {
	if selfupdateNoticeFile != "" {
		return selfupdateNoticeFile
	}
	return filepath.Join(paths.DataDir(), "selfupdate-notice.json")
}

type selfupdateNotice struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	OK     bool      `json:"ok"`
	ChatID int64     `json:"chat_id,omitempty"`
	At     time.Time `json:"at,omitempty"`
}

// sendSelfupdateNotice consumes the pending update receipt, if any, and tells
// the chat. Consumed even when garbage: a receipt that survives would greet
// again on every later boot. Best effort: an update that cannot reach
// Telegram is still an update, and must not fail the boot.
func sendSelfupdateNotice(token string, fallbackChat int64) {
	raw, err := os.ReadFile(selfupdateNoticePath())
	if err != nil {
		return
	}
	_ = os.Remove(selfupdateNoticePath())
	var n selfupdateNotice
	if json.Unmarshal(raw, &n) != nil {
		return
	}
	if n.To == "" {
		return
	}
	text := selfupdateNoticeText(n)
	chat := n.ChatID
	if chat == 0 {
		chat = fallbackChat
	}
	if chat == 0 {
		logger.Warn("selfupdate notice: no chat to report to, dropped")
		return
	}
	send(token, chat, text)
}

// selfupdateNoticeText is the report the receipt turns into, split from the
// send so tests can pin the wording without touching Telegram.
func selfupdateNoticeText(n selfupdateNotice) string {
	if n.OK {
		return fmt.Sprintf("Updated to %s (from %s). Your chats are all still here.", n.To, n.From)
	}
	return fmt.Sprintf("The update to %s did not work, so I am still on %s. Nothing else changed.", n.To, n.From)
}
