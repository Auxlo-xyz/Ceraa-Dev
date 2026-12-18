// Package onboarding is problem-first setup: a fresh or incomplete
// install is asked for its biggest problem and business type, offered a
// workflow template, shown an exact preview plan, and only on explicit
// owner confirmation are a context pack seed, scheduled jobs, and a
// skill created. Applying is idempotent and never overwrites owner
// edits. Nothing here connects a data source or sends anything
// externally; jobs draft for the owner and stop on placeholder data.
//
// Existing installs are not nagged: with no onboarding state on disk
// and a configured provider or existing sessions, the install reads as
// established and ShouldPrompt stays false. Setup remains available on
// demand through /setup and the Mini App.
package onboarding

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/scheduler"
	"ceraa/internal/atomicfile"
	"ceraa/internal/auditlog"
)

const (
	StatusNotStarted  = "not_started"
	StatusInProgress  = "in_progress"
	StatusSkipped     = "skipped"
	StatusCompleted   = "completed"
	StatusEstablished = "established"
)

var (
	ErrNotOwner     = errors.New("only the owner can change setup")
	ErrNotConfirmed = errors.New("apply requires explicit confirmation")
	ErrNoTemplate   = errors.New("unknown template")
)

// Signals are the install facts detection reads. The wiring layer
// supplies them; this package never guesses from the filesystem beyond
// its own state file.
type Signals struct {
	ProviderConfigured bool `json:"provider_configured"`
	HasSessions        bool `json:"has_sessions"`
	HasJobs            bool `json:"has_jobs"`
}

type Applied struct {
	TemplateID string    `json:"template_id"`
	At         time.Time `json:"at"`
	JobIDs     []string  `json:"job_ids"`
	SkillName  string    `json:"skill_name"`
	PackPath   string    `json:"pack_path"`
}

type State struct {
	Version      int                `json:"version"`
	Status       string             `json:"status"`
	Step         string             `json:"step,omitempty"`
	BusinessType string             `json:"business_type,omitempty"`
	Problem      string             `json:"problem,omitempty"`
	TemplateID   string             `json:"template_id,omitempty"`
	Applied      map[string]Applied `json:"applied,omitempty"`
	UpdatedAt    time.Time          `json:"updated_at,omitempty"`
}

// View is what a surface renders: the state, whether to prompt, and
// why. Reason is plain text for logs and tests, not marketing copy.
type View struct {
	State         State      `json:"state"`
	ShouldPrompt  bool       `json:"should_prompt"`
	Reason        string     `json:"reason"`
	Signals       Signals    `json:"signals"`
	Templates     []Template `json:"templates"`
	BusinessTypes []string   `json:"business_types"`
}

// PlanItem is one line of a preview or apply result. Action is
// create, exists, or kept (present with owner edits, left untouched).
type PlanItem struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
	Action string `json:"action"`
}

type Plan struct {
	TemplateID    string     `json:"template_id"`
	Items         []PlanItem `json:"items"`
	ApprovalGates []string   `json:"approval_gates"`
	DataSources   []string   `json:"data_sources"`
	ExternalSends bool       `json:"external_sends"`
	Applied       bool       `json:"applied"`
}

// Service owns onboarding state and template application. Dir holds
// onboarding.json and context-packs/. SchedulerFile, SkillsDir, and
// OwnerID come from the wiring layer. SignalsFn is read per View so
// detection tracks the live install.
type Service struct {
	Dir           string
	SchedulerFile string
	SkillsDir     string
	OwnerID       int64
	SignalsFn     func() Signals
	Now           func() time.Time

	mu sync.Mutex
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) statePath() string { return filepath.Join(s.Dir, "onboarding.json") }

func (s *Service) packPath(templateID string) string {
	return filepath.Join(s.Dir, "context-packs", templateID+".json")
}

func (s *Service) skillPath(name string) string {
	return filepath.Join(s.SkillsDir, name, "SKILL.md")
}

func (s *Service) load() (State, bool, error) {
	var st State
	err := atomicfile.LoadJSON(s.statePath(), &st)
	if errors.Is(err, os.ErrNotExist) {
		return State{Version: 1, Status: StatusNotStarted}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("read onboarding state: %w", err)
	}
	if st.Status == "" {
		st.Status = StatusNotStarted
	}
	return st, true, nil
}

func (s *Service) save(st State) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	st.Version = 1
	st.UpdatedAt = s.now().UTC()
	return atomicfile.WriteJSON(s.statePath(), st, 0o600)
}

func (s *Service) signals() Signals {
	if s.SignalsFn == nil {
		return Signals{}
	}
	return s.SignalsFn()
}

