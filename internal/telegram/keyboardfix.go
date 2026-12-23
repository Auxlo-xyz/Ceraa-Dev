package telegram

import (
	"strconv"
	"strings"

	"ceraa/internal/logger"
)

// The retired reply keyboard is purged silently: ReplyKeyboardRemove rides
// existing plain private sends at the send choke point. No dedicated
// carrier message is ever sent for it, so nothing pops up in the chat
// just to take the keyboard down.
//
// That alone missed the normal clean private run, which is rich-only:
// tool lines and the answer are created through the rich endpoint, whose
// payload deliberately carries no reply_markup (adding it broke its
// rendering), thoughts only open in Dev Mode, and a plain send happens
// only on rich failure or a command reply. So the purge never landed and
// the keyboard survived every clean run.
//
// The fix keeps the silence and closes the hole: per private chat, a
// persisted purge version records whether Telegram has accepted a
// ReplyKeyboardRemove yet. Until it has, the first message a run creates
// is created as a plain send carrying the removal with the same text,
// then immediately rich-edited in place to the intended rich form, and
// the version is marked only after Telegram accepts the plain send. No
// extra message is created, the rich payload stays clean, and every
// later run creates rich directly. Any accepted plain private send
// (thought, command reply, fallback) also marks the version, so a chat
// that already received the purge that way never plain-creates at all.
// Groups are untouched and inline markup is never displaced.
//
// If the rich edit after the plain create is refused (the live API
// rejects rich edits today), the plain message stays as the fallback
// carrying the same text and the purge still counts: the removal rode
// the accepted plain send, not the edit.

// silentKeyboardPurgeVersion is the current purge generation. Bump it
// only if a future keyboard ever has to be taken down again, so chats
// that received this purge receive the next one too.
const silentKeyboardPurgeVersion = 1

// removeKeyboardMarkup is ReplyKeyboardRemove, which takes the keyboard down.
func removeKeyboardMarkup() map[string]any {
	return map[string]any{"remove_keyboard": true}
}

// keyboardPurgeVersionFor reports the purge version already delivered to
// a chat, 0 when none has.
func (s *bridgeState) keyboardPurgeVersionFor(chatID int64) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.KeyboardPurgeVersions[strconv.FormatInt(chatID, 10)]
}

// claimKeyboardPurge reserves the one plain-create for a private chat
// that has not received the current purge version yet. The claim is
// held across the send, so two runs in one chat cannot both
// plain-create: the second sees the claim and creates rich directly.
// The returned token identifies the claim, so only its owner releases
// it. A chat already purged, a group, and a chat with a claim in flight
// all report no claim.
func (s *bridgeState) claimKeyboardPurge(chatID int64) (int64, bool) {
	if chatID <= 0 {
		return 0, false
	}
	s.keyboardPurgeMu.Lock()
	defer s.keyboardPurgeMu.Unlock()
	if _, claimed := s.keyboardPurgeClaims[chatID]; claimed {
		return 0, false
	}
	if s.keyboardPurgeVersionFor(chatID) >= silentKeyboardPurgeVersion {
		return 0, false
	}
	if s.keyboardPurgeClaims == nil {
		s.keyboardPurgeClaims = make(map[int64]int64)
	}
	s.keyboardPurgeSeq++
	s.keyboardPurgeClaims[chatID] = s.keyboardPurgeSeq
	return s.keyboardPurgeSeq, true
}

// releaseKeyboardPurgeClaim drops a claim without marking the purge
// delivered, so the next message created in the chat retries it. Only
// the claim's owner can release it.
func (s *bridgeState) releaseKeyboardPurgeClaim(chatID, token int64) {
	s.keyboardPurgeMu.Lock()
	defer s.keyboardPurgeMu.Unlock()
	if s.keyboardPurgeClaims[chatID] == token {
		delete(s.keyboardPurgeClaims, chatID)
	}
}

