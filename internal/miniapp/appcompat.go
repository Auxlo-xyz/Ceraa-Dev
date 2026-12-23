package miniapp

// The Ceraa app surface: the Today-compatible API the Ceraa Android app
// speaks, backed by the same prompt path and event bus as the web page.
//
// The app was built against a much larger product API. Only the chat path is
// served here: OTP-shaped login that hands out one bearer token, sending a
// message into this surface's session, and syncing the transcript back. Every
// other endpoint the app knows stays unimplemented on purpose, so a screen
// that needs one fails visibly instead of showing invented data.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/harness/event"
)

// appThreadID is the single conversation the app surface serves. The app
// names threads itself; everything is folded into this surface's session.
const appThreadID = "main"

// maxAppMessages bounds the kept transcript. The app syncs from newest to
// oldest, so dropping the oldest rows only shortens history, never breaks a
// cursor exchange.
const maxAppMessages = 500

// appMessage mirrors the canonical message the app deserializes. Field names
// are the app's wire names, not ours.
type appMessage struct {
	ID              string          `json:"id"`
	ConversationID  string          `json:"conversationId"`
	ThreadID        string          `json:"threadId"`
	Cursor          string          `json:"cursor"`
	Role            string          `json:"role"`
	State           string          `json:"state"`
	IsFinal         bool            `json:"isFinal"`
	ClientMessageID string          `json:"clientMessageId,omitempty"`
	Body            json.RawMessage `json:"body"`
	CreatedAt       string          `json:"createdAt"`
	UpdatedAt       string          `json:"updatedAt"`
}

// appMessagesEnvelope is the paged list response the app expects.
type appMessagesEnvelope struct {
	ObjectType string       `json:"objectType"`
	Data       []appMessage `json:"data"`
	Total      int          `json:"total"`
	HasMore    bool         `json:"hasMore"`
	NextCursor *string      `json:"nextCursor"`
}

// appSendMessageResponse is what a send returns: enough for the app to
// reconcile its optimistic row with the server one.
type appSendMessageResponse struct {
	MessageID       string `json:"messageId"`
	ThreadID        string `json:"threadId"`
	ClientMessageID string `json:"clientMessageId"`
	CreatedAt       string `json:"createdAt"`
	IsDuplicate     bool   `json:"isDuplicate"`
}

// appTranscript is the message log behind the app surface. It is persisted to
// one JSON file so a restart keeps the conversation the app already synced.
type appTranscript struct {
	mu       sync.Mutex
	messages []appMessage
	path     string
}

func newAppTranscript(path string) *appTranscript {
	t := &appTranscript{path: path}
	if path == "" {
		return t
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return t
	}
	_ = json.Unmarshal(raw, &t.messages)
	return t
}

// save writes the transcript. Called with t.mu held; failures are ignored
// because the transcript is a cache of the conversation, not its owner.
func (t *appTranscript) save() {
	if t.path == "" {
		return
	}
	raw, err := json.Marshal(t.messages)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(t.path), 0o700)
	_ = os.WriteFile(t.path, raw, 0o600)
}

func (t *appTranscript) append(m appMessage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.messages = append(t.messages, m)
	if len(t.messages) > maxAppMessages {
		t.messages = t.messages[len(t.messages)-maxAppMessages:]
	}
	t.save()
}

// update rewrites one message by id. The assistant row is created when the
// run starts and grows with every content delta.
func (t *appTranscript) update(id string, fn func(*appMessage)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.messages {
		if t.messages[i].ID == id {
			fn(&t.messages[i])
			t.messages[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			break
		}
	}
	t.save()
}

// snapshot returns the rows in the order the envelope wants them: newest
// first, the order a cursor walk expects.
func (t *appTranscript) snapshot() []appMessage {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]appMessage, len(t.messages))
	for i := range t.messages {
		out[len(t.messages)-1-i] = t.messages[i]
	}
	return out
}

