package llm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ceraa/harness/redact"
)

func TestValidateProviderURLHttpsOrLoopbackOnly(t *testing.T) {
	for _, raw := range []string{
		"https://api.example.com/v1",
		"http://localhost:11434/v1",
		"http://127.0.0.1:11434/v1",
		"http://[::1]:11434/v1",
		"http://model.localhost:11434/v1",
	} {
		if err := ValidateProviderURL(raw); err != nil {
			t.Errorf("%s refused: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"http://api.example.com/v1",
		"http://192.168.1.10:11434/v1",
		"http://10.0.0.5/v1",
		"https://user:pass@api.example.com/v1",
		"ftp://api.example.com/v1",
		"api.example.com/v1",
		"",
	} {
		if err := ValidateProviderURL(raw); err == nil {
			t.Errorf("%s was allowed", raw)
		}
	}
}

// The body that leaves is scrubbed for registered secrets; the
// credential header, the one place the key belongs, is untouched.
func TestScrubProviderRequestScrubsBodyNotCredentialHeader(t *testing.T) {
	redact.ResetLiterals()
	t.Cleanup(redact.ResetLiterals)
	redact.RegisterSecretValue("held-secret-value-123")
	req, err := http.NewRequest(http.MethodPost, "https://api.example.com/v1/chat",
		strings.NewReader(`{"messages":[{"content":"key is held-secret-value-123"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "held-secret-value-123")
	if err := ScrubProviderRequest(req); err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(req.Body)
	if strings.Contains(string(body), "held-secret-value-123") {
		t.Fatalf("registered secret left in the body: %s", body)
	}
	if req.Header.Get("X-Api-Key") != "held-secret-value-123" {
		t.Fatal("credential header was scrubbed; the provider could never authenticate")
	}
	if req.ContentLength != int64(len(body)) {
		t.Fatalf("ContentLength %d, body %d", req.ContentLength, len(body))
	}
}

// A cross-host redirect is refused, and the credential headers Go does
// not know about are stripped from the request before the refusal.
func TestProviderRedirectRefusesCrossHostAndStripsCredentials(t *testing.T) {
	var sawKey string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawKey = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	// The target is loopback http, which the URL policy allows; the
	// refusal under test is the cross-host hop itself. The origin is a
	// different loopback port, so the hosts differ.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/chat", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	req, err := http.NewRequest(http.MethodPost, origin.URL+"/chat", strings.NewReader(`{"prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "provider-key-value")
	req.Header.Set("X-Goog-Api-Key", "provider-key-value")
	resp, err := GuardedProviderClient(nil).Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("cross-host provider redirect was followed")
	}
	if sawKey != "" {
		t.Fatalf("credential reached the redirect target: %q", sawKey)
	}
}

// A same-host redirect still works: trailing-slash and path moves on the
// provider's own host are legitimate.
func TestProviderRedirectAllowsSameHost(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/chat/completions", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") == "" {
			t.Error("same-host redirect dropped the credential")
		}
		w.WriteHeader(http.StatusOK)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "provider-key-value")
	resp, err := GuardedProviderClient(nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// An http provider to a public host is refused at send time, before any
// dial, even when the client was built without complaint.
func TestDoRequestRefusesPlainHttpProvider(t *testing.T) {
	client := New(ProviderConfig{BaseURL: "http://api.example.com/v1", Model: "m", APIKey: "k"})
	req, err := http.NewRequest(http.MethodPost, "http://api.example.com/v1/chat", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.doRequest(req); err == nil {
		t.Fatal("plain http provider request was sent")
	}
}
