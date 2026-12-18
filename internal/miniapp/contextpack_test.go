package miniapp

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/contextpack"
)

// Context pack routes are owner-only; create, section fill, match
// preview, and confirmed delete work for the owner.
func TestContextPackRoutesOwnerOnly(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	dir := t.TempDir()
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(dir, "audit.jsonl"))
	server.cfg.ContextPacks = &contextpack.Service{
		Dir: filepath.Join(dir, "context-packs"), OwnerID: testUser,
	}
	handler := server.Handler()
	owner := initDataFor(t, testToken, testUser, 0)
	stranger := initDataFor(t, testToken, testUser+1, 0)

	if rec := do(t, handler, http.MethodGet, "/api/contextpacks", stranger); rec.Code != http.StatusForbidden {
		t.Errorf("stranger list = %d, want 403", rec.Code)
	}
	body := `{"id":"acme","name":"Acme","scope":"owner","sections":[{"kind":"clients","title":"Clients","body":"Clients: Northwind Traders."},{"kind":"tone","title":"Tone","body":"TODO: fill me"}]}`
	if rec := doBody(t, handler, http.MethodPost, "/api/contextpacks", stranger, strings.NewReader(body)); rec.Code != http.StatusForbidden {
		t.Errorf("stranger create = %d, want 403", rec.Code)
	}
	rec := doBody(t, handler, http.MethodPost, "/api/contextpacks", owner, strings.NewReader(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner create = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = doBody(t, handler, http.MethodPost, "/api/contextpacks/match", owner,
		strings.NewReader(`{"query":"Northwind Traders report","scope":"owner"}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Northwind") ||
		strings.Contains(rec.Body.String(), "TODO: fill me") && !strings.Contains(rec.Body.String(), "missing") {
		t.Fatalf("owner match = %d, body %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"block":"<context-pack>\\nBusiness context matched to this turn. Use only what is here; do not invent pack facts.\\n- [acme/tone]`) {
		t.Fatalf("placeholder section in block: %s", rec.Body.String())
	}
	if rec := doBody(t, handler, http.MethodDelete, "/api/contextpacks/acme", owner, strings.NewReader(`{}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("unconfirmed delete = %d, want 400", rec.Code)
	}
	if rec := doBody(t, handler, http.MethodDelete, "/api/contextpacks/acme", owner, strings.NewReader(`{"confirm":true}`)); rec.Code != http.StatusOK {
		t.Errorf("confirmed delete = %d, want 200", rec.Code)
	}
}
