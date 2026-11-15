package telegram


import (
"context"
"fmt"
"os"
"path/filepath"
"testing"
"time"
)


type probeFileStorage struct {
path string
}


func (s probeFileStorage) LoadSession(_ context.Context) ([]byte, error) {
b, err := os.ReadFile(s.path)
if os.IsNotExist(err) {
        return nil, errSessionNotFound
}
return b, err
}


func (s probeFileStorage) StoreSession(_ context.Context, data []byte) error {
return os.WriteFile(s.path, data, 0o600)
}


// TestMTProtoLiveConnect is skipped unless MTPROTO_LIVE=1. It checks that
// the baked application credential is accepted by Telegram and that the bot
// can authorize with it, without touching any file download.
func TestMTProtoLiveConnect(t *testing.T) {
if os.Getenv("MTPROTO_LIVE") != "1" {
        t.Skip("live MTProto check needs MTPROTO_LIVE=1")
}
token := os.Getenv("TELEGRAM_BOT_TOKEN")
if token == "" {
        t.Fatal("TELEGRAM_BOT_TOKEN is not set")
}
appID, appHash, ok := mtprotoCredentials()
if !ok {
        t.Fatal("no application credential baked or env-provided")
}
dir := t.TempDir()
client := newRawClient(appID, appHash, probeFileStorage{path: filepath.Join(dir, "probe.session")})
ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
defer cancel()
err := client.Run(ctx, func(ctx context.Context) error {
        if err := client.ensureBotAuthorized(ctx, token); err != nil {
                return err
        }
        t.Logf("authorized as bot, credential %d accepted", appID)
        return nil
})
if err != nil {
        t.Fatalf("live connect failed: %v", err)
}
}


// TestMTProtoLiveSend is skipped unless MTPROTO_LIVE=1. It sends a real
// file past the Bot API send cap over MTProto, the mirror of the download
// path's live check. MTPROTO_LIVE_CHAT names the Bot API chat id the file
// goes to; the file is generated fresh, so nothing on disk is consumed.
func TestMTProtoLiveSend(t *testing.T) {
if os.Getenv("MTPROTO_LIVE") != "1" {
        t.Skip("live MTProto check needs MTPROTO_LIVE=1")
}
token := os.Getenv("TELEGRAM_BOT_TOKEN")
if token == "" {
        t.Fatal("TELEGRAM_BOT_TOKEN is not set")
}
chatID := int64(0)
if _, err := fmt.Sscanf(os.Getenv("MTPROTO_LIVE_CHAT"), "%d", &chatID); err != nil || chatID == 0 {
        t.Fatal("MTPROTO_LIVE_CHAT is not set to a Bot API chat id")
}
dir := t.TempDir()
path := filepath.Join(dir, "ceraa-mtproto-send-test.bin")
f, err := os.Create(path)
if err != nil {
        t.Fatal(err)
}
defer f.Close()
chunk := make([]byte, 1<<20)
for i := range chunk {
        chunk[i] = byte(i)
}
for written := int64(0); written < 60<<20; written += int64(len(chunk)) {
        if _, err := f.Write(chunk); err != nil {
                t.Fatal(err)
        }
}
if err := f.Close(); err != nil {
        t.Fatal(err)
}
if err := mtprotoUpload(token, chatID, path, "ceraa-mtproto-send-test.bin", "Ceraa MTProto large-send test, safe to ignore"); err != nil {
        t.Fatalf("live send failed: %v", err)
}
t.Logf("sent %s to chat %d", "ceraa-mtproto-send-test.bin", chatID)
}