// View resolves detection. It writes nothing.
func (s *Service) View() (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, onDisk, err := s.load()
	if err != nil {
		return View{}, err
	}
	sig := s.signals()
	v := View{State: st, Signals: sig, Templates: Templates(), BusinessTypes: BusinessTypes()}
	switch {
	case st.Status == StatusCompleted:
		v.Reason = "setup completed"
	case st.Status == StatusSkipped:
		v.Reason = "setup skipped by owner"
	case st.Status == StatusInProgress:
		v.ShouldPrompt = true
		v.Reason = "setup started but not finished; resume where it stopped"
	case !onDisk && (sig.ProviderConfigured || sig.HasSessions || sig.HasJobs):
		// An install that already works predates this flow or was set
		// up by hand. Do not nag; /setup stays available on demand.
		v.State.Status = StatusEstablished
		v.Reason = "existing install with provider, sessions, or jobs; not prompting"
	case !sig.ProviderConfigured:
		v.ShouldPrompt = true
		v.Reason = "fresh install: no provider configured yet"
	default:
		v.ShouldPrompt = true
		v.Reason = "provider configured but setup never ran"
	}
	return v, nil
}

func (s *Service) checkOwner(actorID int64) error {
	if s.OwnerID <= 0 || actorID != s.OwnerID {
		return ErrNotOwner
	}
	return nil
}

