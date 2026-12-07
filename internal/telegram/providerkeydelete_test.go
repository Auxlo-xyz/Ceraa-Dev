package telegram

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ceraa/internal/secret"
)

// keyStageCapture records every Telegram API call in order: the method and the
// decoded body fields that matter here. (telegramCapture in
// opencode_free_test.go only keeps send texts, which cannot prove ordering.)
type keyStageCapture struct {
	mu      sync.Mutex
	methods []string
	events  []string
	deletes []map[string]any
	texts   []string
	markups []map[string]any
}

func (c *keyStageCapture) handler(failDelete bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		c.methods = append(c.methods, method)
		c.events = append(c.events, method)
		switch method {
		case "deleteMessage":
			c.deletes = append(c.deletes, payload)
			if failDelete {
				io.WriteString(w, `{"ok":false,"description":"Bad Request: message can't be deleted"}`)
				return
			}
			io.WriteString(w, `{"ok":true,"result":true}`)
		case "sendMessage":
			if text, ok := payload["text"].(string); ok {
				c.texts = append(c.texts, text)
				c.events = append(c.events, "sendMessage:"+text)
			}
			if markup, ok := payload["reply_markup"].(map[string]any); ok {
				c.markups = append(c.markups, markup)
			}
			io.WriteString(w, `{"ok":true,"result":{"message_id":1001,"chat":{"id":4242}}}`)
		default:
			io.WriteString(w, `{"ok":true,"result":{"message_id":1001}}`)
		}
	}
}

func (c *keyStageCapture) indexOf(method string) int {
	for i, m := range c.methods {
		if m == method {
			return i
		}
	}
	return -1
}

func (c *keyStageCapture) joinedTexts() string { return strings.Join(c.texts, "\n") }

// deletedIDs returns the message ids deleted so far. Locked because the
// confirmation cleanup runs in a goroutine after the handler returns.
func (c *keyStageCapture) deletedIDs() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]int, 0, len(c.deletes))
	for _, del := range c.deletes {
		if id, ok := del["message_id"].(float64); ok {
			ids = append(ids, int(id))
		}
	}
	return ids
}

// driveKeyStage runs one provider "key" stage message through handlePendingInput
// against a verifying (ok) or refusing provider endpoint. The confirmation
// cleanup is parked for an hour so its goroutine never fires mid-suite.
func driveKeyStage(t *testing.T, chatID int64, providerOK, failDelete bool) *keyStageCapture {
	return driveKeyStageWithDelay(t, chatID, providerOK, failDelete, time.Hour)
}

