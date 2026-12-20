package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/harness/tool"
	"ceraa/internal/httppool"
	"ceraa/internal/textutil"
)

// telegramMediaSender sends a file to one chat using the bot token.
//
// The token and the chat id live here, on the bridge side, and are never passed
// through a tool argument. The model names a file; where it goes and who
// authenticates it are settled by configuration the model cannot read.
type telegramMediaSender struct {
	token  string
	chatID int64
	// threadID is the run's exact forum topic, so media a topic run sends
	// lands in that topic, not whichever topic spoke last.
	threadID int
	client   *http.Client
}

func newTelegramMediaSender(token string, chatID int64) tool.MediaSender {
	return newTelegramMediaSenderThread(token, chatID, 0)
}

func newTelegramMediaSenderThread(token string, chatID int64, threadID int) tool.MediaSender {
	return &telegramMediaSender{
		token:    token,
		chatID:   chatID,
		threadID: threadID,
		client:   httppool.With(10 * time.Minute),
	}
}

// mediaUploadField is the multipart field each Telegram method expects.
var mediaUploadField = map[string]string{
	"sendPhoto":     "photo",
	"sendVideo":     "video",
	"sendAudio":     "audio",
	"sendAnimation": "animation",
	"sendVoice":     "voice",
	"sendDocument":  "document",
}

func (s *telegramMediaSender) SendMedia(ctx context.Context, path, caption string, kind tool.MediaKind) (string, error) {
	if s.token == "" || s.chatID == 0 {
		return "", fmt.Errorf("no Telegram destination is configured")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	defer file.Close()

	method := tool.MediaEndpointFor(path, kind)
	field, ok := mediaUploadField[method]
	if !ok {
		return "", fmt.Errorf("unsupported media method %q", method)
	}

	// Files past the Bot API send cap go out over MTProto, the mirror of
	// the download path in mtproto.go: the raw API carries no such limit.
	// The MTProto upload cannot name a topic, so a topic run stays on the
	// Bot API path and hears its size error rather than landing the file
	// in the general area in front of every member.
	if info, statErr := file.Stat(); statErr == nil && info.Size() > botAPISendLimit && s.threadID == 0 {
		if err := mtprotoUpload(s.token, s.chatID, path, filepath.Base(path), caption); err == nil {
			return fmt.Sprintf("sent %s to the user", filepath.Base(path)), nil
		} else if !errors.Is(err, errMTProtoUnavailable) {
			return "", fmt.Errorf("send %s: %w", filepath.Base(path), err)
		}
		// No application credential: the Bot API path below runs and
		// reports Telegram's own too-big error, the same trade the
		// download path makes.
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	// writeField reports an error the first time only; a multipart failure
	// surfaces when the request is sent, so later calls can be ignored.
	writeField := func(name, value string) {
		_ = writer.WriteField(name, value)
	}
	writeField("chat_id", fmt.Sprintf("%d", s.chatID))
	if s.threadID != 0 {
		writeField("message_thread_id", fmt.Sprintf("%d", s.threadID))
	}
	if caption != "" {
		writeField("caption", truncateForTelegram(caption))
	}
	part, err := writer.CreateFormFile(field, filepath.Base(path))
	if err != nil {
		return "", fmt.Errorf("prepare upload: %w", err)
	}
	if _, err := io.Copy(part, file); err != nil {
		return "", fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("finish upload: %w", err)
	}

	url := api(method, s.token)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())

	response, err := s.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("upload to Telegram: %w", err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if response.StatusCode >= 300 {
		return "", fmt.Errorf("Telegram rejected the upload (%d): %s", response.StatusCode, strings.TrimSpace(string(raw)))
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(raw, &result)
	if !result.OK {
		return "", fmt.Errorf("Telegram rejected the upload: %s", result.Description)
	}
	return fmt.Sprintf("sent %s to the user", filepath.Base(path)), nil
}

// SendMediaByID resends a file Telegram already holds, named by
// its file_id: the reattach path for media memory recall. No
// upload happens; Telegram serves its own copy, so a file whose
// local copy is gone still resends. The destination is the
// configured chat, exactly as for an upload send.
func (s *telegramMediaSender) SendMediaByID(ctx context.Context, fileID, caption string, kind tool.MediaKind) (string, error) {
	if s.token == "" || s.chatID == 0 {
		return "", fmt.Errorf("no Telegram destination is configured")
	}
	method := tool.MediaEndpointFor("", kind)
	field, ok := mediaUploadField[method]
	if !ok {
		return "", fmt.Errorf("unsupported media method %q", method)
	}
	form := url.Values{}
	form.Set("chat_id", fmt.Sprintf("%d", s.chatID))
	if s.threadID != 0 {
		form.Set("message_thread_id", fmt.Sprintf("%d", s.threadID))
	}
	if caption != "" {
		form.Set("caption", truncateForTelegram(caption))
	}
	form.Set(field, fileID)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api(method, s.token), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := s.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("resend to Telegram: %w", err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if response.StatusCode >= 300 {
		return "", fmt.Errorf("Telegram rejected the resend (%d): %s", response.StatusCode, strings.TrimSpace(string(raw)))
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(raw, &result)
	if !result.OK {
		return "", fmt.Errorf("Telegram rejected the resend: %s", result.Description)
	}
	return "resent the original file to the user", nil
}

// truncateForTelegram keeps a caption inside the bot API limit rather than
// having the whole upload rejected for a caption that is slightly too long.
func truncateForTelegram(caption string) string {
	const limit = 1024
	return textutil.TruncateRunes(caption, limit, "…")
}
