package modelrefresh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
)

// openAIStubServer serves an OpenAI-shaped models response, with the noise a
// real catalog carries: duplicates, whitespace, empty ids.
func openAIStubServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPassStoresCleanLiveList(t *testing.T) {
	defer llm.ClearRefreshedModels()
	server := openAIStubServer(t, http.StatusOK, `{"data":[{"id":"live-a"},{"id":"live-a"},{"id":" live-b "},{"id":""}]}`)
	fetcher := Fetcher{
		Subscription: llm.XAISubscription,
		Label:        "xai",
		Fetch: func(ctx context.Context) ([]string, error) {
			return openAIModelIDs(context.Background(), server.Client(), server.URL, nil)
		},
	}
	results := Pass(context.Background(), []Fetcher{fetcher}, server.Client())
	if len(results) != 1 || results[0].Err != nil || results[0].Skipped {
		t.Fatalf("pass should succeed, got %+v", results)
	}
	// Count is what the store kept: two unique ids after cleaning.
	if results[0].Count != 2 {
		t.Fatalf("want 2 cleaned ids, got %d", results[0].Count)
	}
	got := llm.SubscriptionModels(llm.XAISubscription)
	if len(got) != 2 || got[0] != "live-a" || got[1] != "live-b" {
		t.Fatalf("picker should read the cleaned live list, got %q", got)
	}
	if _, at, ok := llm.RefreshedModels(llm.XAISubscription); !ok || at.IsZero() {
		t.Fatalf("live entry should carry a read time, ok=%t", ok)
	}
}

func TestPassLeavesNoListOnFailure(t *testing.T) {
	defer llm.ClearRefreshedModels()
	server := openAIStubServer(t, http.StatusInternalServerError, `{"error":"boom"}`)
	fetcher := Fetcher{
		Subscription: llm.XAISubscription,
		Label:        "xai",
		Fetch: func(ctx context.Context) ([]string, error) {
			return openAIModelIDs(context.Background(), server.Client(), server.URL, nil)
		},
	}
	results := Pass(context.Background(), []Fetcher{fetcher}, server.Client())
	if results[0].Err == nil {
		t.Fatalf("a failed fetch should record an error, got %+v", results)
	}
	if got := llm.SubscriptionModels(llm.XAISubscription); len(got) != 0 {
		t.Fatalf("failed fetch invented models %v", got)
	}
}

func TestPassSkipsSignedOut(t *testing.T) {
	defer llm.ClearRefreshedModels()
	fetched := false
	fetcher := Fetcher{
		Subscription: llm.ClaudeSubscription,
		Label:        "claude",
		SignedIn:     func() bool { return false },
		Fetch: func(ctx context.Context) ([]string, error) {
			fetched = true
			return []string{"live-a"}, nil
		},
	}
	results := Pass(context.Background(), []Fetcher{fetcher}, http.DefaultClient)
	if !results[0].Skipped {
		t.Fatalf("signed-out provider should be skipped, got %+v", results)
	}
	if fetched {
		t.Fatal("skipped provider should not have been fetched")
	}
	if _, _, ok := llm.RefreshedModels(llm.ClaudeSubscription); ok {
		t.Fatal("skipped provider should not store a live list")
	}
}

func TestPassRefusesEmptyList(t *testing.T) {
	defer llm.ClearRefreshedModels()
	fetcher := Fetcher{
		Subscription: llm.ClineSubscription,
		Label:        "cline",
		Fetch: func(ctx context.Context) ([]string, error) {
			return []string{}, nil
		},
	}
	results := Pass(context.Background(), []Fetcher{fetcher}, http.DefaultClient)
	if results[0].Err == nil {
		t.Fatalf("an empty live list should be refused, got %+v", results)
	}
	if _, _, ok := llm.RefreshedModels(llm.ClineSubscription); ok {
		t.Fatal("an empty live list must not blank the picker")
	}
}

func TestClearLeavesNoList(t *testing.T) {
	llm.SetRefreshedModels(llm.XAISubscription, []string{"live-a"}, time.Now())
	defer llm.ClearRefreshedModels()
	if got := llm.SubscriptionModels(llm.XAISubscription); len(got) != 1 || got[0] != "live-a" {
		t.Fatalf("live list should win, got %q", got)
	}
	llm.ClearRefreshedModels()
	if got := llm.SubscriptionModels(llm.XAISubscription); len(got) != 0 {
		t.Fatalf("clear invented models %v", got)
	}
}

