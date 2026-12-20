package telegram

import (
	"strconv"
	"strings"

	"ceraa/internal/config"
	"ceraa/internal/memrie"
	"ceraa/internal/provision"
)

// Media capture on arrival. Every file Telegram hands over is
// downloaded to the files directory already; capture additionally
// remembers it in the Memrie engine as a descriptor claim, so a
// later "send me that photo again" can find and reattach the
// original instead of the model describing it from memory.
//
// The descriptor is built from what arrival already knows: the
// caption and the sender's filename. Transcription and OCR are
// not available on this surface today, and no extra model runs
// for capture; when the session model describes the file in its
// turn, that description reaches memory through the ordinary
// harvest, and a re-arrival of the same bytes merges it into the
// descriptor. Capture is background work under the engine mode
// flag (off captures nothing, shadow and memrie write the engine
// database) and never blocks or fails the turn.

// mediaCaptureFn is the seam tests replace to observe captures
// without a sidecar.
var mediaCaptureFn = memrie.CaptureMedia

// incomingMedia is one downloaded file as its arrival path knows
// it. Kind is the upload word: photo, document, voice, audio,
// video, or animation.
type incomingMedia struct {
	chatID     int64
	userID     int64
	threadID   int
	kind       string
	path       string
	fileID     string
	caption    string
	filename   string
	albumID    string
	mimeType   string
	width      int64
	height     int64
	durationMs int64
}

// captureIncomingMedia stamps scope, author, and session onto an
// arriving file and hands it to the engine client. Scope follows
// the chat, never the sender: a file the owner sends into a group
// is group memory, because its recall would land in front of
// every member, and a member's file never becomes owner memory.
func captureIncomingMedia(media incomingMedia) {
	if media.path == "" && media.fileID == "" {
		return
	}
	session := ""
	if media.chatID < 0 {
		if cfg := defaultState.group(media.chatID); cfg != nil {
			session = cfg.Sessions[topicKey(media.threadID)]
		}
	} else {
		session = currentSessionID(media.chatID)
	}
	capture := memrie.MediaCapture{
		MediaKind:  media.kind,
		Caption:    strings.TrimSpace(media.caption),
		Filename:   strings.TrimSpace(media.filename),
		MimeType:   media.mimeType,
		Path:       media.path,
		FileID:     media.fileID,
		AlbumID:    media.albumID,
		Scope:      config.PrivacyScopeForChatID(media.chatID),
		AuthorID:   strconv.FormatInt(media.userID, 10),
		Session:    session,
		Source:     "telegram",
		Width:      media.width,
		Height:     media.height,
		DurationMs: media.durationMs,
	}
	if bin := provision.MemriePath(); bin != "" {
		mediaCaptureFn(bin, capture)
		return
	}
	if memrie.ModeFromEnv() == memrie.ModeOff {
		return
	}
	// The sidecar has not resolved yet (early boot, or the first
	// file of the process). Resolve it in the background so the
	// arrival path never waits on provisioning; an unresolved
	// binary degrades inside CaptureMedia.
	go func() {
		bin, _ := provision.EnsureMemrie()
		mediaCaptureFn(bin, capture)
	}()
}
