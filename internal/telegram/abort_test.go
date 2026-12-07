package telegram

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The /stop exchange is transient: the command message and the reply must both
// be deleted after the cleanup delay, and the handler must return before it.
func TestStopCommandDeletesItselfAndReply(t *testing.T) {
	var mu sync.Mutex
	var deleted []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":222}}`))
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			var payload struct {
				MessageID int `json:"message_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			deleted = append(deleted, payload.MessageID)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	previousDelay := abortCleanupDelay
	abortCleanupDelay = 10 * time.Millisecond
	defer func() { abortCleanupDelay = previousDelay }()

	activeRuns.Delete(int64(77))
	handleAbort("TOKEN", 77, 111)

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := append([]int(nil), deleted...)
		mu.Unlock()
		if len(got) == 2 {
			if got[0] != 111 || got[1] != 222 {
				t.Fatalf("deleted = %v, want the command (111) then the reply (222)", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("deleted = %v, want both the command and the reply", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A missing id (Telegram did not return a reply id, or the update has no
// message id) must be skipped rather than sent as a delete of message 0.
func TestStopCommandSkipsMissingMessageIDs(t *testing.T) {
	var mu sync.Mutex
	var deleted []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			// No message_id: send reports failure and returns 0.
			_, _ = w.Write([]byte(`{"ok":false,"description":"bad"}`))
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			var payload struct {
				MessageID int `json:"message_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			deleted = append(deleted, payload.MessageID)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	previousDelay := abortCleanupDelay
	abortCleanupDelay = 10 * time.Millisecond
	defer func() { abortCleanupDelay = previousDelay }()

	handleAbort("TOKEN", 77, 0)
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(deleted) != 0 {
		t.Fatalf("deleted = %v, want no delete calls for missing ids", deleted)
	}
}