// TestDefaultFetchersIncludeHermes pins the table shape: hermes rides with the
// others and fetches signed out, because its models route is public.
func TestDefaultFetchersIncludeHermes(t *testing.T) {
	found := false
	for _, fetcher := range DefaultFetchers(http.DefaultClient) {
		if fetcher.Subscription != llm.HermesSubscription {
			continue
		}
		found = true
		if fetcher.Label != "hermes" {
			t.Errorf("label = %q, want hermes", fetcher.Label)
		}
		if fetcher.SignedIn != nil {
			t.Error("SignedIn set, but the hermes models route is public and needs no sign-in")
		}
	}
	if !found {
		t.Fatal("hermes fetcher missing from DefaultFetchers")
	}
}

func TestModelsURLDerivation(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.example.com/v1":                  "https://api.example.com/v1/models",
		"https://api.example.com/v1/chat/completions": "https://api.example.com/v1/models",
		"https://api.example.com/v1/models":           "https://api.example.com/v1/models",
		"https://chatgpt.com/backend-api/codex":       "https://chatgpt.com/backend-api/codex/models",
	} {
		if got := ModelsURL(in); got != want {
			t.Errorf("ModelsURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCodexModelsShapeAndRefreshOneCache(t *testing.T) {
	llm.ClearRefreshedModels()
	defer llm.ClearRefreshedModels()
	llm.SetRefreshedModels(llm.CodexSubscription, []string{"gpt-live"}, time.Now())
	models, source, err := RefreshOne(context.Background(), llm.CodexSubscription)
	if err != nil || source != "cache" || len(models) != 1 {
		t.Fatalf("RefreshOne cache = %v %q %v", models, source, err)
	}
	found := false
	for _, f := range DefaultFetchers(http.DefaultClient) {
		if f.Subscription == llm.CodexSubscription {
			found = true
		}
	}
	if !found {
		t.Fatal("codex fetcher missing")
	}
}

func TestFetchEndpointModelsUsesStoredKey(t *testing.T) {
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m-1"},{"id":"m-2"}]}`))
	}))
	defer server.Close()
	models, err := FetchEndpointModels(context.Background(), server.URL+"/v1/chat/completions", "stored-key")
	if err != nil || len(models) != 2 || auth != "Bearer stored-key" {
		t.Fatalf("models=%v auth=%q err=%v", models, auth, err)
	}
}

func TestFetchCodexModelsHeadersQueryParse(t *testing.T) {
	var gotPath, gotQuery, auth, account, originator string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		auth = r.Header.Get("Authorization")
		account = r.Header.Get("ChatGPT-Account-ID")
		originator = r.Header.Get("originator")
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-a"},{"id":"gpt-b"}]}`))
	}))
	defer server.Close()
	models, err := FetchCodexModels(context.Background(), server.Client(), server.URL+"/backend-api/codex", "tok", "acct-1")
	if err != nil || len(models) != 2 || models[0] != "gpt-a" || models[1] != "gpt-b" {
		t.Fatalf("models=%v err=%v", models, err)
	}
	if gotPath != "/backend-api/codex/models" || gotQuery != "client_version="+CodexClientVersion {
		t.Fatalf("path=%s query=%s", gotPath, gotQuery)
	}
	if auth != "Bearer tok" || account != "acct-1" || originator != "codex_cli_rs" {
		t.Fatalf("auth=%q account=%q originator=%q", auth, account, originator)
	}
}

func TestFetchCodexModelsSurfacesStatusReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"client version too old"}`))
	}))
	defer server.Close()
	_, err := FetchCodexModels(context.Background(), server.Client(), server.URL, "tok", "acct")
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "client version too old") {
		t.Fatalf("err=%v", err)
	}
	if _, err := FetchCodexModels(context.Background(), server.Client(), server.URL, "tok", ""); err == nil || !strings.Contains(err.Error(), "account id") {
		t.Fatalf("missing account err=%v", err)
	}
}
