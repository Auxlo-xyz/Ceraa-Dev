package miniapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The file editor is the dashboard's write path into the box, so its handler
// plumbing gets the same per-route coverage as the rest of the control
// surface: nil wiring answers 503, a refused path answers 400 with the
// wiring's reason, and a happy path round-trips the content untouched.
func TestFileReadHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/files/read?path=files/a.txt", nil)
	rec := httptest.NewRecorder()
	srv.handleFileRead(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("read without wiring = %d, want 503", rec.Code)
	}

	srv.cfg.ReadFile = func(rel string) (string, error) {
		if rel != "files/a.txt" {
			t.Errorf("read relayed path %q", rel)
		}
		return "hello", nil
	}
	rec = httptest.NewRecorder()
	srv.handleFileRead(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("read = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("read returned non-JSON: %s", rec.Body.String())
	}
	if body["content"] != "hello" || body["path"] != "files/a.txt" {
		t.Fatalf("read body = %v", body)
	}

	srv.cfg.ReadFile = func(rel string) (string, error) { return "", errors.New("not a file") }
	rec = httptest.NewRecorder()
	srv.handleFileRead(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a file") {
		t.Fatalf("read refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}

func TestFileWriteHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(`{"path":"files/a.txt","content":"hi"}`))
	rec := httptest.NewRecorder()
	srv.handleFileWrite(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("write without wiring = %d, want 503", rec.Code)
	}

	var gotPath, gotContent string
	srv.cfg.WriteFile = func(rel, content string) error {
		gotPath, gotContent = rel, content
		return nil
	}
	rec = httptest.NewRecorder()
	srv.handleFileWrite(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "files/a.txt" || gotContent != "hi" {
		t.Fatalf("write relayed (%q, %q)", gotPath, gotContent)
	}

	cases := []struct{ name, body string }{
		{"bad json", `{"path"`},
		{"empty path", `{"path":"","content":"hi"}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		srv.handleFileWrite(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("write %s = %d, want 400", tc.name, rec.Code)
		}
	}

	srv.cfg.WriteFile = func(rel, content string) error { return errors.New("path escapes the file roots") }
	req = httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(`{"path":"../x","content":"hi"}`))
	rec = httptest.NewRecorder()
	srv.handleFileWrite(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "escapes") {
		t.Fatalf("write refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}
