package miniapp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// Control surface: the dashboard's read and write API.
//
// Every handler here is thin by design: it parses the request, calls one
// injected Config function, and writes the result. The implementations live
// with the bot that owns the stores, because this package must never import a
// frontend package and a reader that has been admitted still cannot reach a
// tool through here. A nil function is a 503, the same answer Settings gives
// when a surface does not expose it, so a build without the wiring reports
// itself instead of failing in a way that looks like an empty account.

// ProviderEntry is one stored provider profile, without any credential. The
// key behind a profile is never in this response for the same reason secret
// values are never listed: a surface that can show one has a leak it has not
// had yet.
type ProviderEntry struct {
	ID            string `json:"id"`
	Endpoint      string `json:"endpoint"`
	Model         string `json:"model"`
	Reasoning     string `json:"reasoning,omitempty"`
	ContextLimit  int    `json:"context_limit,omitempty"`
	OutputCap     int    `json:"output_cap,omitempty"`
	CacheMode     string `json:"cache_mode,omitempty"`
	PricingUsable bool   `json:"pricing_usable"`
	HasKey        bool   `json:"has_key"`
	// Subscription marks a built-in OAuth/subscription-bound profile.
	// Its endpoint and credential are managed by sign-in, so the
	// dashboard offers no profile edit pencil for it.
	Subscription bool `json:"subscription,omitempty"`
	// Models is the model list this profile's grant is known to serve
	// (subscription profiles). Empty for a plain endpoint profile: the
	// dashboard then offers known models and manual entry instead of
	// inventing a catalog the endpoint never stated.
	Models []string `json:"models,omitempty"`
}

// ToolEntry names one tool the runner can offer the model.
type ToolEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// McpEntry is one installed mcp as the Tools board renders it:
// which lane put it there, whether its child is up, and what it serves.
// Credentials and env values never ride along.
type McpEntry struct {
	Name     string   `json:"name"`
	Auto     bool     `json:"auto"`
	Enabled  bool     `json:"enabled"`
	Ready    bool     `json:"ready"`
	Note     string   `json:"note,omitempty"`
	Source   string   `json:"source,omitempty"`
	Version  string   `json:"version,omitempty"`
	Digest   string   `json:"digest,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	Deferred bool     `json:"deferred"`
}

// SubscriptionEntry is one subscription provider's sign-in state. There is
// no account identifier: no cheap source names the account, so the page shows
// signed-in state and which provider is active rather than a name it cannot
// verify.
type SubscriptionEntry struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	SignedIn bool   `json:"signed_in"`
	Active   bool   `json:"active"`
}

// SubscriptionFlow is one subscription sign-in attempt as the sheet renders
// it: state, the code and link for device flows, and whether a paste-back
// value is needed. Credentials never ride along.
type SubscriptionFlow struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	SignedIn        bool   `json:"signed_in"`
	Active          bool   `json:"active"`
	Status          string `json:"status"`
	UserCode        string `json:"user_code,omitempty"`
	VerificationURL string `json:"verification_url,omitempty"`
	NeedsPaste      bool   `json:"needs_paste,omitempty"`
	Message         string `json:"message,omitempty"`
	// Models is the live model list fetched when the sheet opens, Model
	// is the model configured for this provider, and NeedsModel says
	// activation cannot land until the user picks one. The sheet shows
	// its picker from these three; no credential rides along.
	Models     []string `json:"models,omitempty"`
	Model      string   `json:"model,omitempty"`
	NeedsModel bool     `json:"needs_model,omitempty"`
}

// SecretEntry names one stored user secret with its length, never its value.
type SecretEntry struct {
	Name   string `json:"name"`
	Length string `json:"length"`
}

// SkillEntry is one saved skill: its folder name under the skills directory
// and the first line of its SKILL.md.
type SkillEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ScheduleJob is one cron job. The prompt is included because a schedule
// nobody can read back is a schedule nobody can audit.
type ScheduleJob struct {
	ID       string `json:"id"`
	Cron     string `json:"cron"`
	Task     string `json:"task"`
	Session  string `json:"session,omitempty"`
	LastRun  string `json:"last_run,omitempty"`
	LastStat string `json:"last_status,omitempty"`
}

// FileEntry is one directory member for the file browser.
type FileEntry struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"is_dir"`
}

