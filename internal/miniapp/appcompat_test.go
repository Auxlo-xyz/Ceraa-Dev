package miniapp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ceraa/harness/event"
)

func appTestServer(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	if cfg.SessionID == "" {
		cfg.SessionID = "web"
	}
	cfg.FilesDir = t.TempDir()
	ts := httptest.NewServer(New(cfg).Handler())
	t.Cleanup(ts.Close)
	return ts
}

func appDo(t *testing.T, method, url, token, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// An unset or wrong token is refused: the surface is closed, not open, when
// the credential does not match.
func TestAppMessagesRequireTheBearerToken(t *testing.T) {
	ts := appTestServer(t, Config{AppToken: "tok"})
	for _, token := range []string{"", "wrong"} {
		res := appDo(t, http.MethodGet, ts.URL+"/v1/messages", token, "")
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token %q: status = %d, want 401", token, res.StatusCode)
		}
	}
}

// The send path runs the prompt and streams the reply into the transcript,
// which the sync path then serves back in the app's envelope.
func TestAppSendRunsThePromptAndSyncsTheReply(t *testing.T) {
	bus := event.New()
	prompts := make(chan string, 1)
	ts := appTestServer(t, Config{
		AppToken: "tok",
		Bus:      bus,
		Prompt: func(ctx context.Context, text string) error {
			prompts <- text
			bus.Publish(event.Event{Type: event.TypeContent, SessionID: "web", Data: map[string]any{"delta": "hello "}})
			bus.Publish(event.Event{Type: event.TypeContent, SessionID: "web", Data: map[string]any{"delta": "from ceraa"}})
			bus.Publish(event.Event{Type: event.TypeComplete, SessionID: "web", Data: map[string]any{}})
			return nil
		},
	})

	res := appDo(t, http.MethodPost, ts.URL+"/v1/messages", "tok", `{"threadId":"main","clientMessageId":"cm-1","message":"hi there"}`)
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("send status = %d, want 200", res.StatusCode)
	}
	var sent appSendMessageResponse
	if err := json.NewDecoder(res.Body).Decode(&sent); err != nil {
		t.Fatal(err)
	}
	if sent.ClientMessageID != "cm-1" || sent.MessageID == "" || sent.ThreadID != appThreadID {
		t.Fatalf("send response = %+v", sent)
	}

	select {
	case text := <-prompts:
		if text != "hi there" {
			t.Fatalf("prompt text = %q, want %q", text, "hi there")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("prompt was never called")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		res := appDo(t, http.MethodGet, ts.URL+"/v1/messages", "tok", "")
		var env appMessagesEnvelope
		err := json.NewDecoder(res.Body).Decode(&env)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if env.ObjectType != "list" {
			t.Fatalf("objectType = %q, want list", env.ObjectType)
		}
		var user, assistant *appMessage
		for i := range env.Data {
			switch env.Data[i].Role {
			case "user":
				user = &env.Data[i]
			case "assistant":
				assistant = &env.Data[i]
			}
		}
		if user == nil {
			t.Fatal("user message missing from the envelope")
		}
		if assistant != nil && assistant.IsFinal {
			var body struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(assistant.Body, &body); err != nil {
				t.Fatal(err)
			}
			if body.Text != "hello from ceraa" {
				t.Fatalf("assistant text = %q, want %q", body.Text, "hello from ceraa")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("assistant reply never became final")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The batch fetch answers only the named ids.
func TestAppBatchFetchAnswersNamedMessages(t *testing.T) {
	ts := appTestServer(t, Config{AppToken: "tok", Prompt: func(context.Context, string) error { return nil }})
	res := appDo(t, http.MethodPost, ts.URL+"/v1/messages", "tok", `{"threadId":"main","clientMessageId":"cm-1","message":"one"}`)
	res.Body.Close()
	res = appDo(t, http.MethodPost, ts.URL+"/v1/messages", "tok", `{"threadId":"main","clientMessageId":"cm-2","message":"two"}`)
	res.Body.Close()

	res = appDo(t, http.MethodPost, ts.URL+"/v1/messages", "tok", `{"messageIds":["missing"]}`)
	var env appMessagesEnvelope
	if err := json.NewDecoder(res.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if len(env.Data) != 0 {
		t.Fatalf("batch fetch returned %d rows, want 0", len(env.Data))
	}
}

// P0-1 regression: knowing the tunnel URL must not hand out the token.
// Unauthenticated OTP verify and token refresh are refused and leak nothing.
func TestAppAuthEndpointsRefuseUnauthenticatedCallers(t *testing.T) {
	ts := appTestServer(t, Config{AppToken: "tok-secret"})
	for _, tc := range []struct{ path, body string }{
		{"/v1/account/otp/verify", `{"email":"a@b.c","otp":"000000"}`},
		{"/api/auth/sign-in/email-otp", `{"email":"a@b.c","otp":"000000"}`},
		{"/api/auth/token", `{}`},
	} {
		res := appDo(t, http.MethodPost, ts.URL+tc.path, "", tc.body)
		raw := make([]byte, 4096)
		n, _ := res.Body.Read(raw)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want 401", tc.path, res.StatusCode)
		}
		if strings.Contains(string(raw[:n]), "tok-secret") {
			t.Fatalf("%s leaked the configured token: %s", tc.path, raw[:n])
		}
	}
}

// The owner pairs by entering the configured token as the code, or by
// presenting the existing bearer or owner initData on refresh.
func TestAppAuthAcceptsOwnerProof(t *testing.T) {
	ts := appTestServer(t, Config{AppToken: "tok-secret", Token: "bot-token", AllowID: 42})

	res := appDo(t, http.MethodPost, ts.URL+"/v1/account/otp/verify", "", `{"email":"a@b.c","otp":"tok-secret"}`)
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || body.Token != "tok-secret" {
		t.Fatalf("pairing verify status = %d token = %q", res.StatusCode, body.Token)
	}

	res = appDo(t, http.MethodPost, ts.URL+"/api/auth/token", "tok-secret", `{}`)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("bearer refresh status = %d, want 200", res.StatusCode)
	}

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/token", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "tma "+initDataFor(t, "bot-token", 42, 0))
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("owner initData refresh status = %d, want 200", res.StatusCode)
	}

	// A non-owner initData is not proof.
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/auth/token", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "tma "+initDataFor(t, "bot-token", 99, 0))
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("non-owner initData status = %d, want 401", res.StatusCode)
	}
}

// Pairing-code guessing is rate limited per address, on the failure path
// only: further guesses are 429s, but the real code still pairs. A budget
// that also refused the correct code would let anyone who knows the
// tunnel URL lock the owner out by guessing badly on purpose. Guessing
// against a data endpoint is charged to the same budget.
func TestAppAuthRateLimitsGuessing(t *testing.T) {
	ts := appTestServer(t, Config{AppToken: "tok-secret"})
	for i := 0; i < appAuthFailureLimit; i++ {
		res := appDo(t, http.MethodPost, ts.URL+"/v1/account/otp/verify", "", `{"otp":"guess"}`)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("guess %d status = %d, want 401", i, res.StatusCode)
		}
	}
	res := appDo(t, http.MethodPost, ts.URL+"/v1/account/otp/verify", "", `{"otp":"guess"}`)
	res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("guess after limit status = %d, want 429", res.StatusCode)
	}
	res = appDo(t, http.MethodGet, ts.URL+"/v1/messages", "wrong", "")
	res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("data-endpoint guess after limit status = %d, want 429", res.StatusCode)
	}
	res = appDo(t, http.MethodPost, ts.URL+"/v1/account/otp/verify", "", `{"otp":"tok-secret"}`)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("correct code after guessing flood status = %d, want 200", res.StatusCode)
	}
	res = appDo(t, http.MethodGet, ts.URL+"/v1/messages", "tok-secret", "")
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("valid bearer after guessing flood status = %d, want 200", res.StatusCode)
	}
}

