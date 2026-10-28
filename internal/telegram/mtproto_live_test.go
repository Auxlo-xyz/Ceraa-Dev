package telegram

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
)

// TestMTProtoLiveConnect is skipped unless CERAA_MTP_LIVE=1. It checks that
// the baked application credential is accepted by Telegram and that the bot
// can authorize with it, without touching any file download.
func TestMTProtoLiveConnect(t *testing.T) {
	if os.Getenv("CERAA_MTP_LIVE") != "1" {
		t.Skip("live MTProto check needs CERAA_MTP_LIVE=1")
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
	client := telegram.NewClient(appID, appHash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: filepath.Join(dir, "probe.session")},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	err := client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}
		if !status.Authorized {
			if _, err := client.Auth().Bot(ctx, token); err != nil {
				return fmt.Errorf("bot authorization: %w", err)
			}
		}
		t.Logf("authorized as bot, credential %d accepted", appID)
		return nil
	})
	if err != nil {
		t.Fatalf("live connect failed: %v", err)
	}
}

// TestMTProtoLiveSend is skipped unless CERAA_MTP_LIVE=1. It sends a real
// file past the Bot API send cap over MTProto, the mirror of the download
// path's live check. CERAA_MTP_LIVE_CHAT names the Bot API chat id the file
// goes to; the file is generated fresh, so nothing on disk is consumed.
func TestMTProtoLiveSend(t *testing.T) {
	if os.Getenv("CERAA_MTP_LIVE") != "1" {
		t.Skip("live MTProto check needs CERAA_MTP_LIVE=1")
	}
	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		t.Fatal("TELEGRAM_BOT_TOKEN is not set")
	}
	chatID := int64(0)
	if _, err := fmt.Sscanf(os.Getenv("CERAA_MTP_LIVE_CHAT"), "%d", &chatID); err != nil || chatID == 0 {
		t.Fatal("CERAA_MTP_LIVE_CHAT is not set to a Bot API chat id")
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
	ctx, cancel := context.WithTimeout(context.Background(), mtprotoSendTimeout)
	defer cancel()
	_ = ctx
	if err := mtprotoUpload(token, chatID, path, "ceraa-mtproto-send-test.bin", "Ceraa MTProto large-send test, safe to ignore"); err != nil {
		t.Fatalf("live send failed: %v", err)
	}
	t.Logf("sent %s to chat %d", "ceraa-mtproto-send-test.bin", chatID)
}
