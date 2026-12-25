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
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	MessageID       string           `json:"messageId"`
	ThreadID        string           `json:"threadId"`
	ClientMessageID string           `json:"clientMessageId"`
	CreatedAt       string           `json:"createdAt"`
	IsDuplicate     bool             `json:"isDuplicate"`
	AcceptedMessage *appTypedMessage `json:"acceptedMessage,omitempty"`
}

// appTypedMessage mirrors TypedMessageDto, the row shape the app chat
// repository deserializes from GET /v2/messages and POST /v2/messages/batch.
// Nullable DTO fields are pointers so an absent value is JSON null, which is
// what the serializer expects, rather than an invented empty string.
type appTypedMessage struct {
	ID                     string           `json:"id"`
	ThreadID               *string          `json:"threadId"`
	Role                   string           `json:"role"`
	Channel                *string          `json:"channel"`
	CreatedAt              string           `json:"createdAt"`
	UpdatedAt              *string          `json:"updatedAt"`
	DisplayDeleted         bool             `json:"displayDeleted"`
	Cursor                 *string          `json:"cursor"`
	ClientMessageID        *string          `json:"clientMessageId"`
	OriginClientMessageID  *string          `json:"originClientMessageId"`
	OriginClientMessageIDs []string         `json:"originClientMessageIds"`
	OriginTriggerType      *string          `json:"originTriggerType"`
	OriginTriggerSource    *string          `json:"originTriggerSource"`
	ReplyTo                json.RawMessage  `json:"replyTo"`
	Messages               []appMessagePart `json:"messages"`
	Reactions              json.RawMessage  `json:"reactions"`
	IsFinal                *bool            `json:"isFinal"`
	State                  *string          `json:"state"`
	TaskExtraInfo          json.RawMessage  `json:"taskExtraInfo"`
}

// appMessagePart is one entry of TypedMessageDto.messages. The app custom
// serializer reads messageType and a content object; a text part carries
// content.text and a file part carries the file fields in content.
type appMessagePart struct {
	MessageType string          `json:"messageType"`
	Content     json.RawMessage `json:"content"`
}

// appMessagesV2Envelope is MessagesV2Envelope: the paged history response.
type appMessagesV2Envelope struct {
	ObjectType string            `json:"objectType"`
	Data       []appTypedMessage `json:"data"`
	Total      *int              `json:"total"`
	HasMore    bool              `json:"hasMore"`
	NextCursor *string           `json:"nextCursor"`
}

// appBatchMessagesV2Response is BatchMessagesResponseV2. Missing names the
// requested ids the transcript no longer holds, so the app can drop its
// local rows instead of asking forever.
type appBatchMessagesV2Response struct {
	ObjectType string            `json:"objectType"`
	Data       []appTypedMessage `json:"data"`
	Missing    []string          `json:"missing"`
}