// markKeyboardPurgeDelivered records that Telegram accepted a
// ReplyKeyboardRemove for a chat and persists it, releasing the claim
// token when one is given. Marking an already-marked chat only releases
// the claim: the plain-create path is marked by the send choke point
// first, and persisting twice would be a wasted write.
func (s *bridgeState) markKeyboardPurgeDelivered(chatID, token int64) {
	if chatID <= 0 {
		return
	}
	s.keyboardPurgeMu.Lock()
	already := s.keyboardPurgeVersionFor(chatID) >= silentKeyboardPurgeVersion
	if !already {
		s.mu.Lock()
		if s.KeyboardPurgeVersions == nil {
			s.KeyboardPurgeVersions = make(map[string]int)
		}
		s.KeyboardPurgeVersions[strconv.FormatInt(chatID, 10)] = silentKeyboardPurgeVersion
		s.mu.Unlock()
	}
	if token != 0 && s.keyboardPurgeClaims[chatID] == token {
		delete(s.keyboardPurgeClaims, chatID)
	}
	s.keyboardPurgeMu.Unlock()
	if already {
		return
	}
	// Persisted outside the locks: save takes the state read lock, and
	// the in-memory version already blocks further claims while the
	// write is in flight. A failed write leaves the in-memory mark in
	// place for this process and retries after a restart, which costs
	// one more plain-created first message, never a lost purge.
	if err := s.save(); err != nil {
		logger.Warn("Telegram keyboard purge version not persisted: " + err.Error())
	}
}

// notePlainPrivateSend marks the purge delivered for any accepted plain
// private send carrying ReplyKeyboardRemove. It deliberately does not
// touch an in-flight claim: a plain-create already under way still
// completes and releases its own claim, and new claims are blocked by
// the version it just recorded.
func (s *bridgeState) notePlainPrivateSend(chatID int64) {
	s.markKeyboardPurgeDelivered(chatID, 0)
}

// createRichMessage creates one rich message for a run, delivering the
// silent keyboard purge on the first creation in a private chat that
// has not received it yet.
//
// The plain create carries the same text the rich message would, so
// nothing extra pops up and the transcript holds exactly the messages
// the run intended. It is only attempted when the text fits one plain
// sendMessage: chunking it would create extra visible messages, and
// truncating it would lose text the rich edit may refuse to restore.
// An oversize first message is created rich as before and the purge
// stays pending for the next fitting message or run.
func (r *runRenderer) createRichMessage(markdown string) (int, error) {
	// Heal before the plain create too: if the rich edit after it is
	// refused, the plain message that stands already carries separated
	// table rows. Healing is idempotent, so the rich path re-healing the
	// same text changes nothing.
	markdown = fixTables(markdown)
	if r.chatID > 0 && strings.TrimSpace(markdown) != "" && utf16Units(markdown) <= 4096 {
		if token, claimed := defaultState.claimKeyboardPurge(r.chatID); claimed {
			messageID, err := sendMessagePayloadThread(r.token, r.chatID, r.threadID, markdown, "Markdown", nil)
			if err != nil && isTelegramParseError(err) {
				messageID, err = sendMessagePayloadThread(r.token, r.chatID, r.threadID, markdown, "", nil)
			}
			if err == nil && messageID != 0 {
				// The send choke point already marked the version on
				// acceptance; this releases the claim. Marking only
				// after acceptance is what keeps a refused send from
				// spending the purge.
				defaultState.markKeyboardPurgeDelivered(r.chatID, token)
				if editErr := r.editRichOrUnavailable(messageID, markdown); editErr != nil {
					logger.Warn("Telegram keyboard purge rich edit refused, plain message stands: " + editErr.Error())
				}
				return messageID, nil
			}
			// The plain create was refused, so nothing was delivered
			// and the purge is not spent. Release the claim and fall
			// through to the rich create, so the run still gets its
			// message and the next creation retries the purge.
			defaultState.releaseKeyboardPurgeClaim(r.chatID, token)
		}
	}
	return sendRichMessageThread(r.token, r.chatID, r.threadID, markdown)
}
