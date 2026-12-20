package miniapp

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/metrics"
)

// Metrics and rhythm routes are owner-only; a source is required to
// record, scope narrows reads, and rhythm apply needs confirm.
func TestMetricsRoutesOwnerOnlyAndSourced(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	dir := t.TempDir()
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(dir, "audit.jsonl"))
	server.cfg.Metrics = &metrics.Service{
		Path:          filepath.Join(dir, "metrics.json"),
		OwnerID:       testUser,
		SchedulerFile: filepath.Join(dir, "scheduler.json"),
	}
	handler := server.Handler()
	owner := initDataFor(t, testToken, testUser, 0)
	stranger := initDataFor(t, testToken, testUser+1, 0)

	if rec := do(t, handler, http.MethodGet, "/api/metrics", stranger); rec.Code != http.StatusForbidden {
		t.Errorf("stranger list = %d, want 403", rec.Code)
	}
	unsourced := `{"name":"Revenue","value":10,"unit":"USD","period":{"label":"2026-W51"},"computed_by":"sheet"}`
	if rec := doBody(t, handler, http.MethodPost, "/api/metrics", owner, strings.NewReader(unsourced)); rec.Code != http.StatusBadRequest {
		t.Errorf("unsourced create = %d, want 400, body %s", rec.Code, rec.Body.String())
	}
	sourced := `{"name":"Revenue","value":10,"unit":"USD","period":{"label":"2026-W51"},"source":{"kind":"file","ref":"books.csv"},"computed_by":"sheet","confidence":"high","max_age_hours":48}`
	if rec := doBody(t, handler, http.MethodPost, "/api/metrics", owner, strings.NewReader(sourced)); rec.Code != http.StatusOK {
		t.Fatalf("sourced create = %d, body %s", rec.Code, rec.Body.String())
	}
	rec := do(t, handler, http.MethodGet, "/api/metrics?scope=telegram-group:-100", owner)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Revenue") {
		t.Fatalf("group scope leaked owner metric = %d, body %s", rec.Code, rec.Body.String())
	}
	rec = do(t, handler, http.MethodGet, "/api/metrics", owner)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[source: file:books.csv;") {
		t.Fatalf("owner list = %d, body %s", rec.Code, rec.Body.String())
	}

	preview := `{"config":{"enabled":{"morning":true},"timezone":"America/Toronto"}}`
	rec = doBody(t, handler, http.MethodPost, "/api/rhythm/preview", owner, strings.NewReader(preview))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rhythm-morning") {
		t.Fatalf("preview = %d, body %s", rec.Code, rec.Body.String())
	}
	if rec := doBody(t, handler, http.MethodPost, "/api/rhythm/apply", owner, strings.NewReader(preview)); rec.Code != http.StatusForbidden {
		t.Errorf("unconfirmed apply = %d, want 403", rec.Code)
	}
	apply := `{"config":{"enabled":{"morning":true},"timezone":"America/Toronto"},"confirm":true}`
	for i := 0; i < 2; i++ {
		rec = doBody(t, handler, http.MethodPost, "/api/rhythm/apply", owner, strings.NewReader(apply))
		if rec.Code != http.StatusOK {
			t.Fatalf("apply %d = %d, body %s", i, rec.Code, rec.Body.String())
		}
	}
	rec = doBody(t, handler, http.MethodPost, "/api/rhythm/draft", owner, strings.NewReader(`{"kind":"morning"}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Draft only") {
		t.Fatalf("draft = %d, body %s", rec.Code, rec.Body.String())
	}
}
