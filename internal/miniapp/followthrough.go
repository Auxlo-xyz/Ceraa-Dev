package miniapp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ceraa/harness/followthrough"
)

// Follow-through surface. Owner-only with the same re-check as metrics
// and audit, because items carry the owner's open commitments and a
// decision tap is an instruction. Reads are narrowed to the owner
// scope in the store, and the views below are deliberate projections:
// the raw watch target, watch args, fingerprints, notification
// bookkeeping, and transition history never leave the registry. Only
// the redacted target and the fields the card renders are exposed.

func (s *Server) followThroughStore(w http.ResponseWriter, r *http.Request) (*followthrough.Store, bool) {
	if !s.auditOwner(w, r) {
		return nil, false
	}
	if s.cfg.FollowThrough == nil {
		http.Error(w, "Open things are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return nil, false
	}
	return s.cfg.FollowThrough, true
}

func followThroughError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, followthrough.ErrDecisionNotFound),
		errors.Is(err, followthrough.ErrItemNotFound):
		writePlainError(w, err, http.StatusNotFound)
	case errors.Is(err, followthrough.ErrDecisionNotPending),
		errors.Is(err, followthrough.ErrDuplicateEvent),
		errors.Is(err, followthrough.ErrInvalidTransition):
		// Already answered, superseded, expired, or a duplicate
		// delivery: the decision the page tapped is no longer the
		// live one, so the card refetches instead of retrying.
		writePlainError(w, err, http.StatusConflict)
	case errors.Is(err, followthrough.ErrScopeViolation),
		errors.Is(err, followthrough.ErrAuthorityViolation):
		writePlainError(w, err, http.StatusForbidden)
	case errors.Is(err, followthrough.ErrInvalidDecision),
		errors.Is(err, followthrough.ErrInvalidItem):
		writePlainError(w, err, http.StatusBadRequest)
	default:
		writePlainError(w, err, http.StatusInternalServerError)
	}
}

