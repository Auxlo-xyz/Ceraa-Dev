package goal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/internal/paths"
	"ceraa/internal/sessiondb"
	"ceraa/internal/sessiontombstone"
)

type Status string

const (
	StatusActive    Status = "active"
	StatusPaused    Status = "paused"
	StatusCompleted Status = "completed"
	StatusBlocked   Status = "blocked"
)

// ValidateStatus reports whether a goal status is in the vocabulary.
// Empty is valid: a plan-only record carries no goal status, and
// stamping it active is what made readers re-derive "really active" as
// status plus non-empty objective.
func ValidateStatus(status Status) error {
	switch status {
	case "", StatusActive, StatusPaused, StatusCompleted, StatusBlocked:
		return nil
	}
	return fmt.Errorf("unknown goal status %q", status)
}

// IsTerminal reports whether the goal has reached its end state.
// Terminal is not immutable here: an explicit status call may reopen
// a completed goal to active, paused or blocked, and the store cannot
// tell that deliberate call from a carried record. What the store does
// guard is the vocabulary: unknown statuses are refused on save, and
// the tool layer gives an explicit terminal status precedence over a
// redeclared objective and plan.
func (s Status) IsTerminal() bool { return s == StatusCompleted }

// SessionKey is the record key for one session's goal. Every session sharing
// a goal store owns its own record, so a create_goal or todowrite in one
// session no longer overwrites another session's plan mid-run.
func SessionKey(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if strings.HasPrefix(trimmed, "session:") {
		return trimmed
	}
	if trimmed != "" {
		return "session:" + trimmed
	}
	return "session:default"
}

// normalizeKey maps every caller shape onto the one record key: a
// session-scoped key stays, the legacy global key stays, and a raw
// session id (the shape Telegram readers used while writers used
// SessionKey, splitting one plan across two records) becomes its
// SessionKey. The store normalizes so no surface can reopen the split
// by passing the raw id again.
func normalizeKey(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == GlobalKey {
		return GlobalKey
	}
	return SessionKey(trimmed)
}

// GlobalKey is the legacy record key from before goals were scoped per
// session. Nothing writes it anymore: Load falls back to it for records
// written by older releases, and the first session-scoped Save retires it.
const GlobalKey = "global"

// A plan item. The goal carries its own plan so the model can read back what it
// committed to: a list that is only ever written is indistinguishable from a list
// nobody keeps.
type Todo struct {
	Content  string     `json:"content"`
	Status   TodoStatus `json:"status"`
	Priority string     `json:"priority"`
	// CriticalPath marks the items a run should clear first: the ones the rest
	// of the plan waits on even when no item names them in BlockedBy.
	CriticalPath   bool     `json:"critical_path,omitempty"`
	BlockedBy      []string `json:"blocked_by,omitempty"`
	TimeboxMinutes int      `json:"timebox_minutes,omitempty"`
}

// TodoStatus is the plan-item vocabulary. One spelling of canceled,
// matching every other lifecycle in the tree; the double-l form older
// records carry is normalised on load and save.
type TodoStatus string

const (
	TodoPending    TodoStatus = "pending"
	TodoInProgress TodoStatus = "in_progress"
	TodoCompleted  TodoStatus = "completed"
	TodoCanceled   TodoStatus = "canceled"
)

// NormalizeTodoStatus maps legacy spellings onto the vocabulary. An
// unknown status passes through: the model writes these, and refusing
// the whole plan over one invented word loses more than it protects.
func NormalizeTodoStatus(status TodoStatus) TodoStatus {
	if status == "cancelled" {
		return TodoCanceled
	}
	return status
}

// ParseTodos decodes the plan argument a tool carries, whatever JSON shape it
// arrived in. One decoder for both writers keeps the legacy todowrite path and
// update_goal agreeing on what a valid item is.
func ParseTodos(value any) ([]Todo, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var todos []Todo
	if err := json.Unmarshal(data, &todos); err != nil {
		return nil, err
	}
	return todos, nil
}

// ParseDecisions decodes the decisions argument a tool carries, whatever JSON
// shape it arrived in, mirroring ParseTodos. One decoder for both writers
// keeps update_goal and anything else that writes decisions agreeing on what
// a valid one is.
func ParseDecisions(value any) ([]Decision, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var decisions []Decision
	if err := json.Unmarshal(data, &decisions); err != nil {
		return nil, err
	}
	return decisions, nil
}

// ParseInvariants decodes the invariants argument a tool carries, mirroring
// ParseTodos.
func ParseInvariants(value any) ([]string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var invariants []string
	if err := json.Unmarshal(data, &invariants); err != nil {
		return nil, err
	}
	return invariants, nil
}

