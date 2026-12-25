package miniapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// pairingFixture builds a server whose pairing writes land in a variable
// the test can read, standing in for the config Store.
func pairingFixture(t *testing.T) (*Server, *string) {
	t.Helper()
	persisted := new(string)
	srv := New(Config{
		Token:   testToken,
		AllowID: testUser,
		SetAppToken: func(token string) error {
			*persisted = token
			return nil
		},
	})
	pairingMu.Lock()
	pairingLastWrite = time.Time{}
	pairingMu.Unlock()
	return srv, persisted
}

func pairingDo(t *testing.T, srv *Server, method, target, initData, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "miniapp.example.opentunnel.xyz"
	if initData != "" {
		req.Header.Set("Authorization", "tma "+initData)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func ownerInitData(t *testing.T) string {
	t.Helper()
	return initDataFor(t, testToken, testUser, 0)
}

// The pairing routes mint a full bearer credential, so the owner gate is
// the whole security story: no credential and a non-owner both refuse,
// and the app bearer itself is not proof.
func TestPairingRefusesUnauthenticatedAndNonOwner(t *testing.T) {
	srv, persisted := pairingFixture(t)
	srv.applyAppToken("existing-token")

	for _, tc := range []struct {
		name     string
		initData string
	}{
		{"no credential", ""},
		{"non-owner", initDataFor(t, testToken, testUser+1, 0)},
	} {
		for _, target := range []string{"/api/pairing", "/api/pairing/generate", "/api/pairing/revoke"} {
			method := http.MethodPost
			if target == "/api/pairing" {
				method = http.MethodGet
			}
			rec := pairingDo(t, srv, method, target, tc.initData, `{"confirm":true}`)
			if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s %s %s: status = %d, want refusal", tc.name, method, target, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "existing-token") {
				t.Errorf("%s %s leaked the token", tc.name, target)
			}
		}
	}
	// The app bearer presented to a pairing route is just a wrong
	// credential to the owner gate.
	req := httptest.NewRequest(http.MethodPost, "/api/pairing/generate", strings.NewReader(`{"confirm":true}`))
	req.Host = "miniapp.example.opentunnel.xyz"
	req.Header.Set("Authorization", "Bearer existing-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("app bearer minted a new token")
	}
	if *persisted != "" {
		t.Fatal("a refused pairing request persisted a token")
	}
}

// Generate persists, hot-applies, and returns the token once. Status
// never carries it, and the app surface turns on without a restart.
func TestPairingGeneratePersistsAndHotApplies(t *testing.T) {
	srv, persisted := pairingFixture(t)

	rec := pairingDo(t, srv, http.MethodGet, "/api/pairing", ownerInitData(t), "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"paired":false`) {
		t.Fatalf("status before pairing: %d %s", rec.Code, rec.Body)
	}
	// App surface is off before pairing.
	req := httptest.NewRequest(http.MethodGet, "/v1/users/me", nil)
	req.Host = "miniapp.example.opentunnel.xyz"
	off := httptest.NewRecorder()
	srv.Handler().ServeHTTP(off, req)
	if off.Code != http.StatusNotFound {
		t.Fatalf("app surface before pairing: %d, want 404", off.Code)
	}

	rec = pairingDo(t, srv, http.MethodPost, "/api/pairing/generate", ownerInitData(t), `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("generate: %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Paired  bool   `json:"paired"`
		Host    string `json:"host"`
		Token   string `json:"token"`
		Payload string `json:"payload"`
		QRSVG   string `json:"qr_svg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Paired || len(body.Token) < 40 {
		t.Fatalf("generate body = %+v", body)
	}
	if *persisted != body.Token {
		t.Fatal("generated token was not persisted")
	}
	if srv.currentAppToken() != body.Token {
		t.Fatal("generated token was not hot-applied")
	}
	if !strings.HasPrefix(body.Payload, "ceraa://pair?host=") || !strings.Contains(body.Payload, "token="+body.Token) {
		t.Fatalf("payload = %q", body.Payload)
	}
	if !strings.Contains(body.QRSVG, "<svg") {
		t.Fatal("generate response carries no QR svg")
	}

	// Status after pairing reports paired and never the token.
	rec = pairingDo(t, srv, http.MethodGet, "/api/pairing", ownerInitData(t), "")
	if !strings.Contains(rec.Body.String(), `"paired":true`) {
		t.Fatalf("status after pairing: %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), body.Token) {
		t.Fatal("status leaked the token")
	}

	// The app surface answers with the new bearer, no restart involved.
	req = httptest.NewRequest(http.MethodGet, "/v1/users/me", nil)
	req.Host = "miniapp.example.opentunnel.xyz"
	req.Header.Set("Authorization", "Bearer "+body.Token)
	on := httptest.NewRecorder()
	srv.Handler().ServeHTTP(on, req)
	if on.Code != http.StatusOK {
		t.Fatalf("app surface after pairing: %d %s", on.Code, on.Body)
	}
}

// Rotate needs confirm and invalidates the old token; revoke needs
// confirm and turns the surface back off.
func TestPairingRotateAndRevoke(t *testing.T) {
	srv, persisted := pairingFixture(t)
	srv.applyAppToken("old-token")
	*persisted = "old-token"

	rec := pairingDo(t, srv, http.MethodPost, "/api/pairing/generate", ownerInitData(t), `{}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("rotate without confirm: %d, want 409", rec.Code)
	}
	if srv.currentAppToken() != "old-token" {
		t.Fatal("unconfirmed rotate changed the token")
	}

	rec = pairingDo(t, srv, http.MethodPost, "/api/pairing/generate", ownerInitData(t), `{"confirm":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Token == "" || body.Token == "old-token" || *persisted != body.Token {
		t.Fatal("rotate did not persist a fresh token")
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/users/me", nil)
	req.Host = "miniapp.example.opentunnel.xyz"
	req.Header.Set("Authorization", "Bearer old-token")
	stale := httptest.NewRecorder()
	srv.Handler().ServeHTTP(stale, req)
	if stale.Code != http.StatusUnauthorized {
		t.Fatalf("old token after rotate: %d, want 401", stale.Code)
	}

	pairingMu.Lock()
	pairingLastWrite = time.Time{}
	pairingMu.Unlock()
	rec = pairingDo(t, srv, http.MethodPost, "/api/pairing/revoke", ownerInitData(t), `{}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("revoke without confirm: %d, want 409", rec.Code)
	}
	rec = pairingDo(t, srv, http.MethodPost, "/api/pairing/revoke", ownerInitData(t), `{"confirm":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if *persisted != "" || srv.currentAppToken() != "" {
		t.Fatal("revoke did not clear persisted and live token")
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/users/me", nil)
	req.Host = "miniapp.example.opentunnel.xyz"
	req.Header.Set("Authorization", "Bearer "+body.Token)
	off := httptest.NewRecorder()
	srv.Handler().ServeHTTP(off, req)
	if off.Code != http.StatusNotFound {
		t.Fatalf("app surface after revoke: %d, want 404", off.Code)
	}
}

// Without a persistence wire the writes refuse rather than minting a
// token that dies at the next restart.
func TestPairingWithoutPersistenceRefuses(t *testing.T) {
	srv := New(Config{Token: testToken, AllowID: testUser})
	rec := pairingDo(t, srv, http.MethodPost, "/api/pairing/generate", ownerInitData(t), `{}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("generate without persistence: %d, want 503", rec.Code)
	}
	if srv.currentAppToken() != "" {
		t.Fatal("a token was applied without persistence")
	}
}
