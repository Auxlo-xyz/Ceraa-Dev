package telegram

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"ceraa/internal/miniapp"
)

// signedInitData builds a payload the server accepts, the same scheme the
// miniapp package's own fixture uses: fields sorted and joined, HMACd under
// the WebAppData-derived secret.
func signedInitData(token string, userID int64) string {
	values := url.Values{}
	values.Set("auth_date", fmt.Sprintf("%d", time.Now().Unix()))
	values.Set("user", fmt.Sprintf(`{"id":%d,"first_name":"V","username":"v"}`, userID))
	pairs := make([]string, 0, len(values))
	for key, vs := range values {
		if key == "hash" || len(vs) == 0 {
			continue
		}
		pairs = append(pairs, key+"="+vs[0])
	}
	sort.Strings(pairs)
	mac := hmac.New(sha256.New, []byte("WebAppData"))
	mac.Write([]byte(token))
	secret := mac.Sum(nil)
	mac = hmac.New(sha256.New, secret)
	mac.Write([]byte(strings.Join(pairs, "\n")))
	values.Set("hash", hex.EncodeToString(mac.Sum(nil)))
	return values.Encode()
}

// The editor's whole path in one pass, over the server a page would talk to:
// the shell loads without a credential, a signed read opens the file, a write
// through the endpoint lands on the disk, the listing and read-back see the
// edit, and a forged signature is refused.
func TestEditorRoundTripThroughTheRealServer(t *testing.T) {
	dir := webEditorEnv(t)
	const token = "test-token"
	if err := os.WriteFile(filepath.Join(dir, "files", "hello.txt"), []byte("first draft"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := miniapp.Config{
		Token:     token,
		AllowID:   279058397,
		Files:     webFiles,
		ReadFile:  webReadFile,
		WriteFile: webWriteFile,
	}
	srv := miniapp.New(cfg)
	handler := srv.Handler()
	auth := "tma " + signedInitData(token, 279058397)

	rec := httptest.NewRecorder()
	shellReq := httptest.NewRequest(http.MethodGet, "/", nil)
	shellReq.Host = "127.0.0.1:8787"
	handler.ServeHTTP(rec, shellReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("shell = %d, want 200", rec.Code)
	}

	get := func(path string) (*httptest.ResponseRecorder, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "127.0.0.1:8787"
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var body map[string]any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("GET %s non-JSON: %s", path, rec.Body.String())
			}
		}
		return rec, body
	}

	rec, body := get("/api/files/read?path=files/hello.txt")
	if rec.Code != http.StatusOK || body["content"] != "first draft" {
		t.Fatalf("read = (%d, %v)", rec.Code, body["content"])
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(`{"path":"files/hello.txt","content":"edited from the page"}`))
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write = %d: %s", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, "files", "hello.txt"))
	if err != nil || string(data) != "edited from the page" {
		t.Fatalf("disk after write = (%q, %v)", data, err)
	}

	rec, _ = get("/api/files?path=files/")
	if rec.Code != http.StatusOK {
		t.Fatalf("listing = %d", rec.Code)
	}
	rec, body = get("/api/files/read?path=files/hello.txt")
	if body["content"] != "edited from the page" {
		t.Fatalf("read-back = %v, want the edited content", body["content"])
	}

	req = httptest.NewRequest(http.MethodGet, "/api/files/read?path=files/hello.txt", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Authorization", "tma auth_date=1&hash=0000000000000000000000000000000000000000000000000000000000000000")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged signature = %d, want 401", rec.Code)
	}
}
