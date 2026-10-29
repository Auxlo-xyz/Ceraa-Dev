package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"mime"
	"os"
	"strings"
	"path/filepath"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"

	"ceraa/internal/paths"
)

// mtprotoSendTimeout bounds one MTProto send, mirroring the download budget in
// mtproto.go: a multi-gigabyte transfer can legitimately run long, but an
// unkillable send is worse than a slow one because the caller moves on.
const mtprotoSendTimeout = 30 * time.Minute

// botAPISendLimit is the largest file the Bot API accepts on a send. Files
// past it can only go out over MTProto, which is why the raw path exists.
const botAPISendLimit = 50 << 20

// mtprotoUpload sends one file to a chat over MTProto, using the baked-in
// application credential and the bot token as the session. It is the mirror
// of mtprotoDownload: the hosted Bot API refuses anything past 50 MB on a
// send, while the raw upload the Bot API wraps has no such limit.
//
// The file always travels as a document, whatever media kind the caller
// asked for: the kinds the Bot API special-cases (photo, video, audio)
// carry their own smaller caps, and a fifty-megabyte file is document
// territory regardless. The sender's filename and the caption survive.
//
// The session file is shared with the download path, so the bot
// authorization handshake runs once per box for both directions.
func mtprotoUpload(token string, chatID int64, path, name, caption string) error {
	appID, appHash, ok := mtprotoCredentials()
	if !ok {
		return errMTProtoUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", name, err)
	}

	client := telegram.NewClient(appID, appHash, telegram.Options{
		// Same session file as downloads: one authorization per box
		// serves both directions.
		SessionStorage: &session.FileStorage{Path: filepath.Join(paths.DataDir(), "mtproto.session")},
	})

	ctx, cancel := context.WithTimeout(context.Background(), mtprotoSendTimeout)
	defer cancel()

	return client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}
		if !status.Authorized {
			if _, err := client.Auth().Bot(ctx, token); err != nil {
				return fmt.Errorf("bot authorization: %w", err)
			}
		}
		api := client.API()

		peer, err := mtprotoResolvePeer(ctx, api, chatID)
		if err != nil {
			return err
		}
		// Part size 512 KB is deliberate. The uploader's default 128 KB
		// parts pass the small-part count, but the server refuses a send
		// whose upload used enough of them: a 60 MB file split into 480
		// parts died on sendMedia with INPUT_FETCH_ERROR on every retry,
		// while the same file at 120 x 512 KB parts and a 30 MB file at
		// 240 x 128 KB parts both sent. 512 KB is the API's documented
		// maximum, keeps the part count low, and still fits the 2000 MB
		// bot ceiling at exactly 4000 parts.
		uploaded, err := uploader.NewUploader(api).WithPartSize(512 << 10).Upload(
			ctx, uploader.NewUpload(name, file, info.Size()),
		)
		if err != nil {
			return fmt.Errorf("mtproto upload: %w", err)
		}
		randomID, err := mtprotoRandomID()
		if err != nil {
			return fmt.Errorf("random id: %w", err)
		}
		// The caption rides on the request's message field, not the media:
		// at this layer inputMediaUploadedDocument#37c9330 carries no
		// caption field at all, and a hand-added one serialized as an
		// extra string under the ttl_seconds flag bit, which the server
		// rejected with INPUT_FETCH_ERROR on every captioned send.
		media := &tg.InputMediaUploadedDocument{
			File:     uploaded,
			MimeType: mtprotoMimeType(path),
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: name},
			},
		}
		_, err = api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer:     peer,
			Media:    media,
			Message:  truncateForTelegram(caption),
			RandomID: randomID,
		})
		if err != nil {
			return fmt.Errorf("mtproto send: %w", err)
		}
		return nil
	})
}

// mtprotoResolvePeer turns a Bot API chat id into an MTProto input peer. Bot
// API and raw API name chats differently: Bot API hides access hashes, so
// the lookup here fetches the real hash where Telegram lets a bot ask, and
// otherwise relies on the zero-hash form a bot may use for chats it is
// already part of. The bot has always received at least one message from
// that chat before sending, which is what makes the zero-hash form hold.
func mtprotoResolvePeer(ctx context.Context, api *tg.Client, chatID int64) (tg.InputPeerClass, error) {
	kind, id := mtprotoPeerTarget(chatID)
	switch kind {
	case "user":
		// Bots may address users that already contacted them with a zero
		// access hash; the lookup is the polite attempt to fetch the real
		// one, and its failure leaves the zero-hash peer standing.
		var hash int64
		users, err := api.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUser{UserID: id}})
		if err == nil {
			for _, u := range users {
				if user, ok := u.(*tg.User); ok && user.ID == id {
					hash = user.AccessHash
				}
			}
		}
		return &tg.InputPeerUser{UserID: id, AccessHash: hash}, nil
	case "chat":
		// A basic group: Bot API negates the raw chat id, MTProto takes it
		// positive, and no access hash exists to know.
		return &tg.InputPeerChat{ChatID: id}, nil
	default:
		// A supergroup or channel. The trimmed schema no longer carries
		// channels.getChannels, so the real hash is unavailable to fetch;
		// bots may pass zero for chats they are in, which the bridge's
		// chat always is. A refusal here surfaces as a send failure and
		// the caller reports it, rather than being silently swallowed.
		return &tg.InputPeerChannel{ChannelID: id, AccessHash: 0}, nil
	}
}

// mtprotoPeerTarget maps a Bot API chat id onto the raw id MTProto expects,
// split out from resolution so the arithmetic is testable without a
// network. Positive ids are users; small negatives are basic groups; the
// large -100-prefixed negatives are supergroups and channels, whose raw id
// hides under the prefix.
func mtprotoPeerTarget(chatID int64) (kind string, id int64) {
	switch {
	case chatID > 0:
		return "user", chatID
	case chatID > -1000000000000:
		return "chat", -chatID
	default:
		return "channel", -chatID - 1000000000000
	}
}

// mtprotoRandomID gives sendMedia its deduplication id. Telegram treats a
// repeated pair of (random id, peer) as one message, so the value must be
// fresh per send and unpredictable enough that a retry cannot collide.
func mtprotoRandomID() (int64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, err
	}
	return int64(binary.BigEndian.Uint64(buf[:]) >> 1), nil
}

// mtprotoMimeType picks a content type from the file's extension, falling
// back to the generic stream type when the extension says nothing. Telegram
// accepts the generic type for any document; it only refuses an empty one.
func mtprotoMimeType(path string) string {
	if t := mime.TypeByExtension(filepath.Ext(path)); t != "" {
		// mime.TypeByExtension may append a charset parameter documents
		// do not want; the type alone is what Telegram expects.
		if i := strings.IndexByte(t, ';'); i >= 0 {
			return t[:i]
		}
		return t
	}
	return "application/octet-stream"
}