// seedAppRows builds a server whose transcript holds n rows, oldest first,
// so paging tests read exact pages without racing a run.
func seedAppRows(t *testing.T, n int) *httptest.Server {
	t.Helper()
	srv := New(Config{AppToken: "tok", SessionID: "web", FilesDir: t.TempDir()})
	for i := 1; i <= n; i++ {
		at := time.Date(2026, 12, 25, 0, i, 0, 0, time.UTC).Format(time.RFC3339Nano)
		body, _ := json.Marshal(map[string]string{"text": "row " + string(rune('0'+i))})
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		srv.app.append(appMessage{
			ID: "m" + string(rune('0'+i)), ConversationID: "web", ThreadID: appThreadID,
			Cursor: at, Role: role, State: "done", IsFinal: true,
			Body: body, CreatedAt: at, UpdatedAt: at,
		})
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func decodeV2(t *testing.T, res *http.Response) appMessagesV2Envelope {
	t.Helper()
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	var env appMessagesV2Envelope
	if err := json.NewDecoder(res.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	return env
}

// The v2 history sync serves TypedMessageDto rows newest first and pages by
// cursor in both directions, which is the exchange the app repository runs.
func TestAppMessagesV2SyncPagesByCursor(t *testing.T) {
	ts := seedAppRows(t, 5)

	env := decodeV2(t, appDo(t, http.MethodGet, ts.URL+"/v2/messages?limit=2", "tok", ""))
	if env.ObjectType != "list" || env.Total == nil || *env.Total != 5 || !env.HasMore || env.NextCursor == nil {
		t.Fatalf("first page envelope = %+v", env)
	}
	if len(env.Data) != 2 || env.Data[0].ID != "m5" || env.Data[1].ID != "m4" {
		t.Fatalf("first page ids = %+v", env.Data)
	}
	row := env.Data[0]
	if row.Role != "user" || row.ThreadID == nil || *row.ThreadID != appThreadID ||
		row.Cursor == nil || row.IsFinal == nil || !*row.IsFinal || row.State == nil || *row.State != "done" {
		t.Fatalf("typed row = %+v", row)
	}
	if len(row.Messages) != 1 || row.Messages[0].MessageType != "text" {
		t.Fatalf("typed row parts = %+v", row.Messages)
	}
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(row.Messages[0].Content, &content); err != nil || content.Text != "row 5" {
		t.Fatalf("text part = %q, err = %v", content.Text, err)
	}

	older := decodeV2(t, appDo(t, http.MethodGet, ts.URL+"/v2/messages?limit=2&before="+*env.NextCursor, "tok", ""))
	if len(older.Data) != 2 || older.Data[0].ID != "m3" || older.Data[1].ID != "m2" || !older.HasMore {
		t.Fatalf("older page = %+v", older.Data)
	}
	oldest := decodeV2(t, appDo(t, http.MethodGet, ts.URL+"/v2/messages?limit=2&before="+*older.NextCursor, "tok", ""))
	if len(oldest.Data) != 1 || oldest.Data[0].ID != "m1" || oldest.HasMore || oldest.NextCursor != nil {
		t.Fatalf("oldest page = %+v hasMore=%v", oldest.Data, oldest.HasMore)
	}

	m3Cursor := appCursor(appMessage{ID: "m3", CreatedAt: "2026-12-25T00:03:00Z"})
	newer := decodeV2(t, appDo(t, http.MethodGet, ts.URL+"/v2/messages?limit=10&after="+m3Cursor, "tok", ""))
	if len(newer.Data) != 2 || newer.Data[0].ID != "m5" || newer.Data[1].ID != "m4" || newer.HasMore {
		t.Fatalf("newer page = %+v", newer.Data)
	}

	// An unknown cursor ends the walk instead of erroring.
	empty := decodeV2(t, appDo(t, http.MethodGet, ts.URL+"/v2/messages?before=gone", "tok", ""))
	if len(empty.Data) != 0 || empty.HasMore {
		t.Fatalf("unknown cursor page = %+v", empty.Data)
	}
}

// The v2 batch fetch answers in request order and names the missing ids.
func TestAppMessagesBatchV2NamesMissing(t *testing.T) {
	ts := seedAppRows(t, 3)
	res := appDo(t, http.MethodPost, ts.URL+"/v2/messages/batch", "tok", `{"messageIds":["m2","gone","m3","m2"]}`)
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	var batch appBatchMessagesV2Response
	if err := json.NewDecoder(res.Body).Decode(&batch); err != nil {
		t.Fatal(err)
	}
	if batch.ObjectType != "list" || len(batch.Data) != 2 || batch.Data[0].ID != "m2" || batch.Data[1].ID != "m3" {
		t.Fatalf("batch data = %+v", batch.Data)
	}
	if len(batch.Missing) != 1 || batch.Missing[0] != "gone" {
		t.Fatalf("batch missing = %v", batch.Missing)
	}
}

// Every new app route needs the bearer, and with no token configured the
// whole app surface is a 404 rather than an open or half-open door.
func TestAppPhase0RoutesAuthAndUnconfigured404(t *testing.T) {
	ts := seedAppRows(t, 1)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/v2/messages", ""},
		{http.MethodPost, "/v2/messages/batch", `{"messageIds":[]}`},
		{http.MethodGet, "/v1/feature-flags", ""},
		{http.MethodGet, "/v1/config", ""},
		{http.MethodGet, "/v1/users/me", ""},
	} {
		res := appDo(t, tc.method, ts.URL+tc.path, "wrong", tc.body)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s with wrong token: status = %d, want 401", tc.method, tc.path, res.StatusCode)
		}
	}

	bare := appTestServer(t, Config{})
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/v2/messages", ""},
		{http.MethodPost, "/v2/messages/batch", `{"messageIds":[]}`},
		{http.MethodGet, "/v1/feature-flags", ""},
		{http.MethodGet, "/v1/config", ""},
		{http.MethodGet, "/v1/users/me", ""},
		{http.MethodGet, "/v1/messages", ""},
		{http.MethodPost, "/v1/messages", `{"message":"hi"}`},
	} {
		res := appDo(t, tc.method, bare.URL+tc.path, "tok", tc.body)
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("unconfigured %s %s: status = %d, want 404", tc.method, tc.path, res.StatusCode)
		}
	}
}

