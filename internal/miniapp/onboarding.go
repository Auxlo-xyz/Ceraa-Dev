package miniapp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"ceraa/internal/onboarding"
)

// Problem-first setup surface. Owner-only with the same re-check as
// the audit and health surfaces, because apply creates scheduled jobs
// and files. Preview writes nothing. Apply requires confirm:true in
// the body, the page's explicit tap on the preview plan; there is no
// route that applies without it.

type onboardingRequest struct {
	BusinessType string `json:"business_type"`
	Problem      string `json:"problem"`
	TemplateID   string `json:"template_id"`
	Step         string `json:"step"`
	Confirm      bool   `json:"confirm"`
}

func (s *Server) onboardingService(w http.ResponseWriter, r *http.Request) (*onboarding.Service, bool) {
	if !s.auditOwner(w, r) {
		return nil, false
	}
	if s.cfg.Onboarding == nil {
		http.Error(w, "Setup is not available here right now. Send /setup in chat.", http.StatusServiceUnavailable)
		return nil, false
	}
	return s.cfg.Onboarding, true
}

func decodeOnboarding(w http.ResponseWriter, r *http.Request) (onboardingRequest, bool) {
	var req onboardingRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return req, false
	}
	return req, true
}

func onboardingError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, onboarding.ErrNotOwner):
		writePlainError(w, err, http.StatusForbidden)
	case errors.Is(err, onboarding.ErrNotConfirmed), errors.Is(err, onboarding.ErrNoTemplate):
		writePlainError(w, err, http.StatusBadRequest)
	default:
		writePlainError(w, err, http.StatusInternalServerError)
	}
}

func (s *Server) handleOnboarding(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.onboardingService(w, r)
	if !ok {
		return
	}
	view, err := svc.View()
	if err != nil {
		onboardingError(w, err)
		return
	}
	writeJSON(w, map[string]any{"onboarding": view})
}

func (s *Server) handleOnboardingProgress(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.onboardingService(w, r)
	if !ok {
		return
	}
	req, ok := decodeOnboarding(w, r)
	if !ok {
		return
	}
	state, err := svc.SaveProgress(s.cfg.AllowID, req.BusinessType, req.Problem, req.TemplateID, req.Step)
	if err != nil {
		onboardingError(w, err)
		return
	}
	writeJSON(w, map[string]any{"state": state})
}

func (s *Server) handleOnboardingPreview(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.onboardingService(w, r)
	if !ok {
		return
	}
	req, ok := decodeOnboarding(w, r)
	if !ok {
		return
	}
	plan, err := svc.Preview(req.TemplateID)
	if err != nil {
		onboardingError(w, err)
		return
	}
	writeJSON(w, map[string]any{"plan": plan})
}

func (s *Server) handleOnboardingApply(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.onboardingService(w, r)
	if !ok {
		return
	}
	req, ok := decodeOnboarding(w, r)
	if !ok {
		return
	}
	plan, err := svc.Apply(s.cfg.AllowID, req.TemplateID, req.Confirm)
	if err != nil {
		onboardingError(w, err)
		return
	}
	writeJSON(w, map[string]any{"plan": plan})
}

func (s *Server) handleOnboardingSkip(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.onboardingService(w, r)
	if !ok {
		return
	}
	state, err := svc.Skip(s.cfg.AllowID)
	if err != nil {
		onboardingError(w, err)
		return
	}
	writeJSON(w, map[string]any{"state": state})
}