type followThroughItemView struct {
	ID                   string     `json:"id"`
	Title                string     `json:"title"`
	Objective            string     `json:"objective,omitempty"`
	State                string     `json:"state"`
	BlockerKind          string     `json:"blocker_kind,omitempty"`
	BlockerSummary       string     `json:"blocker_summary,omitempty"`
	WatchKind            string     `json:"watch_kind,omitempty"`
	WatchTargetRedacted  string     `json:"watch_target_redacted,omitempty"`
	NextCheckAt          *time.Time `json:"next_check_at,omitempty"`
	LastCheckedAt        *time.Time `json:"last_checked_at,omitempty"`
	LastChangedAt        *time.Time `json:"last_changed_at,omitempty"`
	LastProbeSummary     string     `json:"last_probe_summary,omitempty"`
	PreparedArtifactRefs []string   `json:"prepared_artifact_refs,omitempty"`
	PrepareHint          string     `json:"prepare_hint,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
}

type followThroughDecisionView struct {
	ID                   string                 `json:"id"`
	FollowThroughID      string                 `json:"follow_through_id"`
	Question             string                 `json:"question"`
	ContextSummary       string                 `json:"context_summary,omitempty"`
	Options              []followthrough.Option `json:"options"`
	RecommendedOptionID  string                 `json:"recommended_option_id,omitempty"`
	RecommendationReason string                 `json:"recommendation_reason,omitempty"`
	PreparedArtifactRefs []string               `json:"prepared_artifact_refs,omitempty"`
	State                string                 `json:"state"`
	CreatedAt            time.Time              `json:"created_at"`
	ExpiresAt            *time.Time             `json:"expires_at,omitempty"`
}

func followThroughTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func followThroughItem(it followthrough.Item) followThroughItemView {
	return followThroughItemView{
		ID:                   it.ID,
		Title:                it.Title,
		Objective:            it.Objective,
		State:                string(it.State),
		BlockerKind:          string(it.BlockerKind),
		BlockerSummary:       it.BlockerSummary,
		WatchKind:            string(it.WatchKind),
		WatchTargetRedacted:  it.WatchTargetRedacted,
		NextCheckAt:          followThroughTime(it.NextCheckAt),
		LastCheckedAt:        followThroughTime(it.LastCheckedAt),
		LastChangedAt:        followThroughTime(it.LastChangedAt),
		LastProbeSummary:     it.LastProbeSummary,
		PreparedArtifactRefs: it.PreparedArtifactRefs,
		PrepareHint:          it.PrepareHint,
		CreatedAt:            it.CreatedAt,
		UpdatedAt:            it.UpdatedAt,
		ExpiresAt:            followThroughTime(it.ExpiresAt),
	}
}

func followThroughDecision(d followthrough.Decision) followThroughDecisionView {
	return followThroughDecisionView{
		ID:                   d.ID,
		FollowThroughID:      d.FollowThroughID,
		Question:             d.Question,
		ContextSummary:       d.ContextSummary,
		Options:              d.Options,
		RecommendedOptionID:  d.RecommendedOptionID,
		RecommendationReason: d.RecommendationReason,
		PreparedArtifactRefs: d.PreparedArtifactRefs,
		State:                string(d.State),
		CreatedAt:            d.CreatedAt,
		ExpiresAt:            followThroughTime(d.ExpiresAt),
	}
}

// handleFollowThrough returns the owner's open items and pending
// decisions in one call, so the card renders from a single fetch.
// Done and expired items and settled decisions stay in the registry
// for audit; they are not open commitments and do not render.
func (s *Server) handleFollowThrough(w http.ResponseWriter, r *http.Request) {
	store, ok := s.followThroughStore(w, r)
	if !ok {
		return
	}
	items, err := store.ListItems(followthrough.ScopeOwner)
	if err != nil {
		followThroughError(w, err)
		return
	}
	decisions, err := store.ListDecisions(followthrough.ScopeOwner)
	if err != nil {
		followThroughError(w, err)
		return
	}
	itemViews := make([]followThroughItemView, 0, len(items))
	for _, it := range items {
		if it.Open() {
			itemViews = append(itemViews, followThroughItem(it))
		}
	}
	decisionViews := make([]followThroughDecisionView, 0, len(decisions))
	for _, d := range decisions {
		if d.State == followthrough.DecisionPending {
			decisionViews = append(decisionViews, followThroughDecision(d))
		}
	}
	writeJSON(w, map[string]any{
		"items":     itemViews,
		"decisions": decisionViews,
	})
}

type followThroughAnswerRequest struct {
	OptionID string `json:"option_id"`
	// EventID is optional duplicate-delivery protection: a client
	// that retries with the same event id cannot resume twice.
	EventID string `json:"event_id,omitempty"`
}

// handleFollowThroughAnswer records one option tap. The store binds
// the answer to the owner scope and refuses answered, superseded, and
// expired decisions, which surface here as 409 so the card refetches
// the live state instead of presenting a stale choice as taken.
func (s *Server) handleFollowThroughAnswer(w http.ResponseWriter, r *http.Request) {
	store, ok := s.followThroughStore(w, r)
	if !ok {
		return
	}
	var req followThroughAnswerRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.OptionID) == "" {
		http.Error(w, "Pick a choice first, then try again.", http.StatusBadRequest)
		return
	}
	answeredBy := "miniapp:" + strconv.FormatInt(s.cfg.AllowID, 10)
	decision, item, option, err := store.AnswerDecisionEvent(
		strings.TrimSpace(req.EventID),
		r.PathValue("id"),
		req.OptionID,
		followthrough.ScopeOwner,
		answeredBy,
	)
	if err != nil {
		followThroughError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"decision": followThroughDecision(decision),
		"item":     followThroughItem(item),
		"option":   option,
	})
}
