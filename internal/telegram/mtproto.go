package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/internal/paths"
)

// errMTProtoUnavailable says the MTProto path has no application credential to
// run with, so the caller should keep the plain Bot API behaviour instead of
// reporting a download failure.
var errMTProtoUnavailable = errors.New("mtproto: no application credential")

// mtprotoTimeout bounds one MTProto download. A multi-gigabyte transfer can
// legitimately run long, but an unkillable download is worse than a slow one
// because the update loop moves on without it.
const mtprotoTimeout = 30 * time.Minute

const mtprotoDownloadChunkSize = 512 << 10 // 512 KB

// mtprotoDownload downloads a Telegram file straight over MTProto, using the
// baked-in application credential and the bot token as the session. This is
// the path the hosted Bot API cannot take: getFile refuses anything past the
// 20 MB bot cap, while the raw upload.getFile the Bot API wraps has no such
// limit.
func mtprotoDownload(token, fileID, name string) (string, error) {
	return mtprotoDownloadCapped(token, fileID, name, 0)
}

// mtprotoDownloadCapped is mtprotoDownload with a hard byte cap: the raw
// path has no Bot API limit, so a group file admitted under a quota must
// stop at the cap instead of streaming until the disk decides. The file
// lands 0600 under a name no existing upload holds.
func mtprotoDownloadCapped(token, fileID, name string, maxBytes int64) (string, error) {
	appID, appHash, ok := mtprotoCredentials()
	if !ok {
		return "", errMTProtoUnavailable
	}
	loc, fileDC, err := decodeFileIDLocation(fileID)
	if err != nil {
		return "", fmt.Errorf("file id did not decode: %w", err)
	}

	dir := paths.FilesDir()
	base := senderFileName(name)
	if base == "" {
		sum := sha256.Sum256([]byte(fileID))
		base = "telegram-" + hex.EncodeToString(sum[:4]) + ".bin"
	}
	created, dst, err := createUploadFile(dir, base)
	if err != nil {
		return "", err
	}
	_ = created.Close()

	ctx, cancel := context.WithTimeout(context.Background(), mtprotoTimeout)
	defer cancel()

	client := newRawClient(appID, appHash, fazeSessionStorage{})
	err = client.Run(ctx, func(ctx context.Context) error {
		if err := client.ensureBotAuthorized(ctx, token); err != nil {
			return err
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return fmt.Errorf("create destination: %w", err)
		}
		defer f.Close()

		targetDC := fileDC
		var offset int64
		for {
			var resp rawUploadFileResp
			err := client.invokeDC(ctx, targetDC, true, &rawUploadGetFileReq{
				Precise:  true,
				Location: loc,
				Offset:   offset,
				Limit:    mtprotoDownloadChunkSize,
			}, &resp)
			if err != nil {
				if migDC, ok := isFileMigrateError(err); ok && migDC != targetDC {
					targetDC = migDC
					continue
				}
				return fmt.Errorf("mtproto download: %w", err)
			}
			if len(resp.Bytes) == 0 {
				break
			}
			if maxBytes > 0 && offset+int64(len(resp.Bytes)) > maxBytes {
				return fmt.Errorf("download exceeded the %s group file limit and was refused", humanBytes(maxBytes))
			}
			if _, err := f.Write(resp.Bytes); err != nil {
				return fmt.Errorf("mtproto download write: %w", err)
			}
			offset += int64(len(resp.Bytes))
			if len(resp.Bytes) < mtprotoDownloadChunkSize {
				break
			}
		}
		return f.Close()
	})
	if err != nil {
		// A half-written file must not look like a download that succeeded:
		// the caller treats a returned path as done.
		_ = os.Remove(dst)
		return "", err
	}
	return dst, nil
}

// mtprotoDestPath picks where an MTProto download lands in the files
// directory: the sender's name when one is known, else a hash-derived handle
// so two files never overwrite each other silently. An already-taken name
// gains a timestamp rather than a counter, matching the never-overwrite rule
// saveWithSenderName enforces on the Bot API path.
func mtprotoDestPath(dir, fileID, name string) string {
	base := senderFileName(name)
	if base == "" {
		sum := sha256.Sum256([]byte(fileID))
		base = "telegram-" + hex.EncodeToString(sum[:4]) + ".bin"
	}
	dst := filepath.Join(dir, base)
	if _, err := os.Stat(dst); err == nil {
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		dst = filepath.Join(dir, fmt.Sprintf("%s.%d%s", stem, time.Now().UnixNano(), ext))
	}
	return dst
}
