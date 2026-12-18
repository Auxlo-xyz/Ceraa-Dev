package miniapp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"ceraa/harness/sessionbundle"
)

func doBody(t *testing.T, handler http.Handler, method, target, initData string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	req.Host = "127.0.0.1:8787"
	if initData != "" {
		req.Header.Set("Authorization", "tma "+initData)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestSessionBundleExportAndImport(t *testing.T) {
	server, store, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)

	exported := do(t, server.Handler(), http.MethodGet, "/api/sessions/ses-fixture/export", initData)
	if exported.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", exported.Code, exported.Body.String())
	}
	if ct := exported.Header().Get("Content-Type"); ct != "application/gzip" {
		t.Fatalf("export content type = %q", ct)
	}
	if exported.Body.Len() == 0 {
		t.Fatal("export produced an empty bundle")
	}

	// An existing session is a conflict, not a silent overwrite.
	conflict := doBody(t, server.Handler(), http.MethodPost, "/api/sessions/import", initData, bytes.NewReader(exported.Body.Bytes()))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("import without force = %d, want 409: %s", conflict.Code, conflict.Body.String())
	}

	ok := doBody(t, server.Handler(), http.MethodPost, "/api/sessions/import?force=1", initData, bytes.NewReader(exported.Body.Bytes()))
	if ok.Code != http.StatusOK {
		t.Fatalf("forced import = %d: %s", ok.Code, ok.Body.String())
	}
	var result sessionbundle.ImportResult
	if err := json.Unmarshal(ok.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0] != "ses-fixture" {
		t.Fatalf("import result = %+v", result)
	}
	if !store.Exists("ses-fixture") {
		t.Fatal("the session disappeared after the import")
	}
}

func TestSessionBundleImportRejectsGarbage(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)
	got := doBody(t, server.Handler(), http.MethodPost, "/api/sessions/import", initData, bytes.NewReader([]byte("not a bundle")))
	if got.Code != http.StatusBadRequest {
		t.Fatalf("garbage import = %d, want 400: %s", got.Code, got.Body.String())
	}
}

func TestSessionBundleExportUnknownSession(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)
	got := do(t, server.Handler(), http.MethodGet, "/api/sessions/nope/export", initData)
	if got.Code != http.StatusNotFound {
		t.Fatalf("export of an unknown session = %d, want 404", got.Code)
	}
}
