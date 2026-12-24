package telegram

// album.go: photo-album collection, moved verbatim from bot.go (audit
// item 18). Albums arrive as one update per photo; this block collects
// them under one key and flushes them as a single turn.

import (
	"ceraa/internal/logger"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// photoAlbum collects one Telegram album (media_group_id): albums arrive as
// one update per photo, and each used to become its own turn. The timer armed
// on the first item is what flushes the last album of a batch, since nothing
// else follows it.
//
// The collection key is chat, sender, topic, and media group: a
// media_group_id is only unique inside one chat, so keying on it alone let
// one chat's (or one member's, or one topic's) photos join another's album
// and run under its session and sender label.
type photoAlbum struct {
	chatID   int64
	key      uploadKey
	groupID  string
	caption  string
	updateID int
	fileIDs  []string
	// dims parallels fileIDs: the largest size Telegram reported
	// for each photo, carried for media capture.
	dims [][2]int64
	// reservations parallels fileIDs in a group: quota was reserved as
	// each photo arrived, before any download, and flush settles or
	// releases each one. Nil entries are private-chat photos.
	reservations []*mediaReservation
	// submit, when set, replaces the private enqueue: a group album runs
	// against the group or topic session with the sender named, which the
	// plain chat enqueue cannot express. ok reports whether at least one
	// photo downloaded, so a refused album can release its run admission
	// instead of queueing a run with no images.
	submit func(caption string, ok bool)
}

const (
	maxAlbumPhotos   = 10
	albumFlushWindow = 900 * time.Millisecond
)

var (
	albumMu     sync.Mutex
	albumGroups = map[string]*photoAlbum{}
)

// albumExists reports whether an album is already collecting, so a group
// album admits its run once, on the first photo, not once per photo.
func albumExists(key uploadKey, groupID string) bool {
	albumMu.Lock()
	defer albumMu.Unlock()
	_, ok := albumGroups[albumKey(key, groupID)]
	return ok
}

func albumKey(key uploadKey, groupID string) string {
	return fmt.Sprintf("%d:%d:%d:%s", key.chatID, key.userID, key.threadID, groupID)
}

// queueAlbumPhoto adds one photo of an album, arming the flush on its first.
func queueAlbumPhoto(token, groupID string, chatID, userID int64, updateID int, fileID string, size int64, caption string) {
	queueAlbumPhotoSubmit(token, groupID, uploadKey{chatID: chatID, userID: userID}, updateID, fileID, size, caption, nil, nil)
}

// queueAlbumPhotoDims is queueAlbumPhotoSubmit with the photo
// dimensions Telegram reported, for media capture.
func queueAlbumPhotoDims(token, groupID string, key uploadKey, updateID int, fileID string, size, width, height int64, caption string, reservation *mediaReservation, submit func(string, bool)) {
	queueAlbumPhotoSubmitDims(token, groupID, key, updateID, fileID, size, width, height, caption, reservation, submit)
}

// queueAlbumPhotoSubmit queues one album photo. reservation, when set, is
// the group media quota already charged for this photo; a photo past the
// album cap releases it rather than holding quota for a file that will
// never download.
func queueAlbumPhotoSubmit(token, groupID string, key uploadKey, updateID int, fileID string, size int64, caption string, reservation *mediaReservation, submit func(string, bool)) {
	queueAlbumPhotoSubmitDims(token, groupID, key, updateID, fileID, size, 0, 0, caption, reservation, submit)
}

func queueAlbumPhotoSubmitDims(token, groupID string, key uploadKey, updateID int, fileID string, size, width, height int64, caption string, reservation *mediaReservation, submit func(string, bool)) {
	albumMu.Lock()
	mapKey := albumKey(key, groupID)
	ab, ok := albumGroups[mapKey]
	if !ok {
		ab = &photoAlbum{chatID: key.chatID, key: key, groupID: groupID, submit: submit}
		albumGroups[mapKey] = ab
		go func() {
			time.Sleep(albumFlushWindow)
			albumMu.Lock()
			delete(albumGroups, mapKey)
			albumMu.Unlock()
			flushAlbum(token, ab)
		}()
	}
	if len(ab.fileIDs) < maxAlbumPhotos {
		ab.fileIDs = append(ab.fileIDs, fileID)
		ab.dims = append(ab.dims, [2]int64{width, height})
		ab.reservations = append(ab.reservations, reservation)
	} else if reservation != nil {
		reservation.release()
	}
	ab.updateID = updateID
	if c := strings.TrimSpace(caption); c != "" && ab.caption == "" {
		ab.caption = c
	}
	albumMu.Unlock()
}

// flushAlbum downloads every photo of the album and submits one prompt.
func flushAlbum(token string, ab *photoAlbum) {
	if len(ab.fileIDs) == 0 {
		if ab.submit != nil {
			ab.submit(ab.caption, false)
		}
		return
	}
	noticeID := downloadNoticeStartFor(token, ab.chatID, ab.key.threadID, true)
	paths := make([]string, 0, len(ab.fileIDs))
	for i, fileID := range ab.fileIDs {
		var reservation *mediaReservation
		if i < len(ab.reservations) {
			reservation = ab.reservations[i]
		}
		maxBytes := int64(0)
		if ab.chatID < 0 {
			maxBytes = groupMediaMaxFileBytes
		}
		path, err := downloadTelegramFileCapped(token, fileID, 0, "", maxBytes)
		if err != nil {
			logger.Warn("telegram: album photo download failed: " + err.Error())
			reservation.release()
			continue
		}
		if reservation != nil {
			if info, statErr := os.Stat(path); statErr == nil {
				reservation.settle(info.Size())
			} else {
				reservation.settle(0)
			}
		}
		defaultState.noteUpload(ab.key, "photo", path, "")
		var width, height int64
		if i < len(ab.dims) {
			width, height = ab.dims[i][0], ab.dims[i][1]
		}
		captureIncomingMedia(incomingMedia{
			chatID: ab.chatID, userID: ab.key.userID, threadID: ab.key.threadID,
			kind: "photo", path: path, fileID: fileID, caption: ab.caption,
			albumID: ab.groupID, width: width, height: height,
		})
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		downloadNoticeDoneFor(token, ab.chatID, noticeID, false, true)
		if ab.submit != nil {
			ab.submit(ab.caption, false)
		}
		return
	}
	downloadNoticeDoneFor(token, ab.chatID, noticeID, true, true)
	caption := ab.caption
	if caption == "" {
		caption = "Describe what you see in these images."
	}
	if ab.submit != nil {
		ab.submit(caption, true)
		return
	}
	enqueuePrompt(token, ab.chatID, caption, ab.updateID)
}
