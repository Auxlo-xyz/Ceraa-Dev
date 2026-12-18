package miniapp

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"ceraa/internal/health"
)

// The health route is owner-only twice over: the Handler gate refuses
// strangers before routing, and the handler re-checks the verified
// actor. These are the three shapes that must hold.
func TestHealthRouteOwnerOnly(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	handler := server.Handler()

	if rec := do(t, handler, http.MethodGet, "/api/health", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated = %d, want 401", rec.Code)
	}
	stranger := initDataFor(t, testToken, testUser+1, 0)
	if rec := do(t, handler, http.MethodGet, "/api/health", stranger); rec.Code != http.StatusForbidden {
		t.Errorf("stranger = %d, want 403", rec.Code)
	}

	owner := initDataFor(t, testToken, testUser, 0)
	if rec := do(t, handler, http.MethodGet, "/api/health", owner); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("owner without a wired collector = %d, want 503", rec.Code)
	}

	server.cfg.Health = func(context.Context) (health.Report, error) {
		return health.Report{
			Status: health.StatusDegraded,
			Checks: []health.Check{{ID: "disk", Name: "Disk", Status: health.StatusDegraded, Summary: "95% used"}},
		}, nil
	}
	rec := do(t, handler, http.MethodGet, "/api/health", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner = %d, body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Health health.Report `json:"health"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Health.Status != health.StatusDegraded || len(body.Health.Checks) != 1 {
		t.Errorf("report = %+v", body.Health)
	}
}