// appAttachment is an AttachmentRefDto from a send, plus the alternate field
// names the upload response uses, so a reference the app built from either
// shape resolves to the same stored file.
type appAttachment struct {
	Type        string `json:"type,omitempty"`
	StoragePath string `json:"storagePath,omitempty"`
	Path        string `json:"path,omitempty"`
	URL         string `json:"url,omitempty"`
	DownloadURL string `json:"downloadUrl,omitempty"`
	ID          string `json:"id,omitempty"`
	FileID      string `json:"fileId,omitempty"`
	Filename    string `json:"filename,omitempty"`
	FileName    string `json:"fileName,omitempty"`
	Name        string `json:"name,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        int64  `json:"size,omitempty"`
	DurationMs  *int   `json:"durationMs,omitempty"`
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
	return strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/v2/") ||
		strings.HasPrefix(path, "/api/auth/") || path == "/ws"
}

// appAuthorized checks the bearer token. The comparison is constant time and
// an empty configured token refuses everyone: an unset token disables the
// surface, it does not open it.
func (s *Server) appAuthorized(r *http.Request) bool {
	if s.currentAppToken() == "" {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.currentAppToken())) == 1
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
	paired := s.currentAppToken() != "" &&
		subtle.ConstantTimeCompare([]byte(code), []byte(s.currentAppToken())) == 1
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
		"token":   s.currentAppToken(),
		"user":    map[string]any{"id": "ceraa", "email": email, "name": "Ceraa"},
	})
}

// handleAppUser answers the profile call. Two app callers deserialize this
// one path as different DTOs with disjoint fields: ProfileDto
// (preferredName, avatarUrl, occupation, gender, createdAt, updatedAt,
// defaultAgent) and UserMeResponse (onboarding, pricingStatus, account,
// profile). One merged object carries both sets, plus the legacy
// id/email/name keys. Values are honest for a single-operator install:
// onboarding is finished because pairing already happened, no plan selection
// is pending because there is no billing, and no personal profile fields are
// invented.
func (s *Server) handleAppUser(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	writeJSON(w, map[string]any{
		"id": "ceraa", "email": "owner@ceraa.local", "name": "Ceraa",
		"preferredName": "", "avatarUrl": nil, "occupation": "", "gender": "",
		"createdAt": nil, "updatedAt": nil,
		"defaultAgent": map[string]any{
			"agentName": "Ceraa", "agentEmoji": nil, "agentStyle": nil,
			"aboutMe": nil, "aboutMeUpdatedAt": nil, "agentCharacter": nil,
			"userFacts": nil, "agentAvatarUrl": nil, "avatarStates": nil,
			"skillsCount": nil, "automationsCount": nil,
			"connectorsCount": nil, "channelsCount": nil,
		},
		"onboarding":    map[string]any{"finished": true},
		"pricingStatus": map[string]any{"needsPlanSelection": false},
		"account": map[string]any{
			"identifier": "ceraa", "email": "owner@ceraa.local", "membershipSlug": nil,
		},
		"profile": map[string]any{"preferredName": ""},
	})
}

// handleAppFeatureFlags serves GET /v1/feature-flags in the
// FeatureFlagsResponse shape: success plus data.items of
// {key, valueType, value}, where the app store only honours boolean items.
// Values are static and honest about what this harness backs: ongoing (the
// goals surface) is on; voice, brief, invitations, avatar generation,
// sharing, deletion writes and the rest stay off until their endpoints
// exist, so the app gates those screens instead of erroring inside them.
// Billing and promotions are off by design and named explicitly.
func (s *Server) handleAppFeatureFlags(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	flags := []struct {
		key string
		on  bool
	}{
		{"ongoing_enabled_v2", true},
		{"goals_enabled", true},
		{"billing_enabled", false},
		{"promotions_enabled", false},
		{"voice_android_recording_enabled", false},
		{"today_page_v3_enabled", false},
		{"today_ideas_enabled", false},
		{"invitation_entry_enabled", false},
		{"agent_custom_avatar_entry_enabled", false},
		{"profile_character_choice_enabled", false},
		{"chat_bubble_experience_enabled", false},
		{"task_tool_activity_message_enabled", false},
		{"chat_message_share_entry_enabled", false},
		{"message_deletion_write_enabled", false},
	}
	items := make([]map[string]any, 0, len(flags))
	for _, f := range flags {
		items = append(items, map[string]any{
			"key": f.key, "valueType": "boolean", "value": f.on,
		})
	}
	writeJSON(w, map[string]any{
		"success": true,
		"data":    map[string]any{"items": items},
	})
}

// handleAppConfig serves GET /v1/config in the AppConfigResponse shape.
// Every field is optional in the DTO; the values are the honest static set
// for this harness: no bundled avatars or characters, no in-chat feedback
// endpoint, no voice, and the real 32 MB upload cap as the image limit.
func (s *Server) handleAppConfig(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	writeJSON(w, map[string]any{
		"defaultAvatars":            []any{},
		"defaultAvatarGroups":       []any{},
		"defaultAvatarStatesGroups": []any{},
		"characters":                []any{},
		"canSubmitFeedbackInChat":   false,
		"inputPlaceholderByPage":    nil,
		"feedExtraHeaders":          map[string]any{},
		"voiceMessageMaxDurationMs": nil,
		"chatImageMaxBytes":         32 << 20,
		"settingsCapabilities":      nil,
		"support":                   nil,
		"mcpSetupGuide":             map[string]any{"enabled": false, "content": []any{}},
	})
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
	writeJSON(w, map[string]any{"token": s.currentAppToken(), "expires_in": 31536000})
}

// isStoredAppFileName reports whether a name has the shape this surface
// mints for uploads: eight hex characters, a dash, then the original name.
// The transcript file shares FilesDir with uploads, so both the download
// route and attachment resolution refuse anything else by construction.
func isStoredAppFileName(name string) bool {
	if len(name) < 10 || name[8] != '-' {
		return false
	}
	for _, c := range name[:8] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func strPtr(v string) *string { return &v }

// appCursor is the opaque paging token for one row: creation time plus id,
// so it stays unique and time ordered even when two rows share a timestamp.
func appCursor(m appMessage) string {
	at := m.CreatedAt
	if at == "" {
		at = m.Cursor
	}
	return at + "|" + m.ID
}

// appBodyParts unpacks a stored row body. Rows written before attachments
// existed carry only text; both shapes read the same way.
func appBodyParts(m appMessage) (string, []appAttachment) {
	var body struct {
		Text        string          `json:"text"`
		Attachments []appAttachment `json:"attachments"`
	}
	_ = json.Unmarshal(m.Body, &body)
	return body.Text, body.Attachments
}

// toTypedMessage converts one stored row to the TypedMessageDto shape: a
// text part first, then one file part per attachment, in the content fields
// the app file-part parser reads.
func toTypedMessage(m appMessage) appTypedMessage {
	text, attachments := appBodyParts(m)
	textContent, _ := json.Marshal(map[string]string{"text": text})
	parts := []appMessagePart{{MessageType: "text", Content: textContent}}
	for _, a := range attachments {
		stored := filepath.Base(firstNonEmpty(a.StoragePath, a.Path, a.URL, a.DownloadURL, a.ID, a.FileID))
		content, _ := json.Marshal(map[string]any{
			"id": stored, "filename": a.Filename, "mimeType": a.MimeType,
			"size": a.Size, "downloadUrl": "/v1/files/" + stored,
			"url": "/v1/files/" + stored, "summary": nil, "title": nil,
			"versionId": "1", "businessType": nil,
		})
		parts = append(parts, appMessagePart{MessageType: "file", Content: content})
	}
	threadID := m.ThreadID
	if threadID == "" {
		threadID = appThreadID
	}
	isFinal := m.IsFinal
	state := m.State
	out := appTypedMessage{
		ID: m.ID, ThreadID: &threadID, Role: m.Role, CreatedAt: m.CreatedAt,
		DisplayDeleted: false, Cursor: strPtr(appCursor(m)),
		OriginClientMessageIDs: []string{}, Messages: parts,
		IsFinal: &isFinal, State: &state,
	}
	if m.UpdatedAt != "" {
		out.UpdatedAt = strPtr(m.UpdatedAt)
	}
	if m.ClientMessageID != "" {
		out.ClientMessageID = strPtr(m.ClientMessageID)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// resolveAppAttachment maps one send attachment reference to a file this
// surface stored earlier. Only the base name is honoured and the result must
// sit inside FilesDir and exist: a reference to anything else is refused by
// the caller rather than silently dropped, so an attachment the model never
// sees cannot look sent. The returned attachment is normalized for storage
// in the transcript row, and the path is the host path handed to the prompt.
func (s *Server) resolveAppAttachment(a appAttachment) (appAttachment, string, bool) {
	if s.cfg.FilesDir == "" {
		return a, "", false
	}
	ref := firstNonEmpty(a.StoragePath, a.Path, a.URL, a.DownloadURL, a.ID, a.FileID)
	if ref == "" {
		return a, "", false
	}
	// A reference may arrive as a full URL on the configured host; only its
	// final segment names a stored file here.
	if i := strings.Index(ref, "://"); i >= 0 {
		if j := strings.Index(ref[i+3:], "/"); j >= 0 {
			ref = ref[i+3+j:]
		}
	}
	name := filepath.Base(strings.SplitN(ref, "?", 2)[0])
	if !isStoredAppFileName(name) || strings.ContainsRune(name, filepath.Separator) {
		return a, "", false
	}
	dest := filepath.Join(s.cfg.FilesDir, name)
	info, err := os.Stat(dest)
	if err != nil || info.IsDir() {
		return a, "", false
	}
	a.StoragePath = "/v1/files/" + name
	a.Path = a.StoragePath
	a.URL = a.StoragePath
	a.DownloadURL = a.StoragePath
	a.ID = name
	a.FileID = name
	a.Filename = firstNonEmpty(a.Filename, a.FileName, a.Name, name)
	a.FileName = ""
	a.Name = ""
	if a.MimeType == "" {
		a.MimeType = mime.TypeByExtension(filepath.Ext(name))
	}
	if a.MimeType == "" {
		a.MimeType = "application/octet-stream"
	}
	if a.Size == 0 {
		a.Size = info.Size()
	}
	if a.Type == "" {
		a.Type = "file"
		if strings.HasPrefix(a.MimeType, "image/") {
			a.Type = "image"
		}
	}
	abs, err := filepath.Abs(dest)
	if err != nil {
		abs = dest
	}
	return a, abs, true
}

// cursorIndex finds the row a paging cursor names, accepting the composite
// cursor this surface mints, a bare message id, or a bare timestamp.
func cursorIndex(rows []appMessage, cursor string) int {
	for i, m := range rows {
		if cursor == appCursor(m) || cursor == m.ID || cursor == m.Cursor || cursor == m.CreatedAt {
			return i
		}
	}
	return -1
}

// handleAppMessagesV2 is GET /v2/messages, the history sync the app chat
// repository actually calls. Rows are newest first, matching the v1 sync.
// limit caps the page (default 100, at most the kept transcript); before
// returns rows older than the named cursor and after returns rows newer
// than it. An unknown cursor, for example one whose row aged out of the
// kept transcript, ends the walk with an empty page instead of an error
// screen. hasMore and nextCursor describe the page just returned.
func (s *Server) handleAppMessagesV2(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
			return
		}
		limit = n
	}
	if limit > maxAppMessages {
		limit = maxAppMessages
	}
	rows := s.app.snapshot()
	if before := strings.TrimSpace(r.URL.Query().Get("before")); before != "" {
		if i := cursorIndex(rows, before); i >= 0 {
			rows = rows[i+1:]
		} else {
			rows = nil
		}
	}
	if after := strings.TrimSpace(r.URL.Query().Get("after")); after != "" {
		if i := cursorIndex(rows, after); i >= 0 {
			rows = rows[:i]
		} else {
			rows = nil
		}
	}
	total := len(rows)
	hasMore := total > limit
	if hasMore {
		rows = rows[:limit]
	}
	data := make([]appTypedMessage, 0, len(rows))
	for _, m := range rows {
		data = append(data, toTypedMessage(m))
	}
	var nextCursor *string
	if hasMore && len(rows) > 0 {
		nextCursor = strPtr(appCursor(rows[len(rows)-1]))
	}
	writeJSON(w, appMessagesV2Envelope{
		ObjectType: "list", Data: data, Total: &total,
		HasMore: hasMore, NextCursor: nextCursor,
	})
}

// handleAppMessagesBatchV2 is POST /v2/messages/batch: the named rows in
// request order, plus the ids the transcript no longer holds.
func (s *Server) handleAppMessagesBatchV2(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	var req struct {
		MessageIDs []string `json:"messageIds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if len(req.MessageIDs) > maxAppMessages {
		req.MessageIDs = req.MessageIDs[:maxAppMessages]
	}
	byID := make(map[string]appMessage)
	for _, m := range s.app.snapshot() {
		byID[m.ID] = m
	}
	data := make([]appTypedMessage, 0, len(req.MessageIDs))
	missing := make([]string, 0)
	seen := make(map[string]bool, len(req.MessageIDs))
	for _, id := range req.MessageIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if m, ok := byID[id]; ok {
			data = append(data, toTypedMessage(m))
		} else {
			missing = append(missing, id)
		}
	}
	writeJSON(w, appBatchMessagesV2Response{ObjectType: "list", Data: data, Missing: missing})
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
		Attachments     []appAttachment `json:"attachments"`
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
	if text == "" && len(req.Content) > 0 {
		// SendMessageRequest.content is a plain string in the app DTO; an
		// object carrying text is accepted too, for older senders.
		var asString string
		if json.Unmarshal(req.Content, &asString) == nil {
			text = strings.TrimSpace(asString)
		} else {
			var content struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(req.Content, &content) == nil {
				text = strings.TrimSpace(content.Text)
			}
		}
	}
	if len(req.Attachments) > 10 {
		http.Error(w, "That is too many attachments for one message. Send fewer files at a time.", http.StatusBadRequest)
		return
	}
	// Attachments resolve before anything is stored or run. A reference this
	// surface cannot find refuses the whole send, so a file the model never
	// sees cannot look delivered.
	attachments := make([]appAttachment, 0, len(req.Attachments))
	paths := make([]string, 0, len(req.Attachments))
	for _, a := range req.Attachments {
		resolved, path, ok := s.resolveAppAttachment(a)
		if !ok {
			http.Error(w, "One of those attachments is not on this host, so nothing was sent. Upload it again and retry.", http.StatusBadRequest)
			return
		}
		attachments = append(attachments, resolved)
		paths = append(paths, path)
	}
	if text == "" && len(attachments) == 0 {
		http.Error(w, "Write something first, then send it.", http.StatusBadRequest)
		return
	}
	if !s.running.CompareAndSwap(false, true) {
		http.Error(w, "I am already working on something. Wait for it to finish, or stop it first.", http.StatusConflict)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	bodyMap := map[string]any{"text": text}
	if len(attachments) > 0 {
		bodyMap["attachments"] = attachments
	}
	body, _ := json.Marshal(bodyMap)
	id := newAppID()
	userRow := appMessage{
		ID: id, ConversationID: s.cfg.SessionID, ThreadID: appThreadID,
		Cursor: now, Role: "user", State: "done", IsFinal: true,
		ClientMessageID: req.ClientMessageID, Body: body, CreatedAt: now, UpdatedAt: now,
	}
	s.app.append(userRow)
	replyID := newAppID()
	s.app.append(appMessage{
		ID: replyID, ConversationID: s.cfg.SessionID, ThreadID: appThreadID,
		Cursor: time.Now().UTC().Format(time.RFC3339Nano), Role: "assistant",
		State: "streaming", IsFinal: false, Body: json.RawMessage(`{"text":""}`),
		CreatedAt: now, UpdatedAt: now,
	})
	// The prompt path is text only, so attachments ride as host paths the
	// agent reads with its file tools. The transcript keeps the original
	// text and the attachment references, not this block.
	prompt := text
	if len(attachments) > 0 {
		var b strings.Builder
		b.WriteString(prompt)
		if prompt != "" {
			b.WriteString("\n\n")
		}
		b.WriteString("[Attached files saved on this host. Read them before answering:\n")
		for i, a := range attachments {
			fmt.Fprintf(&b, "- %s (%s, %d bytes): %s\n", a.Filename, a.MimeType, a.Size, paths[i])
		}
		b.WriteString("]")
		prompt = b.String()
	}
	go s.runAppTurn(prompt, replyID)
	accepted := toTypedMessage(userRow)
	writeJSON(w, appSendMessageResponse{
		MessageID: id, ThreadID: appThreadID,
		ClientMessageID: req.ClientMessageID, CreatedAt: now,
		AcceptedMessage: &accepted,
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

// handleAppUpload stores one attachment under the files directory and
// answers in the shape both app upload DTOs deserialize:
// FileUploadResponse{file: UploadedFileDto} and
// CanonicalFileUploadResponse{file: CanonicalUploadedFile}. The two file
// objects share id, fileRef, url, filename, mimeType, size and type; the
// merged object also carries path, versionId, downloadUrl and previewUrl,
// so either caller finds every field it requires. The stored name is the
// file id, and path/url name the bearer gated download route below, which
// is also the reference a later send resolves back to this file.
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
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	// Field order is deterministic so a request carrying extra parts still
	// stores the same file every time. The app sends one file per upload;
	// the response shape has room for exactly one.
	fields := make([]string, 0, len(r.MultipartForm.File))
	for field := range r.MultipartForm.File {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		for _, h := range r.MultipartForm.File[field] {
			src, err := h.Open()
			if err != nil {
				continue
			}
			name := filepath.Base(h.Filename)
			if name == "" || name == "." || name == ".." {
				_ = src.Close()
				continue
			}
			if err := os.MkdirAll(s.cfg.FilesDir, 0o700); err != nil {
				_ = src.Close()
				http.Error(w, "File uploads are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
				return
			}
			stored := fmt.Sprintf("%s-%s", newAppID()[:8], name)
			dest := filepath.Join(s.cfg.FilesDir, stored)
			out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			var size int64
			if err == nil {
				size, err = io.Copy(out, io.LimitReader(src, (32<<20)+1))
				_ = out.Close()
			}
			_ = src.Close()
			if err != nil {
				_ = os.Remove(dest)
				continue
			}
			if size > 32<<20 {
				_ = os.Remove(dest)
				http.Error(w, "That file is too large to send here. Send a file under 32 MB.", http.StatusRequestEntityTooLarge)
				return
			}
			mimeType := h.Header.Get("Content-Type")
			if mimeType == "" || mimeType == "application/octet-stream" {
				if byExt := mime.TypeByExtension(filepath.Ext(name)); byExt != "" {
					mimeType = byExt
				}
			}
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			fileType := "file"
			if strings.HasPrefix(mimeType, "image/") {
				fileType = "image"
			}
			url := "/v1/files/" + stored
			writeJSON(w, map[string]any{"file": map[string]any{
				"fileRef":     map[string]any{"fileId": stored, "versionId": "1"},
				"id":          stored,
				"versionId":   "1",
				"path":        url,
				"url":         url,
				"downloadUrl": url,
				"previewUrl":  url,
				"filename":    name,
				"mimeType":    mimeType,
				"size":        size,
				"type":        fileType,
				"durationMs":  nil,
				"waveform":    nil,
				"width":       nil,
				"height":      nil,
				"voice":       nil,
				"source":      "upload",
			}})
			return
		}
	}
	http.Error(w, "That upload did not include a file, so nothing changed. Send the file again.", http.StatusBadRequest)
}

// handleAppFileDownload serves one stored upload back to the app. Bearer
// gated like every app data route, and the name must be a bare stored file
// name inside FilesDir: uploads must not become a way to read the host.
func (s *Server) handleAppFileDownload(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	name := r.PathValue("name")
	if !isStoredAppFileName(name) || name != filepath.Base(name) || strings.ContainsRune(name, filepath.Separator) {
		http.NotFound(w, r)
		return
	}
	dest := filepath.Join(s.cfg.FilesDir, name)
	f, err := os.Open(dest)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Disposition", "inline; filename=\""+name+"\"")
	http.ServeContent(w, r, name, info.ModTime(), f)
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
