package miniapp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ceraa/internal/metrics"
	"ceraa/internal/proactivity"
)

// Metrics and rhythm surface. Owner-only with the same re-check as
// audit and context packs, because metric records are business
// numbers and the rhythm plants scheduled jobs. Scope narrows every
// read further; a group-scoped report never carries owner numbers.
// Rhythm apply requires confirm=true in the body: preview is a
// separate route and schedules nothing.

func (s *Server) metricsService(w http.ResponseWriter, r *http.Request) (*metrics.Service, bool) {
	if !s.auditOwner(w, r) {
		return nil, false
	}
	if s.cfg.Metrics == nil {
		http.Error(w, "Your numbers are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return nil, false
	}
	return s.cfg.Metrics, true
}

func metricsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, metrics.ErrNotOwner), errors.Is(err, metrics.ErrConfirm):
		writePlainError(w, err, http.StatusForbidden)
	case errors.Is(err, metrics.ErrNotFound):
		writePlainError(w, err, http.StatusNotFound)
	case errors.Is(err, metrics.ErrInvalid):
		writePlainError(w, err, http.StatusBadRequest)
	default:
		writePlainError(w, err, http.StatusInternalServerError)
	}
}

func decodeMetrics(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(into); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return false
	}
	return true
}

// handleMetrics returns records for one scope plus the rhythm config,
// so the card renders from one call.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.metricsService(w, r)
	if !ok {
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	records, err := svc.List(s.cfg.AllowID, scope)
	if err != nil {
		metricsError(w, err)
		return
	}
	rhythm, err := svc.Rhythm(s.cfg.AllowID)
	if err != nil {
		metricsError(w, err)
		return
	}
	report, err := svc.ReportFor(s.cfg.AllowID, scope, "", nil)
	if err != nil {
		metricsError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"metrics": records,
		"rhythm":  rhythm,
		"report":  report,
	})
}

func (s *Server) handleMetricCreate(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.metricsService(w, r)
	if !ok {
		return
	}
	var in metrics.Input
	if !decodeMetrics(w, r, &in) {
		return
	}
	rec, err := svc.Add(s.cfg.AllowID, in)
	if err != nil {
		metricsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"metric": rec})
}

func (s *Server) handleMetricDelete(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.metricsService(w, r)
	if !ok {
		return
	}
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if !decodeMetrics(w, r, &body) {
		return
	}
	if !body.Confirm {
		http.Error(w, "Confirm the delete first, then try again.", http.StatusForbidden)
		return
	}
	if err := svc.Delete(s.cfg.AllowID, r.PathValue("id")); err != nil {
		metricsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"deleted": r.PathValue("id")})
}

type rhythmRequest struct {
	Config  metrics.RhythmConfig `json:"config"`
	Confirm bool                 `json:"confirm"`
}

func (s *Server) handleRhythmPreview(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.metricsService(w, r)
	if !ok {
		return
	}
	var req rhythmRequest
	if !decodeMetrics(w, r, &req) {
		return
	}
	plan, err := svc.Preview(s.cfg.AllowID, req.Config)
	if err != nil {
		metricsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"plan": plan})
}

func (s *Server) handleRhythmApply(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.metricsService(w, r)
	if !ok {
		return
	}
	var req rhythmRequest
	if !decodeMetrics(w, r, &req) {
		return
	}
	plan, err := svc.Apply(s.cfg.AllowID, req.Config, req.Confirm)
	if err != nil {
		metricsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"plan": plan})
}

// handleRhythmDraft generates one draft now. Draft only: it returns
// the text to the owner and sends nothing anywhere.
func (s *Server) handleRhythmDraft(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.metricsService(w, r)
	if !ok {
		return
	}
	var body struct {
		Kind string `json:"kind"`
	}
	if !decodeMetrics(w, r, &body) {
		return
	}
	inputs, err := svc.GatherInputs(body.Kind, nil)
	if err != nil {
		metricsError(w, err)
		return
	}
	if s.cfg.Health != nil {
		if report, err := s.cfg.Health(r.Context()); err == nil {
			inputs.Health = &report
		}
	}
	inputs.FollowThrough = proactivity.DigestLines(body.Kind, time.Now())
	writeJSON(w, map[string]any{"draft": metrics.BuildDraft(inputs)})
}