// Feature flags, config and profile answer in the app DTO shapes with the
// honest static values: ongoing on, billing and promotions off, no plan
// selection pending, onboarding finished.
func TestAppFlagsConfigAndProfileShapes(t *testing.T) {
	ts := seedAppRows(t, 0)

	res := appDo(t, http.MethodGet, ts.URL+"/v1/feature-flags", "tok", "")
	var flags struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				Key       string `json:"key"`
				ValueType string `json:"valueType"`
				Value     bool   `json:"value"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&flags); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if !flags.Success || len(flags.Data.Items) == 0 {
		t.Fatalf("flags = %+v", flags)
	}
	byKey := map[string]bool{}
	for _, item := range flags.Data.Items {
		if item.ValueType != "boolean" {
			t.Fatalf("flag %s valueType = %q, want boolean", item.Key, item.ValueType)
		}
		byKey[item.Key] = item.Value
	}
	if !byKey["ongoing_enabled_v2"] || byKey["billing_enabled"] || byKey["promotions_enabled"] ||
		byKey["voice_android_recording_enabled"] || byKey["invitation_entry_enabled"] {
		t.Fatalf("flag values = %v", byKey)
	}

	res = appDo(t, http.MethodGet, ts.URL+"/v1/config", "tok", "")
	var cfg map[string]any
	if err := json.NewDecoder(res.Body).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if cfg["canSubmitFeedbackInChat"] != false || cfg["chatImageMaxBytes"] != float64(32<<20) {
		t.Fatalf("config = %v", cfg)
	}
	for _, key := range []string{"defaultAvatars", "characters", "feedExtraHeaders", "mcpSetupGuide"} {
		if _, ok := cfg[key]; !ok {
			t.Fatalf("config missing %s: %v", key, cfg)
		}
	}

	res = appDo(t, http.MethodGet, ts.URL+"/v1/users/me", "tok", "")
	var me map[string]any
	if err := json.NewDecoder(res.Body).Decode(&me); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	// ProfileDto fields and UserMeResponse fields share the one object.
	for _, key := range []string{"preferredName", "avatarUrl", "occupation", "gender", "defaultAgent", "onboarding", "pricingStatus", "account", "profile"} {
		if _, ok := me[key]; !ok {
			t.Fatalf("users/me missing %s: %v", key, me)
		}
	}
	if onboarding, _ := me["onboarding"].(map[string]any); onboarding["finished"] != true {
		t.Fatalf("onboarding = %v", me["onboarding"])
	}
	if pricing, _ := me["pricingStatus"].(map[string]any); pricing["needsPlanSelection"] != false {
		t.Fatalf("pricingStatus = %v", me["pricingStatus"])
	}
	if agent, _ := me["defaultAgent"].(map[string]any); agent["agentName"] != "Ceraa" {
		t.Fatalf("defaultAgent = %v", me["defaultAgent"])
	}
}

// Upload answers in the app file shape, the stored file downloads back only
// with the bearer, and a send naming the upload puts its host path in the
// prompt and a file part in the synced row. A send naming a file this host
// does not hold is refused whole, never silently text only.
func TestAppUploadShapeDownloadAndAttachmentReachesPrompt(t *testing.T) {
	bus := event.New()
	prompts := make(chan string, 2)
	ts := appTestServer(t, Config{
		AppToken: "tok",
		Bus:      bus,
		Prompt: func(ctx context.Context, text string) error {
			prompts <- text
			bus.Publish(event.Event{Type: event.TypeContent, SessionID: "web", Data: map[string]any{"delta": "read it"}})
			bus.Publish(event.Event{Type: event.TypeComplete, SessionID: "web", Data: map[string]any{}})
			return nil
		},
	})

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, err := mw.CreateFormFile("file", "notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("attachment body")); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/files", &form)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var upload struct {
		File struct {
			FileRef struct {
				FileID    string `json:"fileId"`
				VersionID string `json:"versionId"`
			} `json:"fileRef"`
			ID          string `json:"id"`
			Path        string `json:"path"`
			URL         string `json:"url"`
			DownloadURL string `json:"downloadUrl"`
			Filename    string `json:"filename"`
			MimeType    string `json:"mimeType"`
			Size        int64  `json:"size"`
			Type        string `json:"type"`
		} `json:"file"`
	}
	if err := json.NewDecoder(res.Body).Decode(&upload); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d, want 200", res.StatusCode)
	}
	f := upload.File
	if f.ID == "" || f.FileRef.FileID != f.ID || f.Path != "/v1/files/"+f.ID ||
		f.URL != f.Path || f.DownloadURL != f.Path || f.Filename != "notes.txt" ||
		f.Size != int64(len("attachment body")) || f.Type != "file" {
		t.Fatalf("upload file = %+v", f)
	}

	res = appDo(t, http.MethodGet, ts.URL+f.URL, "tok", "")
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK || string(raw) != "attachment body" {
		t.Fatalf("download status = %d body = %q err = %v", res.StatusCode, raw, err)
	}
	res = appDo(t, http.MethodGet, ts.URL+f.URL, "", "")
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated download status = %d, want 401", res.StatusCode)
	}
	// The transcript shares the files directory and must not download.
	res = appDo(t, http.MethodGet, ts.URL+"/v1/files/app-messages.json", "tok", "")
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("transcript download status = %d, want 404", res.StatusCode)
	}

	send := `{"threadId":"main","clientMessageId":"cm-a","message":"read this","attachments":[{"type":"file","storagePath":"` + f.Path + `","filename":"notes.txt","mimeType":"text/plain","size":15}]}`
	res = appDo(t, http.MethodPost, ts.URL+"/v1/messages", "tok", send)
	var sent appSendMessageResponse
	if err := json.NewDecoder(res.Body).Decode(&sent); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || sent.AcceptedMessage == nil || len(sent.AcceptedMessage.Messages) != 2 ||
		sent.AcceptedMessage.Messages[1].MessageType != "file" {
		t.Fatalf("send status = %d accepted = %+v", res.StatusCode, sent.AcceptedMessage)
	}
	select {
	case prompt := <-prompts:
		if !strings.Contains(prompt, "read this") || !strings.Contains(prompt, "notes.txt") ||
			!strings.Contains(prompt, f.ID) {
			t.Fatalf("prompt does not carry the attachment: %q", prompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("prompt was never called")
	}

	// Wait for the run to finish, then a missing attachment refuses whole.
	deadline := time.Now().Add(2 * time.Second)
	for {
		env := decodeV2(t, appDo(t, http.MethodGet, ts.URL+"/v2/messages?limit=5", "tok", ""))
		done := false
		for _, row := range env.Data {
			if row.Role == "assistant" && row.IsFinal != nil && *row.IsFinal {
				done = true
			}
			if row.Role == "user" && len(row.Messages) == 2 && row.Messages[1].MessageType == "file" {
				var fc struct {
					Filename    string `json:"filename"`
					DownloadURL string `json:"downloadUrl"`
				}
				if err := json.Unmarshal(row.Messages[1].Content, &fc); err != nil ||
					fc.Filename != "notes.txt" || fc.DownloadURL != f.URL {
					t.Fatalf("synced file part = %+v err = %v", fc, err)
				}
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("assistant reply never became final")
		}
		time.Sleep(10 * time.Millisecond)
	}
	res = appDo(t, http.MethodPost, ts.URL+"/v1/messages", "tok",
		`{"message":"read this","attachments":[{"storagePath":"/v1/files/0123abcd-missing.txt","filename":"missing.txt"}]}`)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing attachment send status = %d, want 400", res.StatusCode)
	}
	select {
	case prompt := <-prompts:
		t.Fatalf("missing attachment still ran a prompt: %q", prompt)
	default:
	}
}
