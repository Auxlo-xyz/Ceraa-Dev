package telegram

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Group media admission.
//
// A group file used to download first and ask the run gate afterwards, with
// no size quota at all: any member could fill the disk through the MTProto
// path (which has no Bot API cap) or burn bandwidth on runs the daily cap
// then refused. Admission is now three checks before a byte moves: the run
// gate when a caption will start a run, a per-file cap, and a daily byte
// quota per sender and per group. The quota is reserved at the reported
// size and settled at the downloaded size, so a refused or failed download
// costs nothing and a lying size is corrected either way.
const (
	// groupMediaMaxFileBytes caps one group file. Past the Bot API's
	// 20 MB the MTProto path can still take it, up to here; a member
	// file larger than this belongs in the owner's private chat, where
	// no group quota applies.
	groupMediaMaxFileBytes = 50 << 20
	// groupMediaUserDailyBytes and groupMediaGroupDailyBytes bound a
	// day of group downloads per sender and per group. Bytes, not files:
	// the disk is what a flood spends.
	groupMediaUserDailyBytes  = 100 << 20
	groupMediaGroupDailyBytes = 250 << 20
	// groupMediaUnknownSizeReserve is charged when the update carries no
	// file_size (some photo sizes omit it). The download itself is still
	// capped at groupMediaMaxFileBytes while streaming, and settlement
	// replaces the estimate with the real size.
	groupMediaUnknownSizeReserve = 5 << 20
)

type mediaQuotaKey struct {
	chatID int64
	userID int64 // zero is the group-wide counter
}

type mediaQuotaEntry struct {
	day   string
	bytes int64
}

var (
	mediaQuotaMu    sync.Mutex
	mediaQuotaUsage = map[mediaQuotaKey]mediaQuotaEntry{}
)

// mediaReservation is one admitted download's quota charge. Settle it with
// the downloaded size, or release it when nothing was downloaded. Exactly
// one of the two, once.
type mediaReservation struct {
	chatID   int64
	userID   int64
	day      string
	reserved int64
	done     bool
}

// reserveGroupMedia admits one group download of the reported size. It
// refuses before any network or disk work when the file is over the
// per-file cap or either daily quota cannot hold it.
func reserveGroupMedia(chatID, userID, size int64, now time.Time) (*mediaReservation, error) {
	if size > groupMediaMaxFileBytes {
		return nil, fmt.Errorf("That file did not come through. It is %s, over the %s group file limit. Send it in the owner's private chat instead.",
			humanBytes(size), humanBytes(groupMediaMaxFileBytes))
	}
	charge := size
	if charge <= 0 {
		charge = groupMediaUnknownSizeReserve
	}
	day := groupToday(now)
	mediaQuotaMu.Lock()
	defer mediaQuotaMu.Unlock()
	user := mediaQuotaUsage[mediaQuotaKey{chatID, userID}]
	if user.day != day {
		user = mediaQuotaEntry{day: day}
	}
	group := mediaQuotaUsage[mediaQuotaKey{chatID, 0}]
	if group.day != day {
		group = mediaQuotaEntry{day: day}
	}
	if user.bytes+charge > groupMediaUserDailyBytes {
		return nil, fmt.Errorf("That file did not come through. You have hit today's upload limit in this group (%s). Try again tomorrow.",
			humanBytes(groupMediaUserDailyBytes))
	}
	if group.bytes+charge > groupMediaGroupDailyBytes {
		return nil, fmt.Errorf("That file did not come through. This group has hit today's upload limit (%s). Try again tomorrow.",
			humanBytes(groupMediaGroupDailyBytes))
	}
	user.bytes += charge
	group.bytes += charge
	mediaQuotaUsage[mediaQuotaKey{chatID, userID}] = user
	mediaQuotaUsage[mediaQuotaKey{chatID, 0}] = group
	return &mediaReservation{chatID: chatID, userID: userID, day: day, reserved: charge}, nil
}

// settle replaces the reserved estimate with the downloaded size. The
// correction lands even when it crosses a quota: the bytes are already on
// disk, and the next reservation is the one that must see them.
func (r *mediaReservation) settle(actual int64) {
	if r == nil {
		return
	}
	mediaQuotaMu.Lock()
	defer mediaQuotaMu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.adjustLocked(actual - r.reserved)
}

// release refunds the whole reservation: nothing was downloaded.
func (r *mediaReservation) release() {
	if r == nil {
		return
	}
	mediaQuotaMu.Lock()
	defer mediaQuotaMu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.adjustLocked(-r.reserved)
}

func (r *mediaReservation) adjustLocked(delta int64) {
	if delta == 0 {
		return
	}
	for _, key := range []mediaQuotaKey{{r.chatID, r.userID}, {r.chatID, 0}} {
		entry := mediaQuotaUsage[key]
		if entry.day != r.day {
			continue // a later day's counter is not this reservation's to move
		}
		entry.bytes += delta
		if entry.bytes < 0 {
			entry.bytes = 0
		}
		mediaQuotaUsage[key] = entry
	}
}

// groupMediaUsageToday reports today's charged bytes for tests and status.
func groupMediaUsageToday(chatID, userID int64, now time.Time) int64 {
	mediaQuotaMu.Lock()
	defer mediaQuotaMu.Unlock()
	entry := mediaQuotaUsage[mediaQuotaKey{chatID, userID}]
	if entry.day != groupToday(now) {
		return 0
	}
	return entry.bytes
}

// ensureUploadDir creates the files directory private to the bot's user.
// Uploads are other people's files on a possibly shared host; the old
// 0755 directory and 0644 files let any local account read them.
func ensureUploadDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll leaves an existing directory's mode alone, so tighten it:
	// a directory created by an older build is exactly the shared one.
	_ = os.Chmod(dir, 0o700)
	return nil
}

// createUploadFile opens a fresh 0600 file for one download, never
// truncating an existing upload. Two senders can carry the same Telegram
// file name, and the old truncate-in-place let the second overwrite the
// first sender's file while its pending-upload note still pointed at it.
// A collision gains a random suffix instead.
func createUploadFile(dir, base string) (*os.File, string, error) {
	if err := ensureUploadDir(dir); err != nil {
		return nil, "", err
	}
	base = filepath.Base(base)
	if base == "" || base == "." || base == ".." {
		base = "telegram-file"
	}
	for attempt := 0; attempt < 16; attempt++ {
		name := base
		if attempt > 0 {
			ext := filepath.Ext(base)
			stem := strings.TrimSuffix(base, ext)
			var suffix [4]byte
			if _, err := rand.Read(suffix[:]); err != nil {
				return nil, "", err
			}
			name = stem + "-" + hex.EncodeToString(suffix[:]) + ext
		}
		path := filepath.Join(dir, name)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return file, path, nil
		}
		if !os.IsExist(err) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("could not create a unique upload file for %s", base)
}
