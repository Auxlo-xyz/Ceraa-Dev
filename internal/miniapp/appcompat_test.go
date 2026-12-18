package miniapp

import (
	"context"
	"encoding/json"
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