// SaveProgress persists one step of the flow so it can be resumed
// after a restart or a closed Mini App. Empty fields keep prior
// values; the flow can move back and forth.
func (s *Service) SaveProgress(actorID int64, businessType, problem, templateID, step string) (State, error) {
	if err := s.checkOwner(actorID); err != nil {
		return State{}, err
	}
	if templateID != "" {
		if _, ok := TemplateByID(templateID); !ok {
			return State{}, ErrNoTemplate
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, _, err := s.load()
	if err != nil {
		return State{}, err
	}
	if v := strings.TrimSpace(businessType); v != "" {
		st.BusinessType = clip(v, 80)
	}
	if v := strings.TrimSpace(problem); v != "" {
		st.Problem = clip(v, 500)
	}
	if templateID != "" {
		st.TemplateID = templateID
	}
	if v := strings.TrimSpace(step); v != "" {
		st.Step = clip(v, 40)
	}
	if st.Status != StatusCompleted {
		st.Status = StatusInProgress
	}
	if err := s.save(st); err != nil {
		return State{}, err
	}
	return st, nil
}

// Skip records that the owner declined setup. Detection then stops
// prompting; explicit /setup can still reopen the flow.
func (s *Service) Skip(actorID int64) (State, error) {
	if err := s.checkOwner(actorID); err != nil {
		return State{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, _, err := s.load()
	if err != nil {
		return State{}, err
	}
	if st.Status != StatusCompleted {
		st.Status = StatusSkipped
	}
	if err := s.save(st); err != nil {
		return State{}, err
	}
	s.audit(actorID, "onboarding.skipped", st.TemplateID)
	return st, nil
}

// packSeed is the context pack file content: owner scope, placeholder
// fields to fill, and the gates that bind every run using it.
func (s *Service) packSeed(t Template, st State) []byte {
	fields := map[string]string{}
	for _, f := range t.PackFields {
		fields[f.Key] = f.Placeholder
	}
	doc := map[string]any{
		"version":        1,
		"scope":          "owner",
		"template_id":    t.ID,
		"business_type":  st.BusinessType,
		"problem":        st.Problem,
		"fields":         fields,
		"data_sources":   t.DataSources,
		"approval_gates": t.ApprovalGates,
		"note":           "Fill each TODO field, then connect data sources. Jobs stop and report missing fields until placeholders are replaced. Nothing is sent externally without owner approval.",
	}
	data, _ := json.MarshalIndent(doc, "", "  ")
	return append(data, '\n')
}

func jobID(templateID, key string) string { return "onboarding-" + templateID + "-" + key }

// Preview returns the exact plan for a template and writes nothing:
// it only stats and reads the targets to report create versus exists
// versus kept.
func (s *Service) Preview(templateID string) (Plan, error) {
	t, ok := TemplateByID(templateID)
	if !ok {
		return Plan{}, ErrNoTemplate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, _, err := s.load()
	if err != nil {
		return Plan{}, err
	}
	return s.plan(t, st)
}

func (s *Service) plan(t Template, st State) (Plan, error) {
	plan := Plan{
		TemplateID:    t.ID,
		ApprovalGates: t.ApprovalGates,
		DataSources:   t.DataSources,
		ExternalSends: false,
	}
	plan.Items = append(plan.Items, PlanItem{
		Kind: "context_pack", Name: s.packPath(t.ID),
		Detail: "Owner-scoped context pack seed with placeholder fields to fill",
		Action: fileAction(s.packPath(t.ID), s.packSeed(t, st)),
	})
	plan.Items = append(plan.Items, PlanItem{
		Kind: "skill", Name: t.SkillName,
		Detail: "Skill file at " + s.skillPath(t.SkillName),
		Action: fileAction(s.skillPath(t.SkillName), []byte(t.SkillBody)),
	})
	existing := map[string]bool{}
	if s.SchedulerFile != "" {
		// ListFile, not Store.List: preview must write nothing, and
		// the locked read creates a lock file.
		jobs, err := scheduler.ListFile(s.SchedulerFile)
		if err != nil {
			return Plan{}, err
		}
		for _, j := range jobs {
			existing[j.ID] = true
		}
	}
	for _, j := range t.Jobs {
		action := "create"
		if existing[jobID(t.ID, j.Key)] {
			action = "exists"
		}
		plan.Items = append(plan.Items, PlanItem{
			Kind: "schedule", Name: j.Name,
			Detail: "Cron " + j.Cron + " in owner scope. Drafts for the owner only; stops on placeholder data.",
			Action: action,
		})
	}
	return plan, nil
}

// fileAction classifies a target without writing: absent is create,
// byte-identical is exists, present and different is kept because the
// owner may have edited it.
func fileAction(path string, want []byte) string {
	got, err := os.ReadFile(path)
	if err != nil {
		return "create"
	}
	if string(got) == string(want) {
		return "exists"
	}
	return "kept"
}

func writeIfAbsent(path string, data []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o600)
}

// Apply creates the plan after explicit owner confirmation. It is
// idempotent: deterministic job IDs, files written only when absent,
// so a second apply changes nothing and reports exists or kept.
func (s *Service) Apply(actorID int64, templateID string, confirm bool) (Plan, error) {
	if err := s.checkOwner(actorID); err != nil {
		return Plan{}, err
	}
	if !confirm {
		return Plan{}, ErrNotConfirmed
	}
	t, ok := TemplateByID(templateID)
	if !ok {
		return Plan{}, ErrNoTemplate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, _, err := s.load()
	if err != nil {
		return Plan{}, err
	}
	plan, err := s.plan(t, st)
	if err != nil {
		return Plan{}, err
	}
	if err := writeIfAbsent(s.packPath(t.ID), s.packSeed(t, st)); err != nil {
		return Plan{}, fmt.Errorf("write context pack: %w", err)
	}
	if err := writeIfAbsent(s.skillPath(t.SkillName), []byte(t.SkillBody)); err != nil {
		return Plan{}, fmt.Errorf("write skill: %w", err)
	}
	jobIDs := make([]string, 0, len(t.Jobs))
	if s.SchedulerFile != "" {
		store, err := scheduler.New(s.SchedulerFile)
		if err != nil {
			return Plan{}, err
		}
		for _, j := range t.Jobs {
			id := jobID(t.ID, j.Key)
			jobIDs = append(jobIDs, id)
			prompt := j.Prompt + " Context pack: " + s.packPath(t.ID) + "."
			err := store.Add(scheduler.Job{
				ID:          id,
				Name:        j.Name,
				Prompt:      prompt,
				Cron:        j.Cron,
				ChatID:      s.OwnerID,
				CreatorID:   s.OwnerID,
				CreatorRole: "owner",
				Scope:       "owner",
			})
			if err != nil && !errors.Is(err, scheduler.ErrJobExists) {
				return Plan{}, fmt.Errorf("create schedule %s: %w", j.Name, err)
			}
		}
	}
	if st.Applied == nil {
		st.Applied = map[string]Applied{}
	}
	if _, done := st.Applied[t.ID]; !done {
		st.Applied[t.ID] = Applied{
			TemplateID: t.ID, At: s.now().UTC(), JobIDs: jobIDs,
			SkillName: t.SkillName, PackPath: s.packPath(t.ID),
		}
	}
	st.TemplateID = t.ID
	st.Status = StatusCompleted
	st.Step = "done"
	if err := s.save(st); err != nil {
		return Plan{}, err
	}
	plan.Applied = true
	s.audit(actorID, "onboarding.template_applied", t.ID)
	return plan, nil
}

func (s *Service) audit(actorID int64, eventType, templateID string) {
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    eventType,
		Actor:   auditlog.Actor{ID: strconv.FormatInt(actorID, 10), Role: "owner", Source: "onboarding"},
		Scope:   "owner",
		Outcome: "ok",
		Summary: "Problem-first setup: " + eventType,
		Detail:  map[string]string{"template_id": templateID},
	})
}

func clip(v string, max int) string {
	if len(v) <= max {
		return v
	}
	return strings.TrimSpace(v[:max])
}
