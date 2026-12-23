package miniapp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"ceraa/internal/contextpack"
)

// Business context pack surface. Owner-only with the same re-check as
// onboarding and agents, because packs hold client and company data
// and scope decides which runs may load them. Match preview is also
// owner-only here: it can read any scope's matched sections, which is
// exactly what run-scope matching must not let a group do.

func (s *Server) contextPackService(w http.ResponseWriter, r *http.Request) (*contextpack.Service, bool) {
	if !s.auditOwner(w, r) {
		return nil, false
	}
	if s.cfg.ContextPacks == nil {
		http.Error(w, "Business details are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return nil, false
	}
	return s.cfg.ContextPacks, true
}

func contextPackError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, contextpack.ErrNotOwner):
		writePlainError(w, err, http.StatusForbidden)
	case errors.Is(err, contextpack.ErrNotFound):
		writePlainError(w, err, http.StatusNotFound)
	case errors.Is(err, contextpack.ErrExists):
		writePlainError(w, err, http.StatusConflict)
	case errors.Is(err, contextpack.ErrInvalid):
		writePlainError(w, err, http.StatusBadRequest)
	default:
		writePlainError(w, err, http.StatusInternalServerError)
	}
}

func decodeContextPack(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(into); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) handleContextPacks(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.contextPackService(w, r)
	if !ok {
		return
	}
	packs, err := svc.List(s.cfg.AllowID)
	if err != nil {
		contextPackError(w, err)
		return
	}
	writeJSON(w, map[string]any{"context_packs": packs})
}

func (s *Server) handleContextPackCreate(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.contextPackService(w, r)
	if !ok {
		return
	}
	var in contextpack.Input
	if !decodeContextPack(w, r, &in) {
		return
	}
	pack, err := svc.Create(s.cfg.AllowID, in)
	if err != nil {
		contextPackError(w, err)
		return
	}
	writeJSON(w, map[string]any{"context_pack": pack})
}

func (s *Server) handleContextPackUpdate(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.contextPackService(w, r)
	if !ok {
		return
	}
	var in contextpack.Input
	if !decodeContextPack(w, r, &in) {
		return
	}
	pack, err := svc.Update(s.cfg.AllowID, r.PathValue("id"), in)
	if err != nil {
		contextPackError(w, err)
		return
	}
	writeJSON(w, map[string]any{"context_pack": pack})
}

func (s *Server) handleContextPackSection(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.contextPackService(w, r)
	if !ok {
		return
	}
	var sec contextpack.Section
	if !decodeContextPack(w, r, &sec) {
		return
	}
	pack, err := svc.SetSection(s.cfg.AllowID, r.PathValue("id"), sec)
	if err != nil {
		contextPackError(w, err)
		return
	}
	writeJSON(w, map[string]any{"context_pack": pack})
}

func (s *Server) handleContextPackDelete(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.contextPackService(w, r)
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
		contextPackError(w, err)
		return
	}
	writeJSON(w, map[string]any{"deleted": r.PathValue("id")})
}

func (s *Server) handleContextPackMatch(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.contextPackService(w, r)
	if !ok {
		return
	}
	var req struct {
		Query string `json:"query"`
		Scope string `json:"scope"`
		Cap   int    `json:"cap"`
	}
	if !decodeContextPack(w, r, &req) {
		return
	}
	if req.Scope == "" {
		req.Scope = "owner"
	}
	writeJSON(w, map[string]any{"match": svc.Match(req.Query, req.Scope, req.Cap)})
}