type Goal struct {
	Objective         string        `json:"objective"`
	Plan              string        `json:"plan,omitempty"`
	Todos             []Todo        `json:"todos,omitempty"`
	Status            Status        `json:"status"`
	Iterations        int           `json:"iterations,omitempty"`
	Reason            string        `json:"reason,omitempty"`
	Invariants        []string      `json:"invariants,omitempty"`
	Decisions         []Decision    `json:"decisions,omitempty"`
	Deadline          *time.Time    `json:"deadline,omitempty"`
	RunBudgetDuration time.Duration `json:"run_budget_duration,omitempty"`
	TargetEndAt       *time.Time    `json:"target_end_at,omitempty"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

// MigratePlan folds legacy structured plan fields into the one plan string.
func (g *Goal) MigratePlan() {
	if strings.TrimSpace(g.Plan) != "" {
		return
	}
	var lines []string
	for _, t := range g.Todos {
		if t.Status == TodoCompleted || t.Status == TodoCanceled {
			continue
		}
		lines = append(lines, "- ["+string(t.Status)+"] "+strings.TrimSpace(t.Content))
	}
	for _, inv := range g.Invariants {
		lines = append(lines, "- Invariant: "+strings.TrimSpace(inv))
	}
	for _, d := range g.Decisions {
		line := "- Decision: " + strings.TrimSpace(d.Choice)
		if d.Rejected != "" {
			line += " (rejected: " + d.Rejected + ")"
		}
		if d.Why != "" {
			line += " (why: " + d.Why + ")"
		}
		lines = append(lines, line)
	}
	g.Plan = strings.Join(lines, "\n")
}

// Decision is one settled architecture choice the goal locks in: what was
// chosen, what it beat, and why. The rejected alternative and the reason are
// the parts a later summariser drops first, and the parts that stop the same
// argument being re-run after a compaction boundary.
type Decision struct {
	Choice   string `json:"choice"`
	Rejected string `json:"rejected,omitempty"`
	Why      string `json:"why,omitempty"`
}

type Store struct {
	mu  sync.Mutex
	dir string
}

func New(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		dir = paths.SessionDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) path(sessionID string) string {
	return filepath.Join(s.dir, sessionID+".goal.json")
}

// docName is the faze document holding this store's goal for sessionID. The
// store's directory is the identity, so two stores pointed at different
// directories never share a document.
func (s *Store) docName(sessionID string) string {
	return sessiondb.DocName("goal", s.dir) + "/" + sessionID
}

func (s *Store) Load(sessionID string) (Goal, bool, error) {
	key := normalizeKey(sessionID)
	value, ok, err := s.load(key)
	if err != nil || ok || key == GlobalKey {
		return value, ok, err
	}
	// Legacy raw-key record: readers that passed the bare session id
	// wrote beside the canonical record. Read it and migrate it onto
	// the canonical key so every surface sees one plan from here on.
	// Migration is best effort; the value is returned either way, and
	// a tombstoned session's record is read but never re-recorded.
	if raw := strings.TrimPrefix(key, "session:"); raw != "" && raw != key {
		if legacy, found, lerr := s.load(raw); lerr == nil && found {
			if _, serr := s.Save(key, legacy); serr == nil {
				_ = s.clearKey(raw)
			}
			return legacy, true, nil
		}
	}
	// Upgrade bridge: records written before goals were scoped per session
	// live under GlobalKey. A session that has not written a goal of its own
	// yet reads the legacy record rather than finding nothing, and the first
	// session-scoped write retires it. Read-only: the fallback never copies
	// the legacy record into the session key.
	return s.load(GlobalKey)
}

func (s *Store) load(sessionID string) (Goal, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(sessionID)
}

func (s *Store) loadLocked(sessionID string) (Goal, bool, error) {
	raw, ok, err := sessiondb.DocLoad(s.docName(sessionID), s.path(sessionID))
	if err != nil {
		return Goal{}, false, err
	}
	if !ok {
		return Goal{}, false, nil
	}
	var value Goal
	if err := json.Unmarshal(raw, &value); err != nil {
		return Goal{}, false, fmt.Errorf("decode goal: %w", err)
	}
	for i := range value.Todos {
		value.Todos[i].Status = NormalizeTodoStatus(value.Todos[i].Status)
	}
	value.MigratePlan()
	return value, true, nil
}

// Raw returns the stored goal document for sessionID exactly as written,
// from the faze doc namespace where goals now live (with the legacy file
// as DocLoad's import source). Unlike Load it does not fall back to the
// legacy global record: a caller moving one session between installs, the
// session bundle, must carry that session's own goal and plan, not a
// record every session would adopt.
func (s *Store) Raw(sessionID string) ([]byte, bool, error) {
	key := normalizeKey(sessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok, err := sessiondb.DocLoad(s.docName(key), s.path(key))
	if err != nil || ok {
		return raw, ok, err
	}
	if bare := strings.TrimSpace(sessionID); bare != "" && bare != key {
		return sessiondb.DocLoad(s.docName(bare), s.path(bare))
	}
	return raw, ok, err
}

// PutRaw stores a goal document produced by Raw on another install,
// byte for byte, so the restored goal keeps its plan and timestamps
// instead of looking freshly written. The bytes must decode as a Goal:
// a bundle carrying garbage under the goal name is refused here rather
// than restored into a record Load would fail on forever.
func (s *Store) PutRaw(sessionID string, raw []byte) error {
	var value Goal
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("decode goal: %w", err)
	}
	if err := ValidateStatus(value.Status); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putRawLocked(normalizeKey(sessionID), raw)
}

// putRawLocked writes data to the faze doc namespace, falling back to the
// legacy file beside the sessions when the document store is unreachable
// or disabled, the same posture save has always had. Caller holds s.mu.
func (s *Store) putRawLocked(sessionID string, data []byte) error {
	if perr := sessiondb.DocPut(s.docName(sessionID), data); perr == nil {
		return nil
	}
	path := s.path(sessionID)
	tmp, err := os.CreateTemp(s.dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// Save persists the goal and returns what it persisted, with the timestamps the
// store filled in. Returning the value matters because value is a parameter: a
// caller that encodes its own copy after Save reports a zeroed created_at,
// which is what create_goal answered with while the file on disk was right.
func (s *Store) Save(sessionID string, value Goal) (Goal, error) {
	key := normalizeKey(sessionID)
	if strings.HasPrefix(key, "session:") {
		id := strings.TrimPrefix(key, "session:")
		if sessiontombstone.Is(sessiontombstone.Path(filepath.Join(s.dir, ".state")), id) {
			return Goal{}, fmt.Errorf("session %s was deleted; its goal is not recorded", id)
		}
	}
	saved, err := s.save(key, value)
	if err != nil {
		return Goal{}, err
	}
	// A session-scoped write completes the upgrade from the one legacy
	// global record: once a session owns a goal of its own, a record left
	// under GlobalKey is a zombie every fresh session would adopt through
	// Load's fallback, so the first real write retires it. Best effort.
	if key != GlobalKey {
		_ = s.clearKey(GlobalKey)
		// Retire the legacy raw-key twin, if one was written by a
		// reader passing the bare session id.
		if bare := strings.TrimSpace(sessionID); bare != "" && bare != key {
			_ = s.clearKey(bare)
		} else if id := strings.TrimPrefix(key, "session:"); id != key {
			_ = s.clearKey(id)
		}
	}
	return saved, nil
}

func (s *Store) save(sessionID string, value Goal) (Goal, error) {
	if err := ValidateStatus(value.Status); err != nil {
		return Goal{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if value.Status == "" && strings.TrimSpace(value.Objective) != "" {
		value.Status = StatusActive
	}
	for i := range value.Todos {
		value.Todos[i].Status = NormalizeTodoStatus(value.Todos[i].Status)
	}
	if value.CreatedAt.IsZero() {
		value.CreatedAt = time.Now()
	}
	value.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return Goal{}, err
	}
	if err := s.putRawLocked(sessionID, data); err != nil {
		return Goal{}, err
	}
	return value, nil
}

// Clear removes the session's goal under its canonical key and any
// legacy raw-key twin, so a cleared plan cannot resurface through the
// other keying.
func (s *Store) Clear(sessionID string) error {
	key := normalizeKey(sessionID)
	if err := s.clearKey(key); err != nil {
		return err
	}
	if key != GlobalKey {
		if id := strings.TrimPrefix(key, "session:"); id != key {
			_ = s.clearKey(id)
		}
	}
	return nil
}

func (s *Store) clearKey(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	docErr := sessiondb.DocDelete(s.docName(key))
	err := os.Remove(s.path(key))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	// A disabled document store is the file-backed posture putRawLocked
	// already falls back to, not a clear failure: the file removal above
	// is the whole delete in that mode. The fuzz target found Clear
	// reporting failure after succeeding in exactly that posture.
	if docErr != nil && !errors.Is(docErr, sessiondb.ErrDocsDisabled) {
		return docErr
	}
	// The pre-faze import source, parked beside the goal file.
	_ = os.Remove(s.path(key) + ".pre-faze")
	return nil
}

// statusRank orders a plan the way a run should work it: what is in flight
// leads, then what is queued, then what is finished.
func statusRank(status TodoStatus) int {
	switch status {
	case TodoInProgress:
		return 0
	case TodoPending:
		return 1
	case TodoCompleted:
		return 2
	case TodoCanceled:
		return 3
	default:
		return 4
	}
}

func priorityRank(priority string) int {
	switch priority {
	case "high":
		return 0
	case "medium":
		return 1
	default:
		return 2
	}
}

// dependents counts the items waiting on one item: the plan's own read of its
// critical path, from BlockedBy references to the item's content. Matching
// runs both directions and case-insensitively, so a reference to "the cache
// fix" still finds the item written as "ship the cache fix".
func dependents(content string, todos []Todo) int {
	needle := strings.ToLower(strings.TrimSpace(content))
	if needle == "" {
		return 0
	}
	count := 0
	for _, other := range todos {
		for _, blocker := range other.BlockedBy {
			ref := strings.ToLower(strings.TrimSpace(blocker))
			if len(ref) < 3 {
				continue
			}
			if strings.Contains(ref, needle) || strings.Contains(needle, ref) {
				count++
				break
			}
		}
	}
	return count
}

// Render lays a plan out as readable lines, for a reply that carries the plan
// itself. A bare count would leave the model unable to see what it set.
//
// The order is triage, not the order the plan was written in: what is in
// flight leads, then what unblocks the most work, then critical-path items,
// then free items ahead of blocked ones. Each line carries its lock facts, so
// a reader can see why it sorts where it does.
func Render(todos []Todo) string {
	if len(todos) == 0 {
		return "No items."
	}
	ordered := make([]Todo, len(todos))
	copy(ordered, todos)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if d := statusRank(a.Status) - statusRank(b.Status); d != 0 {
			return d < 0
		}
		if d := dependents(b.Content, todos) - dependents(a.Content, todos); d != 0 {
			return d < 0
		}
		if a.CriticalPath != b.CriticalPath {
			return a.CriticalPath
		}
		if d := len(a.BlockedBy) - len(b.BlockedBy); d != 0 {
			return d < 0
		}
		return priorityRank(a.Priority) < priorityRank(b.Priority)
	})
	var b strings.Builder
	for _, t := range ordered {
		mark := "  "
		switch t.Status {
		case TodoInProgress:
			mark = ">>"
		case TodoCompleted:
			mark = "OK"
		case TodoCanceled:
			mark = "--"
		}
		line := fmt.Sprintf("%s [%s] %s (%s)", mark, t.Status, t.Content, t.Priority)
		if t.CriticalPath {
			line += " [critical]"
		}
		if len(t.BlockedBy) > 0 {
			line += " blocked by: " + strings.Join(t.BlockedBy, ", ")
		}
		if t.TimeboxMinutes > 0 {
			line += fmt.Sprintf(" (timebox %dm)", t.TimeboxMinutes)
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// RenderTriageHeader summarises the pacing facts around a goal: how long it
// has been active, and what remains before its deadline, target end and run
// budget are spent. A fact the goal does not carry is simply absent from the
// line, and the line is empty when the goal has no creation time to measure
// from.
func RenderTriageHeader(g Goal) string {
	if g.CreatedAt.IsZero() {
		return ""
	}
	parts := []string{"active " + formatSpan(time.Since(g.CreatedAt))}
	if g.Deadline != nil {
		parts = append(parts, deadlinePhrase("deadline", *g.Deadline))
	}
	if g.TargetEndAt != nil {
		parts = append(parts, deadlinePhrase("target end", *g.TargetEndAt))
	}
	if g.RunBudgetDuration > 0 {
		parts = append(parts, "run budget "+formatSpan(g.RunBudgetDuration))
	}
	return strings.Join(parts, "; ")
}

// PacingVerdict says whether the goal's own pacing facts still leave room
// for another autonomous continuation. Empty means yes; a non-empty string
// names the fact that is spent, in the goal's own words. A run stops
// continuing on a verdict instead of grinding past a deadline the goal
// itself carries.
func PacingVerdict(g Goal) string {
	if g.Deadline != nil {
		if remaining := time.Until(*g.Deadline); remaining <= 0 {
			return "deadline passed " + formatSpan(-remaining) + " ago"
		}
	}
	if g.RunBudgetDuration > 0 && !g.CreatedAt.IsZero() {
		if spent := time.Since(g.CreatedAt); spent > g.RunBudgetDuration {
			return "run budget " + formatSpan(g.RunBudgetDuration) + " spent"
		}
	}
	return ""
}

// RenderActive is the per-turn block for a live goal: the objective, the
// pacing facts, and the open plan. RenderPin is the verbatim block the
// folded memory must carry whole; this one rides every request while the
// run is hot, so it stays short. It states the goal's state and nothing
// else: the continuation prompts carry the imperative, and a user turn that
// happens to land mid-goal must still be answered like a user turn.
func RenderActive(g Goal) string {
	var b strings.Builder
	b.WriteString("Active goal: " + strings.TrimSpace(g.Objective) + "\n")
	if triage := RenderTriageHeader(g); triage != "" {
		b.WriteString(triage + "\n")
	}
	g.MigratePlan()
	if strings.TrimSpace(g.Plan) != "" {
		b.WriteString("Plan:\n" + strings.TrimSpace(g.Plan) + "\n")
	} else {
		b.WriteString("No plan\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func deadlinePhrase(label string, at time.Time) string {
	remaining := time.Until(at).Round(time.Minute)
	if remaining >= 0 {
		return fmt.Sprintf("%s in %s", label, formatSpan(remaining))
	}
	return fmt.Sprintf("%s passed %s ago", label, formatSpan(-remaining))
}

func formatSpan(d time.Duration) string {
	d = d.Round(time.Minute)
	if d < time.Minute {
		return "<1m"
	}
	hours := int(d / time.Hour)
	minutes := int(d/time.Minute) % 60
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

// RenderLocked formats the goal's locked architecture context as the block a
// compaction summariser must carry across the fold verbatim. One line per
// item: invariants first, then decisions with their rejected alternative and
// reason when the goal recorded them. Empty when the goal locks nothing, so a
// caller can treat the return value as presence itself.
func (g Goal) RenderLocked() string {
	var lines []string
	for _, invariant := range g.Invariants {
		if trimmed := strings.TrimSpace(invariant); trimmed != "" {
			lines = append(lines, "- Invariant: "+trimmed)
		}
	}
	for _, decision := range g.Decisions {
		line := "- Decision: " + strings.TrimSpace(decision.Choice)
		if rejected := strings.TrimSpace(decision.Rejected); rejected != "" {
			line += " (rejected: " + rejected + ")"
		}
		if why := strings.TrimSpace(decision.Why); why != "" {
			line += " (why: " + why + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// RenderPin renders the goal's whole locked state as the deterministic block a
// compaction summariser must carry across the fold verbatim: the objective and
// its reason, the live plan with statuses, the pacing facts as absolute times,
// and the architecture lock. RenderLocked alone covered invariants and
// decisions, so a goal with an objective and a plan but neither locked
// nothing, and every fold re-summarised away the parts that pin the work.
// Empty only when the goal carries no objective and locks nothing, so a
// caller can treat the return value as presence itself.
func (g Goal) RenderPin() string {
	var lines []string
	if objective := strings.TrimSpace(g.Objective); objective != "" {
		lines = append(lines, "Objective: "+objective)
	}
	if reason := strings.TrimSpace(g.Reason); reason != "" {
		lines = append(lines, "Reason: "+reason)
	}
	for _, item := range g.Todos {
		if item.Status == TodoCompleted || item.Status == TodoCanceled {
			continue
		}
		line := "- Todo [" + string(item.Status) + "]: " + strings.TrimSpace(item.Content)
		if priority := strings.TrimSpace(item.Priority); priority != "" {
			line += " (priority: " + priority + ")"
		}
		if item.CriticalPath {
			line += " (critical path)"
		}
		if len(item.BlockedBy) > 0 {
			line += " (blocked by: " + strings.Join(item.BlockedBy, ", ") + ")"
		}
		if item.TimeboxMinutes > 0 {
			line += fmt.Sprintf(" (timebox: %dm)", item.TimeboxMinutes)
		}
		lines = append(lines, line)
	}
	if g.Deadline != nil {
		lines = append(lines, "Deadline: "+g.Deadline.UTC().Format(time.RFC3339))
	}
	if g.TargetEndAt != nil {
		lines = append(lines, "Target end: "+g.TargetEndAt.UTC().Format(time.RFC3339))
	}
	if g.RunBudgetDuration > 0 {
		lines = append(lines, "Run budget: "+g.RunBudgetDuration.String())
	}
	if locked := g.RenderLocked(); locked != "" {
		lines = append(lines, locked)
	}
	return strings.Join(lines, "\n")
}
