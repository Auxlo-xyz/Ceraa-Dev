package miniapp

import (
	"net/http"
	"strconv"
	"strings"

	"ceraa/harness/permission"
	"ceraa/internal/auditlog"
)

// Approval receipts API: the owner's list, show and export window into
// sensitive-action approvals, folded from the audit chain. Owner-only
// with the same re-check as the audit surface, and scope filters match
// exactly so a group slice never carries owner receipts. There is no
// write route: receipts are minted by the permission flow itself.

func receiptFilterFromRequest(r *http.Request, defaultLimit int) (auditlog.ReceiptFilter, error) {
	q := r.URL.Query()
	filter := auditlog.ReceiptFilter{
		Limit:     defaultLimit,
		Scope:     strings.TrimSpace(q.Get("scope")),
		ActorID:   strings.TrimSpace(q.Get("actor")),
		Status:    strings.TrimSpace(q.Get("status")),
		SessionID: strings.TrimSpace(q.Get("session")),
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 || limit > 10000 {
			return filter, errInvalidAuditLimit
		}
		filter.Limit = limit
	}
	return filter, nil
}

func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	filter, err := receiptFilterFromRequest(r, 100)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	receipts, err := auditlog.ListReceipts(filter)
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if receipts == nil {
		receipts = []auditlog.Receipt{}
	}
	writeJSON(w, map[string]any{"receipts": receipts})
}

func (s *Server) handleApprovalShow(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	receipt, err := auditlog.GetReceipt(r.PathValue("id"), strings.TrimSpace(r.URL.Query().Get("scope")))
	if err != nil {
		writePlainError(w, err, http.StatusNotFound)
		return
	}
	writeJSON(w, receipt)
}

func (s *Server) handleApprovalsExport(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	filter, err := receiptFilterFromRequest(r, 0)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "csv" {
		http.Error(w, "Pick jsonl or csv for the export, then try again.", http.StatusBadRequest)
		return
	}
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    "approval.exported",
		Actor:   auditlog.Actor{ID: strconv.FormatInt(s.cfg.AllowID, 10), Role: "owner", Source: "miniapp"},
		Scope:   filter.Scope,
		Outcome: format,
		Detail: map[string]string{
			"actor": filter.ActorID, "status": filter.Status, "session": filter.SessionID,
		},
	})
	w.Header().Set("Content-Type", "application/x-ndjson")
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv")
	}
	w.Header().Set("Content-Disposition", "attachment; filename=\"ceraa-approvals."+format+"\"")
	if _, err := auditlog.ExportReceipts(w, filter, format); err != nil {
		return
	}
}

// receiptIDForRequest names the receipt a miniapp permission answer
// settled, for the response body.
func (s *Server) receiptIDForRequest(requestID string) string {
	return permission.ReceiptFor(s.cfg.SessionID, requestID)
}
