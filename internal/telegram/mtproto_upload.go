package telegram


import (
"context"
"crypto/md5"
"crypto/rand"
"encoding/binary"
"encoding/hex"
"fmt"
"io"
"mime"
"os"
"path/filepath"
"strings"
"sync"
"time"
)


// mtprotoSendTimeout bounds one MTProto send, mirroring the download budget in
// mtproto.go: a multi-gigabyte transfer can legitimately run long, but an
// unkillable send is worse than a slow one because the caller moves on.
const mtprotoSendTimeout = 30 * time.Minute


// botAPISendLimit is the largest file the Bot API accepts on a send. Files
// past it can only go out over MTProto, which is why the raw path exists.
const botAPISendLimit = 50 << 20


const (
mtprotoUploadPartSize   = 512 << 10 // 512 KB (see comment in mtprotoUpload)
mtprotoBigFileThreshold = 10 << 20  // 10 MB
mtprotoUploadWorkers    = 4
)


// mtprotoUpload sends one file to a chat over MTProto, using the baked-in
// application credential and the bot token as the session. It is the mirror
// of mtprotoDownload: the hosted Bot API refuses anything past 50 MB on a
// send, while the raw upload the Bot API wraps has no such limit.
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


client := newRawClient(appID, appHash, fazeSessionStorage{})


ctx, cancel := context.WithTimeout(context.Background(), mtprotoSendTimeout)
defer cancel()


return client.Run(ctx, func(ctx context.Context) error {
        if err := client.ensureBotAuthorized(ctx, token); err != nil {
                return err
        }
        peer, err := mtprotoResolvePeer(ctx, client, chatID)
        if err != nil {
                return err
        }
        // Part size 512 KB is deliberate. Smaller 128 KB parts pass the
        // small-part count, but the server rejects a send with too many
        // parts via INPUT_FETCH_ERROR. 512 KB is the API maximum, keeps
        // part count low, and fits the 2000 MB bot ceiling at 4000 parts.
        uploaded, err := rawUploadFile(ctx, client, file, name, info.Size())
        if err != nil {
                return fmt.Errorf("mtproto upload: %w", err)
        }
        randomID, err := mtprotoRandomID()
        if err != nil {
                return fmt.Errorf("random id: %w", err)
        }
        var discard rawDiscardDecoder
        err = client.invokePrimary(ctx, &rawSendMediaReq{
                Peer:     peer,
                File:     uploaded,
                MimeType: mtprotoMimeType(path),
                FileName: name,
                Message:  truncateForTelegram(caption),
                RandomID: randomID,
        }, &discard)
        if err != nil {
                return fmt.Errorf("mtproto send: %w", err)
        }
        return nil
})
}


func rawUploadFile(ctx context.Context, client *rawClient, file *os.File, name string, size int64) (rawInputFile, error) {
fileID, err := mtprotoRandomInt64()
if err != nil {
        return rawInputFile{}, err
}
big := size > mtprotoBigFileThreshold


var md5Hex string
if !big {
        h := md5.New()
        if _, err := io.Copy(h, file); err != nil {
                return rawInputFile{}, err
        }
        md5Hex = hex.EncodeToString(h.Sum(nil))
}


parts := int((size + mtprotoUploadPartSize - 1) / mtprotoUploadPartSize)
if parts == 0 {
        parts = 1
}


uploadCtx, uploadCancel := context.WithCancel(ctx)
defer uploadCancel()


jobs := make(chan int)
var (
        wg       sync.WaitGroup
        errOnce  sync.Once
        firstErr error
)
setErr := func(err error) {
        if err != nil {
                errOnce.Do(func() {
                        firstErr = err
                        uploadCancel()
                })
        }
}


workers := mtprotoUploadWorkers
if parts < workers {
        workers = parts
}
for w := 0; w < workers; w++ {
        wg.Add(1)
        go func() {
                defer wg.Done()
                buf := make([]byte, mtprotoUploadPartSize)
                for partIdx := range jobs {
                        if uploadCtx.Err() != nil {
                                return
                        }
                        off := int64(partIdx) * mtprotoUploadPartSize
                        n := mtprotoUploadPartSize
                        if rem := int(size - off); rem < n {
                                n = rem
                        }
                        if n < 0 {
                                n = 0
                        }
                        chunk := buf[:n]
                        if n > 0 {
                                if _, err := io.ReadFull(io.NewSectionReader(file, off, int64(n)), chunk); err != nil {
                                        setErr(err)
                                        return
                                }
                        }


                        var resp rawBoolResp
                        var err error
                        if big {
                                err = client.invokePrimary(uploadCtx, &rawSaveBigFilePartReq{
                                        FileID:         fileID,
                                        FilePart:       partIdx,
                                        FileTotalParts: parts,
                                        Bytes:          chunk,
                                }, &resp)
                        } else {
                                err = client.invokePrimary(uploadCtx, &rawSaveFilePartReq{
                                        FileID:   fileID,
                                        FilePart: partIdx,
                                        Bytes:    chunk,
                                }, &resp)
                        }
                        if err != nil {
                                setErr(err)
                                return
                        }
                        if !resp.OK {
                                setErr(fmt.Errorf("save part %d returned false", partIdx))
                                return
                        }
                }
        }()
}


for i := 0; i < parts; i++ {
        select {
        case jobs <- i:
        case <-uploadCtx.Done():
                i = parts
        }
}
close(jobs)
wg.Wait()


if firstErr != nil {
        return rawInputFile{}, firstErr
}
return rawInputFile{
        Big:         big,
        ID:          fileID,
        Parts:       parts,
        Name:        name,
        MD5Checksum: md5Hex,
}, nil
}


// mtprotoResolvePeer turns a Bot API chat id into an MTProto input peer.
func mtprotoResolvePeer(ctx context.Context, client *rawClient, chatID int64) (rawInputPeer, error) {
kind, id := mtprotoPeerTarget(chatID)
switch kind {
case "user":
        var hash int64
        var resp rawUsersGetUsersResp
        if err := client.invokePrimary(ctx, &rawUsersGetUsersReq{userID: id}, &resp); err == nil && resp.found && resp.id == id {
                hash = resp.accessHash
        }
        return rawInputPeer{kind: "user", id: id, accessHash: hash}, nil
case "chat":
        return rawInputPeer{kind: "chat", id: id}, nil
default:
        return rawInputPeer{kind: "channel", id: id, accessHash: 0}, nil
}
}


// mtprotoPeerTarget maps a Bot API chat id onto the raw id MTProto expects,
// split out from resolution so the arithmetic is testable without a network.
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


// mtprotoRandomID gives sendMedia its deduplication id.
func mtprotoRandomID() (int64, error) {
var buf [8]byte
if _, err := rand.Read(buf[:]); err != nil {
        return 0, err
}
return int64(binary.BigEndian.Uint64(buf[:]) >> 1), nil
}


// mtprotoMimeType picks a content type from the file's extension, falling
// back to the generic stream type when the extension says nothing.
func mtprotoMimeType(path string) string {
if t := mime.TypeByExtension(filepath.Ext(path)); t != "" {
        if i := strings.IndexByte(t, ';'); i >= 0 {
                return t[:i]
        }
        return t
}
return "application/octet-stream"
}
