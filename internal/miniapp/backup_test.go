package miniapp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/paths"
)

// The backup surface is owner-only, and the full phone flow works:
// create, list, download, upload to verify and plan. Restore refuses
// while the daemon runs, with the terminal steps instead.
func TestBackupOwnerOnlyFlow(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	owner := initDataFor(t, testToken, testUser, 0)
	stranger := initDataFor(t, testToken, testUser+1, 0)

	if err := os.WriteFile(filepath.Join(paths.DataDir(), "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	create := func(initData string) (int, []byte) {
		body, _ := json.Marshal(map[string]string{"passphrase": "a long enough passphrase"})
		rec := doBody(t, server.Handler(), http.MethodPost, "/api/backup", initData, bytes.NewReader(body))
		return rec.Code, rec.Body.Bytes()
	}
	if code, _ := create(stranger); code != http.StatusForbidden {
		t.Fatalf("stranger create = %d, want 403", code)
	}
	if rec := do(t, server.Handler(), http.MethodGet, "/api/backup", stranger); rec.Code != http.StatusForbidden {
		t.Fatalf("stranger list = %d, want 403", rec.Code)
	}
	code, body := create(owner)
	if code != http.StatusCreated {
		t.Fatalf("owner create = %d: %s", code, body)
	}
	var created struct {
		Name  string `json:"name"`
		Files int    `json:"files"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Name == "" || created.Files == 0 {
		t.Fatalf("created = %s, %v", body, err)
	}

	rec := do(t, server.Handler(), http.MethodGet, "/api/backup", owner)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), created.Name) {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	download := do(t, server.Handler(), http.MethodGet, "/api/backup/"+created.Name, owner)
	if download.Code != http.StatusOK || download.Body.Len() == 0 {
		t.Fatalf("download = %d", download.Code)
	}
	if rec := do(t, server.Handler(), http.MethodGet, "/api/backup/..%2fconfig.json", owner); rec.Code != http.StatusNotFound {
		t.Fatalf("traversal download = %d, want 404", rec.Code)
	}

	upload := func(target, passphrase string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(download.Body.Bytes()))
		req.Host = "127.0.0.1:8787"
		req.Header.Set("Authorization", "tma "+owner)
		req.Header.Set("X-Ceraa-Backup-Passphrase", passphrase)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, body := upload("/api/backup/verify", "a long enough passphrase"); code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("verify = %d: %s", code, body)
	}
	if code, _ := upload("/api/backup/verify", "wrong passphrase here"); code != http.StatusUnauthorized {
		t.Fatalf("verify wrong passphrase = %d, want 401", code)
	}
	if code, body := upload("/api/backup/plan", "a long enough passphrase"); code != http.StatusOK || !strings.Contains(body, "next_step") {
		t.Fatalf("plan = %d: %s", code, body)
	}
	rec = doBody(t, server.Handler(), http.MethodPost, "/api/backup/restore", owner, bytes.NewReader(nil))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ceraa stop") {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
}
