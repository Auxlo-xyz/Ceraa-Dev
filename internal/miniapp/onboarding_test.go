package miniapp

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/onboarding"
)

// Setup routes are owner-only, preview writes nothing, and apply
// refuses without confirm:true even for the owner.
func TestOnboardingRoutesOwnerOnlyAndConfirmGate(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	dir := t.TempDir()
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(dir, "audit.jsonl"))
	server.cfg.Onboarding = &onboarding.Service{
		Dir:           filepath.Join(dir, "data"),
		SchedulerFile: filepath.Join(dir, "scheduler.json"),
		SkillsDir:     filepath.Join(dir, "skills"),
		OwnerID:       testUser,
	}
	handler := server.Handler()
	owner := initDataFor(t, testToken, testUser, 0)
	stranger := initDataFor(t, testToken, testUser+1, 0)

	if rec := do(t, handler, http.MethodGet, "/api/onboarding", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated = %d, want 401", rec.Code)
	}
	if rec := do(t, handler, http.MethodGet, "/api/onboarding", stranger); rec.Code != http.StatusForbidden {
		t.Errorf("stranger = %d, want 403", rec.Code)
	}
	if rec := doBody(t, handler, http.MethodPost, "/api/onboarding/apply", stranger,
		strings.NewReader(`{"template_id":"dev-ops","confirm":true}`)); rec.Code != http.StatusForbidden {
		t.Errorf("stranger apply = %d, want 403", rec.Code)
	}

	rec := do(t, handler, http.MethodGet, "/api/onboarding", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner view = %d, body %s", rec.Code, rec.Body.String())
	}
	var view struct {
		Onboarding onboarding.View `json:"onboarding"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Onboarding.ShouldPrompt || len(view.Onboarding.Templates) != 5 {
		t.Errorf("fresh view = %+v", view.Onboarding)
	}

	rec = doBody(t, handler, http.MethodPost, "/api/onboarding/preview", owner, strings.NewReader(`{"template_id":"dev-ops"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d, body %s", rec.Code, rec.Body.String())
	}
	if rec := doBody(t, handler, http.MethodPost, "/api/onboarding/apply", owner,
		strings.NewReader(`{"template_id":"dev-ops"}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("unconfirmed apply = %d, want 400", rec.Code)
	}
	rec = doBody(t, handler, http.MethodPost, "/api/onboarding/apply", owner,
		strings.NewReader(`{"template_id":"dev-ops","confirm":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("confirmed apply = %d, body %s", rec.Code, rec.Body.String())
	}
	// Second apply is idempotent, not an error or a duplicate.
	rec = doBody(t, handler, http.MethodPost, "/api/onboarding/apply", owner,
		strings.NewReader(`{"template_id":"dev-ops","confirm":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("second apply = %d, body %s", rec.Code, rec.Body.String())
	}
}
