package miniapp

import (
	"net/http"
	"strconv"

	"ceraa/internal/health"
)

// Health surface: the owner's window into the same report `ceraa health`
// prints, collected inside the daemon so poll freshness, tunnel desire,
// and the cached update answer are the live ones. The Handler gate
// already admits only the allowlisted owner; the handler re-checks the
// verified actor anyway, like the audit surface, because a health report
// names paths, provider, and failure detail that must never ride on a
// single layer. Read-only: there is no route here that changes anything.

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromContext(r.Context())
	if !ok || s.cfg.AllowID <= 0 || actor.ID != strconv.FormatInt(s.cfg.AllowID, 10) {
		http.Error(w, "That is not yours to see.", http.StatusForbidden)
		return
	}
	if s.cfg.Health == nil {
		http.Error(w, "How Ceraa is running is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	report, err := s.cfg.Health(r.Context())
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"health": report})
}

// TunnelSnapshot is the tunnel's desired and actual state for the
// health collector: whether the owner is around (desired), the public
// origin when connected, and the service state doctor would report.
func (s *Server) TunnelSnapshot() health.TunnelInput {
	status := TunnelDoctorStatus()
	s.tunnelMu.Lock()
	desired := s.tunnelDesired
	address := ""
	if s.tunnel != nil && !s.tunnel.Gone() {
		address = s.tunnel.Origin()
	}
	s.tunnelMu.Unlock()
	// A recorded origin is not a connected tunnel: forcing Service to
	// connected whenever an address existed made daemon health report a
	// dead desired tunnel as healthy while doctor warned. The service
	// state stands as read, and the shared verdict in internal/health
	// derives the conclusion for daemon, doctor and Mini App alike.
	return health.TunnelInput{
		Enabled:        status.Enabled,
		DisabledReason: status.DisabledReason,
		Desired:        &desired,
		Address:        address,
		Service:        status.Service,
		BinaryPresent:  status.Binary != "",
	}
}
