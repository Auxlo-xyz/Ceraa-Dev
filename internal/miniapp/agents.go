package miniapp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"ceraa/internal/namedagents"
)

// Named agents surface. Owner-only with the same re-check as audit,
// health, and onboarding, because create and update change roles,
// scopes, bindings, and caps, and handoffs queue work into another
// agent's session. The service re-checks the owner id on every call
// as well, so the route gate is not the only line.

func (s *Server) agentsService(w http.ResponseWriter, r *http.Request) (*namedagents.Service, bool) {
	if !s.auditOwner(w, r) {
		return nil, false
	}
	if s.cfg.Agents == nil {
		http.Error(w, "Named agents are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return nil, false
	}
	return s.cfg.Agents, true
}

func agentsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, namedagents.ErrNotOwner):
		writePlainError(w, err, http.StatusForbidden)
	case errors.Is(err, namedagents.ErrNotFound), errors.Is(err, namedagents.ErrHandoff):
		writePlainError(w, err, http.StatusNotFound)
	case errors.Is(err, namedagents.ErrExists):
		writePlainError(w, err, http.StatusConflict)
	case errors.Is(err, namedagents.ErrInvalid), errors.Is(err, namedagents.ErrOverride),
		errors.Is(err, namedagents.ErrScope), errors.Is(err, namedagents.ErrNotConfirmed):
		writePlainError(w, err, http.StatusBadRequest)
	default:
		writePlainError(w, err, http.StatusInternalServerError)
	}
}

func decodeAgents(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(into); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	agents, err := svc.List(s.cfg.AllowID)
	if err != nil {
		agentsError(w, err)
		return
	}
	handoffs, err := svc.Handoffs(s.cfg.AllowID, "")
	if err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"agents": agents, "handoffs": handoffs, "profiles": namedagents.Profiles(),
	})
}

func (s *Server) handleAgentCreate(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	var in namedagents.Input
	if !decodeAgents(w, r, &in) {
		return
	}
	agent, err := svc.Create(s.cfg.AllowID, in)
	if err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"agent": agent})
}

func (s *Server) handleAgentUpdate(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	var in namedagents.Input
	if !decodeAgents(w, r, &in) {
		return
	}
	agent, err := svc.Update(s.cfg.AllowID, r.PathValue("id"), in)
	if err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"agent": agent})
}

func (s *Server) handleAgentDelete(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	var req struct {
		Confirm bool `json:"confirm"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req)
	}
	if !req.Confirm {
		http.Error(w, "Confirm the delete first, then try again.", http.StatusBadRequest)
		return
	}
	if err := svc.Delete(s.cfg.AllowID, r.PathValue("id")); err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"deleted": r.PathValue("id")})
}

type handoffRequest struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Message string `json:"message"`
}

func (s *Server) handleAgentHandoff(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	var req handoffRequest
	if !decodeAgents(w, r, &req) {
		return
	}
	h, err := svc.QueueHandoff(s.cfg.AllowID, req.From, req.To, req.Message)
	if err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"handoff": h})
}

func (s *Server) handleAgentHandoffApprove(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	h, err := svc.ApproveHandoff(s.cfg.AllowID, r.PathValue("id"))
	if err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"handoff": h})
}

func (s *Server) handleAgentMorningReview(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.agentsService(w, r)
	if !ok {
		return
	}
	var req struct {
		Cron    string `json:"cron"`
		Confirm bool   `json:"confirm"`
	}
	if !decodeAgents(w, r, &req) {
		return
	}
	jobID, created, err := svc.InstallMorningReview(s.cfg.AllowID, r.PathValue("id"), req.Cron, req.Confirm)
	if err != nil {
		agentsError(w, err)
		return
	}
	writeJSON(w, map[string]any{"job_id": jobID, "created": created})
}