func driveKeyStageWithDelay(t *testing.T, chatID int64, providerOK, failDelete bool, confirmDelay time.Duration) *keyStageCapture {
	t.Helper()
	previousDelay := providerConfirmCleanupDelay
	providerConfirmCleanupDelay = confirmDelay
	t.Cleanup(func() { providerConfirmCleanupDelay = previousDelay })
	restore := stubBothState(t)
	t.Cleanup(restore)
	// The encrypted store is process-global and TestMain does not init it:
	// without this, secret.Set fails with "not initialized" before the code
	// under test reaches the delete.
	home := os.Getenv("CERAA_HOME")
	if err := secret.Init(filepath.Join(home, "secret.key"), filepath.Join(home, "secrets.json")); err != nil {
		t.Fatalf("secret store: %v", err)
	}

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !providerOK {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"Invalid API key"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"pong"}}]}`)
	}))
	// Registered, not deferred: the confirmation delete is asynchronous and
	// needs the fake still listening after this helper returns.
	t.Cleanup(provider.Close)

	capture := &keyStageCapture{}
	telegram := httptest.NewServer(capture.handler(failDelete))
	t.Cleanup(telegram.Close)
	previousBase := telegramAPIBase
	telegramAPIBase = telegram.URL + "/bot"
	t.Cleanup(func() { telegramAPIBase = previousBase })

	pendingProvider.Store(chatID, providerDraft{
		ID: "example", Stage: "key", URL: provider.URL, Model: "m1",
	})
	defer pendingProvider.Delete(chatID)

	if !handlePendingInput("test-token", chatID, 777, "sk-test-key-123") {
		t.Fatal("key stage did not consume the message")
	}
	return capture
}

// The key message must go as soon as the key is stored: a chat left holding a
// credential in plain sight is the failure this exists to prevent.
func TestProviderKeyMessageDeletedAfterStore(t *testing.T) {
	capture := driveKeyStage(t, 4242, true, false)

	if len(capture.deletes) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 (calls: %v)", len(capture.deletes), capture.methods)
	}
	del := capture.deletes[0]
	if del["chat_id"] != float64(4242) || del["message_id"] != float64(777) {
		t.Fatalf("deleted the wrong message: %v", del)
	}
	// Deletion lands before the "configured" confirmation is sent.
	delAt, confirmAt := -1, -1
	for i, event := range capture.events {
		if event == "deleteMessage" && delAt == -1 {
			delAt = i
		}
		if strings.HasPrefix(event, "sendMessage:") && strings.Contains(event, "is configured") && confirmAt == -1 {
			confirmAt = i
		}
	}
	if delAt == -1 || confirmAt == -1 || delAt > confirmAt {
		t.Fatalf("want deleteMessage before the confirmation, events: %v", capture.events)
	}
	got, err := secret.Get("provider_api_key_example")
	if err != nil || got != "sk-test-key-123" {
		t.Fatalf("stored key = %q (err %v), want the sent key", got, err)
	}
	if strings.Contains(capture.joinedTexts(), "sk-test-key-123") {
		t.Fatal("the key value was echoed back into the chat")
	}
	// The confirmation names the provider and says it is active, with one
	// button that opens the provider list.
	if !strings.Contains(capture.joinedTexts(), "✅ example is configured and active.") {
		t.Fatalf("confirmation = %q, want \"✅ example is configured and active.\"", capture.joinedTexts())
	}
	if len(capture.markups) != 1 {
		t.Fatalf("keyboards sent = %d, want 1", len(capture.markups))
	}
	rows, ok := capture.markups[0]["inline_keyboard"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("keyboard = %v, want one row", capture.markups[0])
	}
	button, ok := rows[0].([]any)[0].(map[string]any)
	if !ok || button["text"] != "Switch model" || button["callback_data"] != "menu:provider" {
		t.Fatalf("button = %v, want Switch model -> menu:provider", rows[0])
	}
}

// The success confirmation is transient: it is deleted after the cleanup
// delay, leaving the provider menu as the durable record.
func TestProviderConfirmationSelfDeletesAfterSuccess(t *testing.T) {
	capture := driveKeyStageWithDelay(t, 4245, true, false, 10*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for {
		ids := capture.deletedIDs()
		if len(ids) >= 2 {
			// 777 is the key message, 1001 is the confirmation (the fake
			// sendMessage id).
			if ids[0] != 777 || ids[1] != 1001 {
				t.Fatalf("deleted = %v, want the key message then the confirmation", ids)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("deleted = %v, want the confirmation deleted too", ids)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A key that fails verification is not stored, so its message must stay: it is
// the user's only copy, and the failure reply tells them nothing was saved.
func TestProviderKeyMessageKeptWhenVerificationFails(t *testing.T) {
	capture := driveKeyStage(t, 4243, false, false)

	if len(capture.deletes) != 0 {
		t.Fatalf("deleteMessage calls = %d, want 0 when verification fails", len(capture.deletes))
	}
	if _, err := secret.Get("provider_api_key_example"); err == nil {
		t.Fatal("a key that failed verification was stored")
	}
	if !strings.Contains(capture.joinedTexts(), "Nothing was saved") {
		t.Fatalf("failure reply missing the nothing-saved note: %v", capture.texts)
	}
}

// Telegram refusing the delete must not fail the setup: the key is stored, the
// provider is configured, and the user is told their message is still there.
func TestProviderKeyMessageDeleteFailureIsReported(t *testing.T) {
	capture := driveKeyStage(t, 4244, true, true)

	if len(capture.deletes) != 1 {
		t.Fatalf("deleteMessage calls = %d, want 1 attempt", len(capture.deletes))
	}
	texts := capture.joinedTexts()
	if !strings.Contains(texts, "is configured and active.") {
		t.Fatalf("provider was not configured despite the delete failure: %v", capture.texts)
	}
	if !strings.Contains(texts, "could not delete your API key message") {
		t.Fatalf("delete failure was not reported to the user: %v", capture.texts)
	}
	if got, err := secret.Get("provider_api_key_example"); err != nil || got != "sk-test-key-123" {
		t.Fatalf("stored key = %q (err %v)", got, err)
	}
}