// SnapshotEntry is one file snapshot: what was captured and when. Snapshots
// are file-level, not session-scoped, so the page shows recent ones rather
// than attributing them to a session they were never linked to.
type SnapshotEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Time  string `json:"time"`
}

// WorktreeEntry is one git worktree of the mounted project. Branch is the
// short name when the worktree is on a branch; Detached, Bare, Prunable and
// Locked mirror git's own porcelain flags so the page can show why a path
// cannot be used instead of silently omitting it.
type WorktreeEntry struct {
	Path     string `json:"path"`
	Head     string `json:"head,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Detached bool   `json:"detached,omitempty"`
	Bare     bool   `json:"bare,omitempty"`
	Prunable bool   `json:"prunable,omitempty"`
	Locked   bool   `json:"locked,omitempty"`
}

// WorktreeList is the worktree answer: Git false when the mounted root is
// not a repository, so an empty state is distinguishable from a failure.
type WorktreeList struct {
	Git       bool            `json:"git"`
	Root      string          `json:"root"`
	Worktrees []WorktreeEntry `json:"worktrees"`
}

// TodoEntry is one session todo. Done means completed; anything else is open,
// because the store's statuses beyond completed are degrees of open.
type TodoEntry struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// GoalEntry is the simplified goal record: objective, plan string, status,
// and reason. Legacy todo rows ride beside it for older sessions.
type GoalEntry struct {
	Objective string `json:"objective"`
	Plan      string `json:"plan,omitempty"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

// GroupEntry is one Telegram group as the dashboard renders it. ChatID is
// a string: supergroup ids outgrow exact JSON numbers in a browser, and a
// rounded id would toggle the wrong group. DailyCap is resolved (-1 is
// unlimited); CapIsDefault says the owner never set one.
type GroupEntry struct {
	ChatID       string `json:"chat_id"`
	Title        string `json:"title"`
	Enabled      bool   `json:"enabled"`
	Approved     bool   `json:"approved"`
	Present      bool   `json:"present"`
	AnswerAll    bool   `json:"answer_all"`
	DailyCap     int    `json:"daily_cap"`
	CapIsDefault bool   `json:"cap_is_default"`
	UsedToday    int    `json:"used_today"`
	Sessions     int    `json:"sessions"`
	Topics       int    `json:"topics"`
}

// GroupUpdate is a partial group write; nil fields are left alone.
type GroupUpdate struct {
	ChatID    string `json:"chat_id"`
	Enabled   *bool  `json:"enabled"`
	AnswerAll *bool  `json:"answer_all"`
	DailyCap  *int   `json:"daily_cap"`
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Meta == nil {
		http.Error(w, "That detail is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"meta": s.cfg.Meta()})
}

func (s *Server) handleSubscriptions(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Subscriptions == nil {
		http.Error(w, "Sign-ins are not available here right now. Try Provider in the chat menu.", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Subscriptions()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []SubscriptionEntry{}
	}
	writeJSON(w, map[string]any{"subscriptions": entries})
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Catalog == nil {
		http.Error(w, "The model list is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	snapshot, err := s.cfg.Catalog()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if snapshot == nil {
		snapshot = map[string]any{}
	}
	writeJSON(w, map[string]any{"catalog": snapshot})
}

func (s *Server) handleRefreshCatalog(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RefreshCatalog == nil {
		http.Error(w, "The model list cannot be refreshed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	snapshot, err := s.cfg.RefreshCatalog()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if snapshot == nil {
		snapshot = map[string]any{}
	}
	writeJSON(w, map[string]any{"catalog": snapshot})
}

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Providers == nil {
		http.Error(w, "Providers are not available here right now. Try Provider in the chat menu.", http.StatusServiceUnavailable)
		return
	}
	active, list, err := s.cfg.Providers()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if list == nil {
		list = []ProviderEntry{}
	}
	writeJSON(w, map[string]any{"active": active, "providers": list})
}

func (s *Server) handleProviderModels(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ProviderModels == nil {
		http.Error(w, "Provider models are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	models, source, err := s.cfg.ProviderModels(ctx, strings.TrimSpace(r.PathValue("id")))
	if models == nil {
		models = []string{}
	}
	body := map[string]any{"models": models, "source": source}
	if err != nil {
		body["error"] = plainErrorText(err, http.StatusBadGateway)
	}
	writeJSON(w, body)
}

func (s *Server) handleSetActiveProvider(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetActiveProvider == nil {
		http.Error(w, "Providers cannot be changed here right now. Try Provider in the chat menu.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Active string `json:"active"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Active) == "" {
		http.Error(w, "Pick a provider first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetActiveProvider(strings.TrimSpace(body.Active)); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.handleProviders(w, r)
}

func (s *Server) handleSaveProvider(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SaveProvider == nil {
		http.Error(w, "Providers cannot be changed here right now. Try Provider in the chat menu.", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "Pick a provider first, then try again.", http.StatusBadRequest)
		return
	}
	var profile map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&profile); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SaveProvider(id, profile); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.handleProviders(w, r)
}

func (s *Server) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DeleteProvider == nil {
		http.Error(w, "Providers cannot be changed here right now. Try Provider in the chat menu.", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "Pick a provider first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.DeleteProvider(id); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.handleProviders(w, r)
}

func (s *Server) handleRunParams(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RunParams == nil {
		http.Error(w, "Those settings are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	params := s.cfg.RunParams()
	if params == nil {
		params = map[string]any{}
	}
	writeJSON(w, map[string]any{"params": params})
}

func (s *Server) handleSetRunParams(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetRunParams == nil {
		http.Error(w, "Those settings cannot be changed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Params map[string]any `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if len(body.Params) == 0 {
		http.Error(w, "Nothing changed. Edit a setting first, then save.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetRunParams(body.Params); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.handleRunParams(w, r)
}

// handleMcps serves the mcp roster for the Tools board. Read-only:
// the roster names what runs, never what runs it with.
func (s *Server) handleMcps(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Mcps == nil {
		http.Error(w, "Connected tools are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	mcps := s.cfg.Mcps()
	if mcps == nil {
		mcps = []McpEntry{}
	}
	writeJSON(w, map[string]any{"mcps": mcps})
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Tools == nil {
		http.Error(w, "Tools are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	allowed, inventory, err := s.cfg.Tools()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if allowed == nil {
		allowed = []string{}
	}
	if inventory == nil {
		inventory = []ToolEntry{}
	}
	writeJSON(w, map[string]any{"always_allow": allowed, "inventory": inventory})
}

func (s *Server) handleSetToolAllowed(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetToolAllowed == nil {
		http.Error(w, "Tools cannot be changed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Name    string `json:"name"`
		Allowed *bool  `json:"allowed"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Name) == "" || body.Allowed == nil {
		http.Error(w, "Name the tool and whether it is allowed, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetToolAllowed(strings.TrimSpace(body.Name), *body.Allowed); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.handleTools(w, r)
}

func (s *Server) handleCompaction(w http.ResponseWriter, r *http.Request) {
	if s.cfg.TriggerCompaction == nil {
		http.Error(w, "Tidying memory is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body)
	report, err := s.cfg.TriggerCompaction(strings.TrimSpace(body.SessionID))
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	if report == nil {
		report = map[string]any{}
	}
	writeJSON(w, map[string]any{"compaction": report})
}

// handleTimezone records the browser's zone, the one user fact Telegram never
// carries. The next message stamps it on the session.
func (s *Server) handleTimezone(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetTimezone == nil {
		http.Error(w, "The timezone cannot be set here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Timezone string `json:"timezone"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body)
	zone := strings.TrimSpace(body.Timezone)
	if zone == "" || len(zone) > 64 {
		http.Error(w, "Use a timezone name like Africa/Lagos, Europe/Berlin, America/Toronto, Asia/Tokyo, or Australia/Sydney.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetTimezone(zone); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"timezone": zone})
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Skills == nil {
		http.Error(w, "Saved skills are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	skills, err := s.cfg.Skills()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if skills == nil {
		skills = []SkillEntry{}
	}
	writeJSON(w, map[string]any{"skills": skills})
}

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Schedules == nil {
		http.Error(w, "Schedules are not available here right now. Try /schedule in chat.", http.StatusServiceUnavailable)
		return
	}
	jobs, err := s.cfg.Schedules()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if jobs == nil {
		jobs = []ScheduleJob{}
	}
	writeJSON(w, map[string]any{"jobs": jobs})
}

func (s *Server) handleAddSchedule(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AddSchedule == nil {
		http.Error(w, "Schedules cannot be changed here right now. Try /schedule in chat.", http.StatusServiceUnavailable)
		return
	}
	var job map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&job); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	id, err := s.cfg.AddSchedule(job)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"id": id, "added": true})
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DeleteSchedule == nil {
		http.Error(w, "Schedules cannot be changed here right now. Try /schedule in chat.", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "Pick a schedule first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.DeleteSchedule(id); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"id": id, "deleted": true})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Stats == nil {
		http.Error(w, "Your numbers are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	stats, err := s.cfg.Stats()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if stats == nil {
		stats = map[string]any{}
	}
	writeJSON(w, map[string]any{"stats": stats})
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Activity == nil {
		http.Error(w, "Activity is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	activity, err := s.cfg.Activity()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if activity == nil {
		activity = map[string]any{}
	}
	writeJSON(w, map[string]any{"activity": activity})
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Files == nil {
		http.Error(w, "Files are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Files(r.URL.Query().Get("path"))
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	if entries == nil {
		entries = []FileEntry{}
	}
	writeJSON(w, map[string]any{"files": entries})
}

// handleFileRead serves one file's text for the dashboard editor. The wiring
// owns the roots and the caps; here a missing function answers 503 and a
// refused path answers 400 with the wiring's reason, so the page can show the
// actual refusal instead of a generic failure.
func (s *Server) handleFileRead(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ReadFile == nil {
		http.Error(w, "The file editor is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		http.Error(w, "Name a file first, then try again.", http.StatusBadRequest)
		return
	}
	content, err := s.cfg.ReadFile(rel)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"path": rel, "content": content})
}

// handleFileWrite stores one file's text. The body is a JSON object with the
// path and the full content; the wiring caps the size, so the reader only has
// to stop a hostile client from streaming in without bound.
func (s *Server) handleFileWrite(w http.ResponseWriter, r *http.Request) {
	if s.cfg.WriteFile == nil {
		http.Error(w, "The file editor is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if body.Path == "" {
		http.Error(w, "Name a file first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.WriteFile(body.Path, body.Content); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"path": body.Path, "written": true})
}

// handleFileDelete removes one file. The body is a JSON object with the path,
// the same shape the write path takes, and the wiring owns the roots: a
// refused path answers 400 with its reason, so the page can show why.
func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DeleteFile == nil {
		http.Error(w, "The file editor is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if body.Path == "" {
		http.Error(w, "Name a file first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.DeleteFile(body.Path); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"path": body.Path, "deleted": true})
}

// DiffHunk is one contiguous run of changes between a file's saved text and
// the editor's buffer. Starts are 1-based line numbers on their own side;
// OldLines and NewLines are the hunk's lines in order, counts their length.
// Tightly grouped changes keep the shared lines between them inside the hunk
// as context, so a hunk's old lines are always contiguous in the base. A
// client can therefore rebuild the full merged text from the base plus
// whichever hunks it chose to keep: walk the base lines, and at each hunk
// emit the hunk's lines (the new ones when the hunk is kept, the old ones
// when it is rejected) and skip the hunk's old lines.
type DiffHunk struct {
	OldStart int      `json:"old_start"`
	OldCount int      `json:"old_count"`
	NewStart int      `json:"new_start"`
	NewCount int      `json:"new_count"`
	OldLines []string `json:"old_lines"`
	NewLines []string `json:"new_lines"`
}

const (
	diffEqual  = 0
	diffDelete = 1
	diffAdd    = 2
	// Two runs of changes separated by at most this many shared lines stay
	// one hunk, so a tight cluster reads as one edit instead of three.
	hunkGapLines = 3
	// The dynamic-programming budget over the changed middle. A middle wider
	// than this falls back to one replace hunk rather than an LCS whose table
	// would outgrow the request it serves.
	diffLCSLimit = 600
)

// fileDiff computes the review hunks between a file's saved text and the
// editor's buffer. Splitting on "\n" keeps a trailing "" on both sides
// symmetrically, so the line indices match the page's split and the client's
// merge reconstruction stays exact.
func fileDiff(base, work string) []DiffHunk {
	oldLines := strings.Split(base, "\n")
	newLines := strings.Split(work, "\n")
	// Shared head and tail are trimmed before the LCS runs, so an edit far
	// into a long file never pays a table over the whole file.
	lo := 0
	for lo < len(oldLines) && lo < len(newLines) && oldLines[lo] == newLines[lo] {
		lo++
	}
	hi := 0
	for hi < len(oldLines)-lo && hi < len(newLines)-lo && oldLines[len(oldLines)-1-hi] == newLines[len(newLines)-1-hi] {
		hi++
	}
	om := oldLines[lo : len(oldLines)-hi]
	nm := newLines[lo : len(newLines)-hi]
	if len(om) == 0 && len(nm) == 0 {
		return nil
	}
	var ops []int
	if len(om) > diffLCSLimit || len(nm) > diffLCSLimit {
		// One replace hunk: every middle line deleted, every replacement
		// added. Coarse, but honest about what changed and cheap.
		for range om {
			ops = append(ops, diffDelete)
		}
		for range nm {
			ops = append(ops, diffAdd)
		}
	} else {
		m, n := len(om), len(nm)
		table := make([][]int, m+1)
		for i := range table {
			table[i] = make([]int, n+1)
		}
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				switch {
				case om[i] == nm[j]:
					table[i][j] = table[i+1][j+1] + 1
				case table[i+1][j] >= table[i][j+1]:
					table[i][j] = table[i+1][j]
				default:
					table[i][j] = table[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m && j < n {
			switch {
			case om[i] == nm[j]:
				ops = append(ops, diffEqual)
				i++
				j++
			case table[i+1][j] >= table[i][j+1]:
				ops = append(ops, diffDelete)
				i++
			default:
				ops = append(ops, diffAdd)
				j++
			}
		}
		for ; i < m; i++ {
			ops = append(ops, diffDelete)
		}
		for ; j < n; j++ {
			ops = append(ops, diffAdd)
		}
	}
	var hunks []DiffHunk
	var cur *DiffHunk
	finish := func() {
		if cur != nil {
			cur.OldCount = len(cur.OldLines)
			cur.NewCount = len(cur.NewLines)
			hunks = append(hunks, *cur)
			cur = nil
		}
	}
	gap := 0
	oi, ni := 0, 0
	for _, op := range ops {
		switch op {
		case diffEqual:
			oi++
			ni++
			gap++
		case diffDelete:
			if cur == nil {
				cur = &DiffHunk{OldStart: lo + oi + 1, NewStart: lo + ni + 1}
			} else if gap > hunkGapLines {
				finish()
				cur = &DiffHunk{OldStart: lo + oi + 1, NewStart: lo + ni + 1}
			} else if gap > 0 {
				appendGapContext(cur, om, nm, oi, ni, gap)
			}
			cur.OldLines = append(cur.OldLines, om[oi])
			oi++
			gap = 0
		case diffAdd:
			if cur == nil {
				cur = &DiffHunk{OldStart: lo + oi + 1, NewStart: lo + ni + 1}
			} else if gap > hunkGapLines {
				finish()
				cur = &DiffHunk{OldStart: lo + oi + 1, NewStart: lo + ni + 1}
			} else if gap > 0 {
				appendGapContext(cur, om, nm, oi, ni, gap)
			}
			cur.NewLines = append(cur.NewLines, nm[ni])
			ni++
			gap = 0
		}
	}
	finish()
	return hunks
}

// appendGapContext folds the shared lines between two tightly grouped
// changes into an open hunk, on both sides, so the hunk's old lines stay
// contiguous in the base and the client's merge stays a simple walk.
func appendGapContext(cur *DiffHunk, om, nm []string, oi, ni, gap int) {
	for k := gap; k > 0; k-- {
		cur.OldLines = append(cur.OldLines, om[oi-k])
		cur.NewLines = append(cur.NewLines, nm[ni-k])
	}
}

// handleFileDiff answers the editor's review panel: the hunks between the
// file as saved and the buffer as edited, computed here so the page only
// renders. The base comes from the same ReadFile wiring the reader uses, so
// the review sees exactly what a save would overwrite.
func (s *Server) handleFileDiff(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ReadFile == nil {
		http.Error(w, "The file editor is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if body.Path == "" {
		http.Error(w, "Name a file first, then try again.", http.StatusBadRequest)
		return
	}
	base, err := s.cfg.ReadFile(body.Path)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	if base == body.Content {
		writeJSON(w, map[string]any{"path": body.Path, "base": base, "hunks": []DiffHunk{}})
		return
	}
	writeJSON(w, map[string]any{"path": body.Path, "base": base, "hunks": fileDiff(base, body.Content)})
}

// handleFileSuggest answers the editor's completion strip. The wiring owns
// the model call; here a nil function answers 503 like the other injected
// concerns and an error passes through as a 400, so the page can treat
// completions as best-effort without the surface pretending to have one.
func (s *Server) handleFileSuggest(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Suggest == nil {
		http.Error(w, "Suggestions are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Path   string `json:"path"`
		Before string `json:"before"`
		After  string `json:"after"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	suggestion, err := s.cfg.Suggest(body.Path, body.Before, body.After)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"suggestion": suggestion})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Status == nil {
		http.Error(w, "Status is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	status, err := s.cfg.Status()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if status == nil {
		status = map[string]any{}
	}
	writeJSON(w, map[string]any{"status": status})
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Snapshots == nil {
		http.Error(w, "Saved file copies are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Snapshots()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []SnapshotEntry{}
	}
	writeJSON(w, map[string]any{"snapshots": entries})
}

func (s *Server) handleRevertSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RevertSnapshot == nil {
		http.Error(w, "Undoing a file change is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Path) == "" {
		http.Error(w, "Name a file first, then try again.", http.StatusBadRequest)
		return
	}
	entry, err := s.cfg.RevertSnapshot(body.Path)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"reverted": entry})
}

func (s *Server) handleWorktrees(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Worktrees == nil {
		http.Error(w, "Git work folders are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	list, err := s.cfg.Worktrees()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if list.Worktrees == nil {
		list.Worktrees = []WorktreeEntry{}
	}
	writeJSON(w, map[string]any{"worktrees": list})
}

func (s *Server) handleTodos(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Todos == nil {
		http.Error(w, "To-dos are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Todos(r.URL.Query().Get("session"))
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	if entries == nil {
		entries = []TodoEntry{}
	}
	var goalEntry *GoalEntry
	if s.cfg.Goal != nil {
		goalEntry, err = s.cfg.Goal(r.URL.Query().Get("session"))
		if err != nil {
			writePlainError(w, err, http.StatusBadRequest)
			return
		}
	}
	writeJSON(w, map[string]any{"todos": entries, "goal": goalEntry})
}

func (s *Server) handleRenameSession(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RenameSession == nil {
		http.Error(w, "Chats cannot be renamed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if id == "" || strings.TrimSpace(body.Title) == "" {
		http.Error(w, "Pick a chat and give it a title, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.RenameSession(id, strings.TrimSpace(body.Title)); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"id": id, "renamed": true})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DeleteSession == nil {
		http.Error(w, "Chats cannot be deleted here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "Pick a chat first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.DeleteSession(id); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"id": id, "deleted": true})
}

func (s *Server) handleSetTodo(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetTodo == nil {
		http.Error(w, "To-dos cannot be changed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Session string `json:"session"`
		Content string `json:"content"`
		Status  string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Session) == "" || strings.TrimSpace(body.Content) == "" {
		http.Error(w, "Pick a chat and a to-do, then try again.", http.StatusBadRequest)
		return
	}
	status := strings.ToLower(strings.TrimSpace(body.Status))
	if status != "completed" && status != "pending" {
		http.Error(w, "That can only be marked done or not done. Pick one and try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetTodo(strings.TrimSpace(body.Session), body.Content, status); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"updated": true})
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Projects == nil {
		http.Error(w, "Projects are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	projects, err := s.cfg.Projects()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if projects == nil {
		projects = map[string]any{}
	}
	writeJSON(w, map[string]any{"projects": projects})
}

func (s *Server) handleSetProject(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetProject == nil {
		http.Error(w, "Projects cannot be changed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Root string `json:"root"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Root) == "" {
		http.Error(w, "Pick a project folder first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetProject(strings.TrimSpace(body.Root)); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.handleProjects(w, r)
}

// handleStop cancels the run the status endpoint is currently reporting.
//
// The chat id is taken from the request because the surface serves exactly one
// authorised user, and that user can be in more than one chat. Stopping "the
// user" would pick a run by luck of map order; stopping the chat the button was
// rendered for stops the run the operator is looking at. That is the whole
// point of the control, and the reason this route exists rather than reusing the
// session-scoped cancel, which only ever reaches this surface's own (never
// started) session.
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if s.cfg.StopActiveRun == nil {
		http.Error(w, "Work cannot be stopped here right now. Send /stop in chat.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Chat int64 `json:"chat"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if body.Chat == 0 {
		http.Error(w, "Pick a chat first, then try again.", http.StatusBadRequest)
		return
	}
	stopped, sessionID := s.cfg.StopActiveRun(body.Chat)
	if !stopped {
		// 409 rather than a success. A stop that found nothing has not stopped
		// anything, and returning 200 would let the button report a halt that
		// did not happen.
		http.Error(w, "Nothing is running, so there is nothing to stop.", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]any{"cancelled": true, "session": sessionID})
}

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Groups == nil {
		http.Error(w, "Groups are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Groups()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []GroupEntry{}
	}
	writeJSON(w, map[string]any{"groups": entries})
}

func (s *Server) handleSetGroup(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetGroup == nil {
		http.Error(w, "Groups cannot be changed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body GroupUpdate
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.ChatID) == "" {
		http.Error(w, "Name the group chat first, then try again.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetGroup(body); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"chat_id": body.ChatID, "updated": true})
}

// handleSubscriptionAction drives one subscription sign-in from the sheet:
// signin, status, paste, signout, activate, cancel, models, model. The wiring owns the
// flows; here a nil function answers 503 like the other injected concerns.
func (s *Server) handleSubscriptionAction(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SubscriptionAction == nil {
		http.Error(w, "Sign-ins cannot be changed here right now. Try Provider in the chat menu.", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Action string `json:"action"`
		Value  string `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if id == "" || strings.TrimSpace(body.Action) == "" {
		http.Error(w, "Pick a sign-in and a step, then try again.", http.StatusBadRequest)
		return
	}
	flow, err := s.cfg.SubscriptionAction(id, strings.TrimSpace(body.Action), body.Value)
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"flow": flow})
}