// byIDs returns the named rows, newest first, for the batch fetch.
func (t *appTranscript) byIDs(ids []string) []appMessage {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	var out []appMessage
	for _, m := range t.snapshot() {
		if want[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

func newAppID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("msg-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// isAppPath reports whether a request belongs to the Ceraa app surface
// rather than the Telegram Mini App.
func isAppPath(path string) bool {
	return strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/api/auth/") || path == "/ws"
}

// appAuthorized checks the bearer token. The comparison is constant time and
// an empty configured token refuses everyone: an unset token disables the
// surface, it does not open it.
func (s *Server) appAuthorized(r *http.Request) bool {
	if s.cfg.AppToken == "" {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.AppToken)) == 1
}

// appAuthProof reports whether the caller has proved it is the owner: the
// existing app bearer, a minted Mini App session for the owner, or fresh
// owner initData. The configured token is only ever handed back to a caller
// carrying one of those proofs. Knowing the tunnel URL is not proof.
func (s *Server) appAuthProof(r *http.Request) bool {
	if s.appAuthorized(r) {
		return true
	}
	parts := strings.SplitN(strings.TrimSpace(r.Header.Get("Authorization")), " ", 2)
	if len(parts) != 2 {
		return false
	}
	value := strings.TrimSpace(parts[1])
	switch strings.ToLower(parts[0]) {
	case "ceraa":
		user, ok := s.sessionUser(value)
		return ok && s.cfg.AllowID > 0 && user.ID == s.cfg.AllowID
	case "tma":
		user, err := Verify(value, s.cfg.Token, initDataBootstrap, time.Now())
		if err != nil || s.cfg.AllowID <= 0 || user.ID != s.cfg.AllowID {
			return false
		}
		// The payload is spent here exactly as on the dashboard: one
		// payload mints one session, and a replay after the mint window
		// cannot trade a captured payload for the app token.
		_, ok := s.claimSession(user, value)
		return ok
	}
	return false
}

// refuseAppAuth records one app credential failure for this caller and
// answers it. The budget is consulted only here, on the failure path, so
// flooding refusals can never lock out the owner presenting the real
// token or pairing code; once the per-address budget is spent, further
// failures are 429s.
func (s *Server) refuseAppAuth(w http.ResponseWriter, r *http.Request) {
	if s.recordAppAuthFailure(r) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many tries just now. Wait a moment and try again.", http.StatusTooManyRequests)
		return
	}
	http.Error(w, "This dashboard is locked. Open it again from the Ceraa Telegram bot.", http.StatusUnauthorized)
}

// appGate is the bearer check every app data endpoint shares, with the
// same failure accounting as the auth endpoints: guessing the token
// against /v1/messages is charged exactly like guessing it against the
// pairing endpoint, and a valid token is never refused by the budget.
func (s *Server) appGate(w http.ResponseWriter, r *http.Request) bool {
	if s.appAuthorized(r) {
		return true
	}
	s.refuseAppAuth(w, r)
	return false
}

// handleAppOTPSend accepts any address and sends nothing. There is no mail
// channel behind this surface, so no code is minted here: pairing is the
// owner entering the configured app token as the code, or presenting owner
// proof. The generic success keeps the app flow moving without confirming
// anything about the address.
func (s *Server) handleAppOTPSend(w http.ResponseWriter, r *http.Request) {
	// Unauthenticated and answerable by design, so it is charged to the
	// caller's budget: flooding it earns 429s, and because a valid
	// credential bypasses the budget everywhere else, that flood cannot
	// lock the owner out of pairing.
	if s.recordAppAuthFailure(r) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many tries just now. Wait a moment and try again.", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Email string `json:"email"`
		Type  string `json:"type"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	writeJSON(w, map[string]any{"success": true})
}

// handleAppOTPVerify is the app login. The code must be the configured app
// token itself, entered by the owner as a pairing code, or the caller must
// already carry owner proof. Any other code is refused and counted against
// the rate limit; the token is never handed to an unauthenticated caller.
func (s *Server) handleAppOTPVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
		OTP   string `json:"otp"`
		Code  string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	code := strings.TrimSpace(req.OTP)
	if code == "" {
		code = strings.TrimSpace(req.Code)
	}
	paired := s.cfg.AppToken != "" &&
		subtle.ConstantTimeCompare([]byte(code), []byte(s.cfg.AppToken)) == 1
	if !paired && !s.appAuthProof(r) {
		s.refuseAppAuth(w, r)
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		email = "owner@ceraa.local"
	}
	writeJSON(w, map[string]any{
		"session": "ceraa-app",
		"token":   s.cfg.AppToken,
		"user":    map[string]any{"id": "ceraa", "email": email, "name": "Ceraa"},
	})
}

// handleAppUser answers the profile call. The app shows the name, so it is the
// product name rather than a person's.
func (s *Server) handleAppUser(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	writeJSON(w, map[string]any{"id": "ceraa", "email": "owner@ceraa.local", "name": "Ceraa"})
}

// handleAppToken refreshes the app's credential for a caller that already
// proved it is the owner. An unauthenticated caller gets a refusal, never
// the token: this endpoint was the P0-1 leak, handing the configured token
// to anyone who knew the tunnel URL.
func (s *Server) handleAppToken(w http.ResponseWriter, r *http.Request) {
	if !s.appAuthProof(r) {
		s.refuseAppAuth(w, r)
		return
	}
	writeJSON(w, map[string]any{"token": s.cfg.AppToken, "expires_in": 31536000})
}

// handleAppMessages is the one POST the chat uses: a batch fetch when the body
// names message ids, a send otherwise.
func (s *Server) handleAppMessages(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	var req struct {
		MessageIDs      []string        `json:"messageIds"`
		ThreadID        string          `json:"threadId"`
		ClientMessageID string          `json:"clientMessageId"`
		Message         string          `json:"message"`
		MessageType     string          `json:"messageType"`
		Content         json.RawMessage `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if len(req.MessageIDs) > 0 {
		rows := s.app.byIDs(req.MessageIDs)
		writeJSON(w, appMessagesEnvelope{ObjectType: "list", Data: rows, Total: len(rows)})
		return
	}
	text := strings.TrimSpace(req.Message)
	if text == "" {
		var content struct {
			Text string `json:"text"`
		}
		if len(req.Content) > 0 && json.Unmarshal(req.Content, &content) == nil {
			text = strings.TrimSpace(content.Text)
		}
	}
	if text == "" {
		http.Error(w, "Write something first, then send it.", http.StatusBadRequest)
		return
	}
	if !s.running.CompareAndSwap(false, true) {
		http.Error(w, "I am already working on something. Wait for it to finish, or stop it first.", http.StatusConflict)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	body, _ := json.Marshal(map[string]string{"text": text})
	id := newAppID()
	s.app.append(appMessage{
		ID: id, ConversationID: s.cfg.SessionID, ThreadID: appThreadID,
		Cursor: now, Role: "user", State: "done", IsFinal: true,
		ClientMessageID: req.ClientMessageID, Body: body, CreatedAt: now, UpdatedAt: now,
	})
	replyID := newAppID()
	s.app.append(appMessage{
		ID: replyID, ConversationID: s.cfg.SessionID, ThreadID: appThreadID,
		Cursor: time.Now().UTC().Format(time.RFC3339Nano), Role: "assistant",
		State: "streaming", IsFinal: false, Body: json.RawMessage(`{"text":""}`),
		CreatedAt: now, UpdatedAt: now,
	})
	go s.runAppTurn(text, replyID)
	writeJSON(w, appSendMessageResponse{
		MessageID: id, ThreadID: appThreadID,
		ClientMessageID: req.ClientMessageID, CreatedAt: now,
	})
}

// handleAppMessagesSync is the transcript pull: the app pages through it and
// reconciles by id.
func (s *Server) handleAppMessagesSync(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	rows := s.app.snapshot()
	writeJSON(w, appMessagesEnvelope{ObjectType: "list", Data: rows, Total: len(rows)})
}

// handleAppUpload stores an attachment under the files directory and answers
// with where it landed. Unknown shapes from the app are stored as-is.
func (s *Server) handleAppUpload(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	if s.cfg.FilesDir == "" {
		http.Error(w, "File uploads are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "That upload did not make sense, so nothing changed. Send the file again.", http.StatusBadRequest)
		return
	}
	saved := make([]map[string]any, 0, 4)
	for _, headers := range r.MultipartForm.File {
		for _, h := range headers {
			src, err := h.Open()
			if err != nil {
				continue
			}
			name := filepath.Base(h.Filename)
			dest := filepath.Join(s.cfg.FilesDir, fmt.Sprintf("%s-%s", newAppID()[:8], name))
			out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err == nil {
				_, err = io.Copy(out, io.LimitReader(src, 32<<20))
				_ = out.Close()
			}
			_ = src.Close()
			if err != nil {
				continue
			}
			saved = append(saved, map[string]any{"url": "/v1/files/" + filepath.Base(dest), "name": name})
		}
	}
	writeJSON(w, saved)
}

// runAppTurn drives one prompt and folds the content deltas into the assistant
// row. It owns the running gate the caller has already taken.
func (s *Server) runAppTurn(text, replyID string) {
	ctx, cancel := context.WithCancel(context.Background())
	s.stopMu.Lock()
	s.stop = cancel
	s.stopMu.Unlock()
	defer func() {
		cancel()
		s.stopMu.Lock()
		s.stop = nil
		s.stopMu.Unlock()
		s.running.Store(false)
	}()

	var events <-chan event.Event
	if s.cfg.Bus != nil {
		events = s.cfg.Bus.Subscribe(s.cfg.SessionID, 64)
		defer s.cfg.Bus.Unsubscribe(s.cfg.SessionID, events)
	}

	done := make(chan error, 1)
	go func() { done <- s.cfg.Prompt(ctx, text) }()

	var reply strings.Builder
	finish := func(failed bool) {
		state := "done"
		if failed {
			state = "failed"
		}
		s.app.update(replyID, func(m *appMessage) {
			body, _ := json.Marshal(map[string]string{"text": reply.String()})
			m.Body = body
			m.State = state
			m.IsFinal = true
		})
	}
	// The prompt can return before the last queued events are read, so the
	// buffered deltas are drained before the row is finalized.
	drain := func() {
		for {
			select {
			case e, ok := <-events:
				if !ok {
					return
				}
				if e.Type == event.TypeContent {
					if delta, ok := e.Data["delta"].(string); ok {
						reply.WriteString(delta)
					}
				}
			default:
				return
			}
		}
	}
	for {
		select {
		case e, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			switch e.Type {
			case event.TypeContent:
				if delta, ok := e.Data["delta"].(string); ok {
					reply.WriteString(delta)
				}
			case event.TypeComplete:
				finish(false)
				return
			case event.TypeError:
				finish(true)
				return
			}
		case err := <-done:
			drain()
			finish(err != nil)
			return
		case <-time.After(30 * time.Minute):
			finish(true)
			return
		}
	}
}
