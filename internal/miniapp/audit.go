package miniapp

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"ceraa/internal/auditlog"
)

// Audit surface: the owner's read and export window into the audit log.
// The Handler gate already admits only the allowlisted owner; these
// handlers re-check the verified actor against AllowID anyway, because an
// export of who did what must never ride on a single layer. There is no
// write route: the log is append-only from the run paths, and a dashboard
// that could edit it would defeat it.

func (s *Server) auditOwner(w http.ResponseWriter, r *http.Request) bool {
	actor, ok := actorFromContext(r.Context())
	if !ok || s.cfg.AllowID <= 0 || actor.ID != strconv.FormatInt(s.cfg.AllowID, 10) {
		http.Error(w, "That is not yours to change, so nothing changed.", http.StatusForbidden)
		return false
	}
	return true
}

func auditFilterFromRequest(r *http.Request, defaultLimit int) (auditlog.Filter, error) {
	q := r.URL.Query()
	filter := auditlog.Filter{
		Limit:     defaultLimit,
		Type:      strings.TrimSpace(q.Get("type")),
		Scope:     strings.TrimSpace(q.Get("scope")),
		ActorID:   strings.TrimSpace(q.Get("actor")),
		SessionID: strings.TrimSpace(q.Get("session")),
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 || limit > 10000 {
			return filter, errInvalidAuditLimit
		}
		filter.Limit = limit
	}
	if raw := strings.TrimSpace(q.Get("since")); raw != "" {
		since, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			if since, err = time.Parse("2006-01-02", raw); err != nil {
				return filter, errInvalidAuditSince
			}
		}
		filter.Since = since
	}
	return filter, nil
}

var (
	errInvalidAuditLimit = &auditRequestError{"limit must be between 0 and 10000"}
	errInvalidAuditSince = &auditRequestError{"since must be an RFC3339 time or YYYY-MM-DD date"}
)

type auditRequestError struct{ msg string }

func (e *auditRequestError) Error() string { return e.msg }

// handleAudit lists recent audit events, newest window in chronological
// order. The scope parameter filters exactly, so a group export never
// carries owner events.
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	filter, err := auditFilterFromRequest(r, 100)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	events, err := auditlog.Read(filter)
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if events == nil {
		events = []auditlog.Event{}
	}
	count, head, verifyErr := auditlog.Verify()
	body := map[string]any{
		"events":      events,
		"chain_count": count,
		"chain_head":  head,
		"chain_ok":    verifyErr == nil,
	}
	if verifyErr != nil {
		body["chain_error"] = verifyErr.Error()
	}
	writeJSON(w, body)
}

// handleAuditExport downloads the filtered log as JSON lines or CSV.
func (s *Server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	filter, err := auditFilterFromRequest(r, 0)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "csv" {
		http.Error(w, "Pick jsonl or csv, then try again.", http.StatusBadRequest)
		return
	}
	// Record the export itself before streaming, so the trail shows who
	// took a copy and what slice they took. The export therefore includes
	// its own record.
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    "audit.exported",
		Actor:   auditlog.Actor{ID: strconv.FormatInt(s.cfg.AllowID, 10), Role: "owner", Source: "miniapp"},
		Scope:   filter.Scope,
		Outcome: format,
		Detail: map[string]string{
			"type": filter.Type, "actor": filter.ActorID, "session": filter.SessionID,
		},
	})
	w.Header().Set("Content-Type", "application/x-ndjson")
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv")
	}
	w.Header().Set("Content-Disposition", "attachment; filename=\"ceraa-audit."+format+"\"")
	if _, err := auditlog.Export(w, filter, format); err != nil {
		// Headers may already be sent; there is no honest status left to
		// send, so the truncated download is the signal.
		return
	}
}
