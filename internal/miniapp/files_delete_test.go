package miniapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The delete route is the file browser's one destructive verb, so it gets the
// same per-route coverage as read and write: nil wiring answers 503, a refused
// path answers 400 with the wiring's reason, and the happy path relays exactly
// the path it was handed.
func TestFileDeleteHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/files/delete", strings.NewReader(`{"path":"files/a.txt"}`))
	rec := httptest.NewRecorder()
	srv.handleFileDelete(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("delete without wiring = %d, want 503", rec.Code)
	}

	var gotPath string
	srv.cfg.DeleteFile = func(rel string) error {
		gotPath = rel
		return nil
	}
	rec = httptest.NewRecorder()
	srv.handleFileDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "files/a.txt" {
		t.Fatalf("delete relayed %q", gotPath)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("delete returned non-JSON: %s", rec.Body.String())
	}
	if body["deleted"] != true || body["path"] != "files/a.txt" {
		t.Fatalf("delete body = %v", body)
	}

	cases := []struct{ name, body string }{
		{"bad json", `{"path"`},
		{"empty path", `{"path":""}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/files/delete", strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		srv.handleFileDelete(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", tc.name, rec.Code)
		}
	}

	srv.cfg.DeleteFile = func(rel string) error { return errors.New("not a file") }
	req = httptest.NewRequest(http.MethodPost, "/api/files/delete", strings.NewReader(`{"path":"files/dir"}`))
	rec = httptest.NewRecorder()
	srv.handleFileDelete(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a file") {
		t.Fatalf("delete refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}
