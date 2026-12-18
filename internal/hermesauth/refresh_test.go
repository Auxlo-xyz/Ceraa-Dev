package hermesauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRefreshNousPortalUsesDirectTokenEndpoint(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/oauth/token" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-nous-refresh-token") != "old-refresh" {
			t.Fatalf("refresh header = %q", r.Header.Get("x-nous-refresh-token"))
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != defaultNousClientID {
			t.Fatalf("form = %v", r.Form)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "new-invoke-jwt", "refresh_token": "rotated-refresh", "expires_in": 900, "inference_base_url": "https://inference-api.nousresearch.com/v1"})
	}))
	defer server.Close()
	store := &Store{HTTPClient: server.Client(), PortalURL: server.URL}
	credential, err := store.refreshCredential(context.Background(), Credential{Provider: "nous", PortalBaseURL: server.URL, ClientID: defaultNousClientID, RefreshToken: "old-refresh", BaseURL: "https://old.example/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if credential.AccessToken != "new-invoke-jwt" || credential.RefreshToken != "rotated-refresh" || credential.BaseURL != "https://inference-api.nousresearch.com/v1" {
		t.Fatalf("credential = %+v", credential)
	}
}
