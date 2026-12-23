// Package followthrough is the durable follow-through loop: one record per
// open commitment, a deterministic watcher over cheap probes, asynchronous
// decision records, and a quiet notification policy. Code owns state,
// timing, dedupe, caps, scope, and delivery decisions. A model may only
// classify, summarize, and prepare work inside the authority envelope an
// item carries, and invalid model output never transitions state.
//
// The package is deliberately self contained. Wiring supplies probes for
// jobs, tasks, health, and HTTP (through the existing egress guard), starts
// preparation runs with the existing subagent machinery, and delivers the
// notifications Tick returns. Nothing here sends a message, calls a model,
// or expands anyone's authority.
package followthrough

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// State is the lifecycle state of a follow-through item.
type State string

const (
	StateWatching        State = "watching"
	StatePreparing       State = "preparing"
	StateReady           State = "ready"
	StateBlocked         State = "blocked"
	StateDecisionPending State = "decision_pending"
	StateResumed         State = "resumed"
	StateDone            State = "done"
	StateHeld            State = "held"
	StateExpired         State = "expired"
)

// SourceKind names where an item came from.
type SourceKind string

const (
	SourceGoal     SourceKind = "goal"
	SourceSchedule SourceKind = "schedule"
	SourceSubagent SourceKind = "subagent"
	SourceHealth   SourceKind = "health"
	SourceManual   SourceKind = "manual"
	SourceDecision SourceKind = "decision"
)

// BlockerKind classifies why an item is not simply done.
type BlockerKind string

const (
	BlockerExternalService BlockerKind = "external_service"
	BlockerMissingInput    BlockerKind = "missing_input"
	BlockerPermission      BlockerKind = "permission"
	BlockerDecision        BlockerKind = "decision"
	BlockerFailedWork      BlockerKind = "failed_work"
	BlockerSchedule        BlockerKind = "schedule"
	BlockerHealth          BlockerKind = "health"
	BlockerUnknown         BlockerKind = "unknown"
)

// WatchKind names the deterministic probe that watches an item.
type WatchKind string

const (
	WatchTime        WatchKind = "time"
	WatchCommand     WatchKind = "command"
	WatchFile        WatchKind = "file"
	WatchHTTPStatus  WatchKind = "http_status"
	WatchJobState    WatchKind = "job_state"
	WatchTaskState   WatchKind = "task_state"
	WatchHealthState WatchKind = "health_state"
	WatchManual      WatchKind = "manual"
)

// AuthorityLevel bounds what proactive work may do without asking again.
// Prepare is the default. ResumeApprovedWork only resumes work the owner
// already approved; it never authorizes publishing, spending, deleting, or
// messaging third parties.
type AuthorityLevel string

const (
	AuthorityObserve            AuthorityLevel = "observe"
	AuthorityPrepare            AuthorityLevel = "prepare"
	AuthorityResumeApprovedWork AuthorityLevel = "resume_approved_work"
)

// DecisionState is the lifecycle state of a decision record.
type DecisionState string

const (
	DecisionPending    DecisionState = "pending"
	DecisionAnswered   DecisionState = "answered"
	DecisionExpired    DecisionState = "expired"
	DecisionSuperseded DecisionState = "superseded"
)

// Scope values mirror the privacy scopes used elsewhere in Ceraa: "owner"
// for the operator's own surfaces and "telegram-group:<id>" for one group.
const (
	ScopeOwner  = "owner"
	ScopeShared = "shared"
	ScopeNone   = "none"
)

// Creator roles. A member-created item can never notify the owner or create
// owner work.
const (
	RoleOwner  = "owner"
	RoleMember = "member"
)

var (
	ErrItemNotFound        = errors.New("that open item is gone")
	ErrItemExists          = errors.New("that open item is already being tracked")
	ErrDecisionNotFound    = errors.New("that question is gone")
	ErrDecisionNotPending  = errors.New("that question was already answered or timed out")
	ErrInvalidTransition   = errors.New("that move is not allowed from here")
	ErrInvalidItem         = errors.New("that open item does not look right")
	ErrInvalidDecision     = errors.New("that question does not look right")
	ErrScopeViolation      = errors.New("that is outside the chat it belongs to")
	ErrAuthorityViolation  = errors.New("that goes further than I was allowed to go on my own")
	ErrDuplicateEvent      = errors.New("that was already recorded")
	ErrInvalidModelOutput  = errors.New("that reply did not make sense for this item")
	ErrWatchNotAllowlisted = errors.New("that command is not one I may run to check")
)

// Transition is one audit entry on an item. It carries no private content:
// actor, reason, states, fingerprints, and time only.
type Transition struct {
	From            State     `json:"from,omitempty"`
	To              State     `json:"to"`
	Actor           string    `json:"actor,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	PrevFingerprint string    `json:"prev_fingerprint,omitempty"`
	NewFingerprint  string    `json:"new_fingerprint,omitempty"`
	At              time.Time `json:"at"`
}

// Item is one durable follow-through record for one open commitment. It
// stores references and redacted summaries only, never secrets, raw
// credentials, private file contents, or full transcripts.
type Item struct {
	ID         string     `json:"id"`
	OwnerScope string     `json:"owner_scope"`
	SessionID  string     `json:"session_id,omitempty"`
	ChatID     int64      `json:"chat_id,omitempty"`
	Title      string     `json:"title"`
	Objective  string     `json:"objective,omitempty"`
	SourceKind SourceKind `json:"source_kind,omitempty"`
	SourceID   string     `json:"source_id,omitempty"`
	State      State      `json:"state"`

	// CreatorID and CreatorRole identify who planted the item. Empty role
	// reads as owner for records created before roles were stamped.
	CreatorID   int64  `json:"creator_id,omitempty"`
	CreatorRole string `json:"creator_role,omitempty"`

	BlockerKind    BlockerKind `json:"blocker_kind,omitempty"`
	BlockerSummary string      `json:"blocker_summary,omitempty"`

	WatchKind           WatchKind `json:"watch_kind,omitempty"`
	WatchTarget         string    `json:"watch_target,omitempty"`
	WatchTargetRedacted string    `json:"watch_target_redacted,omitempty"`
	// WatchArgs are extra arguments for a command-template watch. The
	// template itself comes from the watcher allowlist; args never reach a
	// shell.
	WatchArgs []string `json:"watch_args,omitempty"`

	NextCheckAt   time.Time     `json:"next_check_at,omitempty"`
	CheckInterval time.Duration `json:"check_interval,omitempty"`
	BackoffLevel  int           `json:"backoff_level,omitempty"`

	LastFingerprint  string    `json:"last_fingerprint,omitempty"`
	LastCheckedAt    time.Time `json:"last_checked_at,omitempty"`
	LastChangedAt    time.Time `json:"last_changed_at,omitempty"`
	LastProbeSummary string    `json:"last_probe_summary,omitempty"`

	LastNotifiedAt       time.Time `json:"last_notified_at,omitempty"`
	LastNotifiedPrint    string    `json:"last_notified_fingerprint,omitempty"`
	NotificationCount    int       `json:"notification_count,omitempty"`
	NotifiedFingerprints []string  `json:"notified_fingerprints,omitempty"`
	// Announced records that the owner was actually told about this item.
	// Recovery and completion only close the loop when it is true.
	Announced bool `json:"announced,omitempty"`
	// PendingNotification means a change is waiting out quiet hours, the
	// daily cap, or cooldown. It pends; it is never dropped.
	PendingNotification bool   `json:"pending_notification,omitempty"`
	PendingFingerprint  string `json:"pending_fingerprint,omitempty"`
	PendingKind         string `json:"pending_kind,omitempty"`
	PendingSummary      string `json:"pending_summary,omitempty"`
	// ClaimedFingerprint is a notification handed to the delivery layer but
	// not yet confirmed sent. It dedupes like a sent one until the send is
	// confirmed or reported failed.
	ClaimedFingerprint string `json:"claimed_fingerprint,omitempty"`

	AuthorityLevel       AuthorityLevel `json:"authority_level,omitempty"`
	PreparedArtifactRefs []string       `json:"prepared_artifact_refs,omitempty"`
	// PrepareHint describes safe preparation that would help, for example
	// "draft the benchmark plan". Tick surfaces it as a candidate; wiring
	// starts the run and calls BeginPreparation.
	PrepareHint         string    `json:"prepare_hint,omitempty"`
	PreparedFingerprint string    `json:"prepared_fingerprint,omitempty"`
	LastPreparedAt      time.Time `json:"last_prepared_at,omitempty"`
	// IdempotentPreparation marks preparation that is safe to retry
	// automatically after a restart. Anything else becomes a decision.
	IdempotentPreparation bool `json:"idempotent_preparation,omitempty"`

	// ChildID and AttemptID fence the live preparation run, following the
	// scheduler attempt pattern.
	ChildID    string `json:"child_id,omitempty"`
	AttemptID  string `json:"attempt_id,omitempty"`
	DecisionID string `json:"decision_id,omitempty"`

	Transitions []Transition `json:"transitions,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// Open reports whether the item still needs watching, preparation, or a
// decision.
func (it Item) Open() bool {
	switch it.State {
	case StateDone, StateExpired:
		return false
	}
	return true
}

// EffectiveCreatorRole resolves an unstamped creator to owner.
func (it Item) EffectiveCreatorRole() string {
	if r := strings.TrimSpace(it.CreatorRole); r != "" {
		return r
	}
	return RoleOwner
}

// Option is one bounded choice on a decision. A tapped option is an
// instruction only for the exact action shown, so cost, risk, and
// reversibility travel with the label.
type Option struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Action     string `json:"action,omitempty"`
	Cost       string `json:"cost,omitempty"`
	Risk       string `json:"risk,omitempty"`
	Reversible bool   `json:"reversible,omitempty"`
	// NextState is where the item goes when this option is chosen. Empty
	// means resumed.
	NextState State `json:"next_state,omitempty"`
}

// Decision is a durable asynchronous choice. It survives restarts and never
// holds a run open.
type Decision struct {
	ID                   string        `json:"id"`
	FollowThroughID      string        `json:"follow_through_id"`
	Question             string        `json:"question"`
	ContextSummary       string        `json:"context_summary,omitempty"`
	Options              []Option      `json:"options"`
	RecommendedOptionID  string        `json:"recommended_option_id,omitempty"`
	RecommendationReason string        `json:"recommendation_reason,omitempty"`
	PreparedArtifactRefs []string      `json:"prepared_artifact_refs,omitempty"`
	State                DecisionState `json:"state"`
	Version              int           `json:"version,omitempty"`
	SupersededBy         string        `json:"superseded_by,omitempty"`
	CreatedAt            time.Time     `json:"created_at"`
	AnsweredAt           time.Time     `json:"answered_at,omitempty"`
	AnswerOptionID       string        `json:"answer_option_id,omitempty"`
	AnsweredBy           string        `json:"answered_by,omitempty"`
	ExpiresAt            time.Time     `json:"expires_at,omitempty"`
}

// Policy carries the delivery and cadence defaults. The zero value is not
// usable; start from DefaultPolicy and override.
type Policy struct {
	// Quiet hours in owner local time, [QuietStartHour, QuietEndHour)
	// wrapping midnight. Default 22:00 to 07:00.
	QuietStartHour int
	QuietEndHour   int
	// DailyCap is the maximum ordinary proactive messages per scope per
	// day. Default 3.
	DailyCap int
	// Cooldown is the minimum gap between ordinary messages about the same
	// item. A changed fingerprint inside cooldown pends. Zero takes the
	// default of one hour; a negative value disables cooldown.
	Cooldown time.Duration
	// DecisionExpiry is how long an ordinary decision stays answerable
	// before the item is held instead of re-asked. Default 7 days.
	DecisionExpiry time.Duration
	// Backoff bounds for watch cadence. Default 5 minutes to 6 hours.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// Location is owner local time for quiet hours and daily caps.
	Location *time.Location
	// SessionContextCap bounds the injected session-context string, in
	// bytes. Default 600.
	SessionContextCap int
	// StatePacketCap bounds the small-model state packet, in bytes.
	// Default 2000.
	StatePacketCap int
	// MaxOptions bounds decision options. Default 3.
	MaxOptions int
}

// DefaultPolicy returns the design defaults.
func DefaultPolicy() Policy {
	return Policy{
		QuietStartHour:    22,
		QuietEndHour:      7,
		DailyCap:          3,
		Cooldown:          time.Hour,
		DecisionExpiry:    7 * 24 * time.Hour,
		MinBackoff:        5 * time.Minute,
		MaxBackoff:        6 * time.Hour,
		Location:          time.Local,
		SessionContextCap: 600,
		StatePacketCap:    2000,
		MaxOptions:        3,
	}
}

func (p Policy) normalized() Policy {
	d := DefaultPolicy()
	if p.QuietStartHour == 0 && p.QuietEndHour == 0 {
		p.QuietStartHour, p.QuietEndHour = d.QuietStartHour, d.QuietEndHour
	}
	if p.DailyCap <= 0 {
		p.DailyCap = d.DailyCap
	}
	if p.Cooldown == 0 {
		p.Cooldown = d.Cooldown
	}
	if p.Cooldown < 0 {
		p.Cooldown = 0
	}
	if p.DecisionExpiry <= 0 {
		p.DecisionExpiry = d.DecisionExpiry
	}
	if p.MinBackoff <= 0 {
		p.MinBackoff = d.MinBackoff
	}
	if p.MaxBackoff < p.MinBackoff {
		p.MaxBackoff = d.MaxBackoff
		if p.MaxBackoff < p.MinBackoff {
			p.MaxBackoff = p.MinBackoff
		}
	}
	if p.Location == nil {
		p.Location = d.Location
	}
	if p.SessionContextCap <= 0 {
		p.SessionContextCap = d.SessionContextCap
	}
	if p.StatePacketCap <= 0 {
		p.StatePacketCap = d.StatePacketCap
	}
	if p.MaxOptions <= 0 {
		p.MaxOptions = d.MaxOptions
	}
	return p
}

// Backoff returns the check interval for a backoff level: doubling from
// MinBackoff, capped at MaxBackoff. With defaults that is 5m, 10m, 20m,
// 40m, 80m, 160m, 320m, then 6h.
func (p Policy) Backoff(level int) time.Duration {
	p = p.normalized()
	if level < 0 {
		level = 0
	}
	d := p.MinBackoff
	for i := 0; i < level; i++ {
		d *= 2
		if d >= p.MaxBackoff {
			return p.MaxBackoff
		}
	}
	if d > p.MaxBackoff {
		return p.MaxBackoff
	}
	return d
}

// IntervalFor returns the next check interval for an item. An explicit
// CheckInterval is clamped into the backoff bounds so a registration cannot
// turn the watcher into a poller or a sleeper.
func (p Policy) IntervalFor(it Item) time.Duration {
	p = p.normalized()
	if it.CheckInterval > 0 {
		if it.CheckInterval < p.MinBackoff {
			return p.MinBackoff
		}
		if it.CheckInterval > p.MaxBackoff {
			return p.MaxBackoff
		}
		return it.CheckInterval
	}
	return p.Backoff(it.BackoffLevel)
}

// InQuietHours reports whether now falls in quiet hours, owner local time.
func (p Policy) InQuietHours(now time.Time) bool {
	p = p.normalized()
	h := now.In(p.Location).Hour()
	if p.QuietStartHour == p.QuietEndHour {
		return false
	}
	if p.QuietStartHour < p.QuietEndHour {
		return h >= p.QuietStartHour && h < p.QuietEndHour
	}
	return h >= p.QuietStartHour || h < p.QuietEndHour
}

// QuietEndsAt returns when quiet hours end for a time inside them. Outside
// quiet hours it returns now.
func (p Policy) QuietEndsAt(now time.Time) time.Time {
	p = p.normalized()
	if !p.InQuietHours(now) {
		return now
	}
	local := now.In(p.Location)
	end := time.Date(local.Year(), local.Month(), local.Day(), p.QuietEndHour, 0, 0, 0, p.Location)
	if !end.After(local) {
		end = end.AddDate(0, 0, 1)
	}
	return end
}

// DayKey is the daily-cap bucket for a scope at a time, owner local date.
func (p Policy) DayKey(scope string, now time.Time) string {
	p = p.normalized()
	return NormalizeScope(scope) + "|" + now.In(p.Location).Format("2006-01-02")
}

// Fingerprint hashes probe evidence parts into a stable change fingerprint.
// Parts are length-prefixed so boundaries cannot collide.
func Fingerprint(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:", len(part))
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NormalizeScope maps an empty scope to owner, matching the legacy reading
// elsewhere: unstamped records were the owner's.
func NormalizeScope(scope string) string {
	if s := strings.TrimSpace(scope); s != "" {
		return s
	}
	return ScopeOwner
}

// VisibleInScope reports whether an item may surface in a run scope. Owner
// items never surface in group scope, group items never surface outside
// their group, and shared or none scopes see no follow-through items:
// commitments are never broadcast.
func VisibleInScope(it Item, runScope string) bool {
	scope := NormalizeScope(runScope)
	if scope == ScopeNone || scope == ScopeShared {
		return false
	}
	itemScope := NormalizeScope(it.OwnerScope)
	if itemScope == ScopeNone || itemScope == ScopeShared {
		return false
	}
	return scope == itemScope
}

// FilterVisible returns only the items visible in runScope.
func FilterVisible(items []Item, runScope string) []Item {
	out := make([]Item, 0, len(items))
	for _, it := range items {
		if VisibleInScope(it, runScope) {
			out = append(out, it)
		}
	}
	return out
}

// CanNotifyOwner reports whether an item may produce an owner notification.
// Group items and member-created items never can.
func CanNotifyOwner(it Item) bool {
	return NormalizeScope(it.OwnerScope) == ScopeOwner && it.EffectiveCreatorRole() == RoleOwner
}

// CanCreateInScope reports whether a creator in runScope may register an
// item stamped itemScope. A member cannot create owner work, nobody writes
// another scope, and an unresolvable scope creates nothing.
func CanCreateInScope(runScope, itemScope, creatorRole string) bool {
	run := NormalizeScope(runScope)
	item := NormalizeScope(itemScope)
	if run == ScopeNone || run == ScopeShared || item == ScopeNone || item == ScopeShared {
		return false
	}
	if run != item {
		return false
	}
	if strings.TrimSpace(creatorRole) == RoleMember && item == ScopeOwner {
		return false
	}
	return true
}

// validTransitions is the state machine. Terminal states have no outgoing
// edges; expired items are re-registered, not revived in place.
var validTransitions = map[State][]State{
	StateWatching:        {StatePreparing, StateReady, StateBlocked, StateDecisionPending, StateResumed, StateDone, StateHeld, StateExpired},
	StatePreparing:       {StateReady, StateDecisionPending, StateBlocked, StateWatching, StateHeld, StateDone, StateExpired},
	StateReady:           {StatePreparing, StateDecisionPending, StateResumed, StateWatching, StateHeld, StateDone, StateExpired},
	StateBlocked:         {StateWatching, StatePreparing, StateReady, StateDecisionPending, StateResumed, StateHeld, StateDone, StateExpired},
	StateDecisionPending: {StateResumed, StatePreparing, StateWatching, StateHeld, StateDone, StateExpired},
	StateResumed:         {StateWatching, StatePreparing, StateReady, StateBlocked, StateDecisionPending, StateHeld, StateDone, StateExpired},
	StateHeld:            {StateWatching, StatePreparing, StateReady, StateDecisionPending, StateResumed, StateDone, StateExpired},
	StateDone:            {},
	StateExpired:         {},
}

// CanTransition reports whether from -> to is a legal move. A same-state
// move is a legal no-op so duplicate events stay harmless.
func CanTransition(from, to State) bool {
	if from == to {
		return validState(from)
	}
	for _, allowed := range validTransitions[from] {
		if allowed == to {
			return true
		}
	}
	return false
}

func validState(s State) bool {
	_, ok := validTransitions[s]
	return ok
}

func validSourceKind(k SourceKind) bool {
	switch k {
	case "", SourceGoal, SourceSchedule, SourceSubagent, SourceHealth, SourceManual, SourceDecision:
		return true
	}
	return false
}

func validBlockerKind(k BlockerKind) bool {
	switch k {
	case "", BlockerExternalService, BlockerMissingInput, BlockerPermission, BlockerDecision,
		BlockerFailedWork, BlockerSchedule, BlockerHealth, BlockerUnknown:
		return true
	}
	return false
}

func validWatchKind(k WatchKind) bool {
	switch k {
	case "", WatchTime, WatchCommand, WatchFile, WatchHTTPStatus, WatchJobState,
		WatchTaskState, WatchHealthState, WatchManual:
		return true
	}
	return false
}

func validAuthority(a AuthorityLevel) bool {
	switch a {
	case "", AuthorityObserve, AuthorityPrepare, AuthorityResumeApprovedWork:
		return true
	}
	return false
}

// ValidateItem checks an item's shape before it is stored.
func ValidateItem(it Item) error {
	if strings.TrimSpace(it.Title) == "" {
		return fmt.Errorf("%w: it needs a title", ErrInvalidItem)
	}
	if !validState(it.State) && it.State != "" {
		return fmt.Errorf("%w: I do not know the state %q", ErrInvalidItem, it.State)
	}
	if !validSourceKind(it.SourceKind) {
		return fmt.Errorf("%w: I do not know where %q came from", ErrInvalidItem, it.SourceKind)
	}
	if !validBlockerKind(it.BlockerKind) {
		return fmt.Errorf("%w: I do not know what kind of blocker %q is", ErrInvalidItem, it.BlockerKind)
	}
	if !validWatchKind(it.WatchKind) {
		return fmt.Errorf("%w: I do not know how to watch for %q", ErrInvalidItem, it.WatchKind)
	}
	if !validAuthority(it.AuthorityLevel) {
		return fmt.Errorf("%w: I do not know how far %q lets me go", ErrInvalidItem, it.AuthorityLevel)
	}
	scope := NormalizeScope(it.OwnerScope)
	if scope == ScopeNone || scope == ScopeShared {
		return fmt.Errorf("%w: this has to belong to you or to one group", ErrScopeViolation)
	}
	if it.EffectiveCreatorRole() == RoleMember && scope == ScopeOwner {
		return fmt.Errorf("%w: something a group member started cannot become your private item", ErrScopeViolation)
	}
	if it.BackoffLevel < 0 {
		return fmt.Errorf("%w: the wait between checks cannot be negative", ErrInvalidItem)
	}
	return nil
}

// ValidateDecision checks a decision's shape: bounded options, unique IDs,
// and a recommendation that names a real option.
func (p Policy) ValidateDecision(d Decision) error {
	p = p.normalized()
	if strings.TrimSpace(d.FollowThroughID) == "" {
		return fmt.Errorf("%w: it needs to say which open item it is about", ErrInvalidDecision)
	}
	if strings.TrimSpace(d.Question) == "" {
		return fmt.Errorf("%w: it needs a question", ErrInvalidDecision)
	}
	if len(d.Options) == 0 {
		return fmt.Errorf("%w: it needs at least one choice", ErrInvalidDecision)
	}
	if len(d.Options) > p.MaxOptions {
		return fmt.Errorf("%w: at most %d choices, please", ErrInvalidDecision, p.MaxOptions)
	}
	seen := map[string]bool{}
	for _, opt := range d.Options {
		if strings.TrimSpace(opt.ID) == "" || strings.TrimSpace(opt.Label) == "" {
			return fmt.Errorf("%w: every choice needs a name", ErrInvalidDecision)
		}
		if seen[opt.ID] {
			return fmt.Errorf("%w: the choice %q appears twice", ErrInvalidDecision, opt.ID)
		}
		seen[opt.ID] = true
		if opt.NextState != "" && !validState(opt.NextState) {
			return fmt.Errorf("%w: the choice %q leads somewhere I do not know (%q)", ErrInvalidDecision, opt.ID, opt.NextState)
		}
	}
	if d.RecommendedOptionID != "" && !seen[d.RecommendedOptionID] {
		return fmt.Errorf("%w: the suggested choice %q is not one of the choices", ErrInvalidDecision, d.RecommendedOptionID)
	}
	return nil
}

// ActionKind names something proactive work might try to do. The authority
// guard sorts these into preparation, approved resumption, and forbidden.
type ActionKind string

const (
	ActionObserve           ActionKind = "observe"
	ActionReadOnlyCheck     ActionKind = "read_only_check"
	ActionCollectLogs       ActionKind = "collect_logs"
	ActionDraftPatch        ActionKind = "draft_patch"
	ActionDraftPlan         ActionKind = "draft_plan"
	ActionDraftMessage      ActionKind = "draft_message"
	ActionCompareOptions    ActionKind = "compare_options"
	ActionPreparePack       ActionKind = "prepare_pack"
	ActionResumeApproved    ActionKind = "resume_approved_work"
	ActionPublish           ActionKind = "publish"
	ActionPost              ActionKind = "post"
	ActionSubmit            ActionKind = "submit"
	ActionSpend             ActionKind = "spend"
	ActionBuy               ActionKind = "buy"
	ActionDeploy            ActionKind = "deploy"
	ActionPush              ActionKind = "push"
	ActionMessageThirdParty ActionKind = "message_third_party"
	ActionDelete            ActionKind = "delete"
	ActionOverwrite         ActionKind = "overwrite"
	ActionWidenScope        ActionKind = "widen_scope"
	ActionBypassPreference  ActionKind = "bypass_preference"
	ActionClaimUnmeasured   ActionKind = "claim_unmeasured_improvement"
)

// IsForbiddenAction reports whether an action is never available to
// proactive work at any authority level. These need explicit owner approval
// outside the follow-through loop, every time.
func IsForbiddenAction(a ActionKind) bool {
	switch a {
	case ActionPublish, ActionPost, ActionSubmit, ActionSpend, ActionBuy,
		ActionDeploy, ActionPush, ActionMessageThirdParty, ActionDelete,
		ActionOverwrite, ActionWidenScope, ActionBypassPreference,
		ActionClaimUnmeasured:
		return true
	}
	return false
}

func isPrepareAction(a ActionKind) bool {
	switch a {
	case ActionObserve, ActionReadOnlyCheck, ActionCollectLogs, ActionDraftPatch,
		ActionDraftPlan, ActionDraftMessage, ActionCompareOptions, ActionPreparePack:
		return true
	}
	return false
}

// CheckAuthority reports whether an item's authority level permits an
// action. Prepare-only is the default posture: draft, compare, and collect,
// but never publish, spend, delete, message third parties, widen scope, or
// bypass a stated preference.
func CheckAuthority(it Item, a ActionKind) error {
	if IsForbiddenAction(a) {
		return fmt.Errorf("%w: %s is something you have to approve directly, not through me checking back", ErrAuthorityViolation, a)
	}
	level := it.AuthorityLevel
	if level == "" {
		level = AuthorityPrepare
	}
	switch level {
	case AuthorityObserve:
		if a == ActionObserve || a == ActionReadOnlyCheck {
			return nil
		}
	case AuthorityPrepare:
		if isPrepareAction(a) {
			return nil
		}
	case AuthorityResumeApprovedWork:
		if isPrepareAction(a) || a == ActionResumeApproved {
			return nil
		}
	}
	return fmt.Errorf("%w: I am only allowed to go as far as %s here, so %s is out", ErrAuthorityViolation, level, a)
}

// GuardPreparation checks a planned preparation run's actions and returns
// the first violation, if any.
func GuardPreparation(it Item, actions []ActionKind) error {
	for _, a := range actions {
		if err := CheckAuthority(it, a); err != nil {
			return err
		}
	}
	return nil
}

// RedactTarget renders a watch target safe for summaries and surfaces: URL
// userinfo and query strings are stripped and the result is truncated. The
// raw target stays in the registry for the probe; only the redacted form
// may be shown.
func RedactTarget(target string) string {
	t := strings.TrimSpace(target)
	if u, err := url.Parse(t); err == nil && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		t = u.String()
	}
	return truncate(cleanText(t), 120)
}

// cleanText makes a string safe for a user-facing surface: single line, no
// em dashes.
func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\u2014", ", ")
	s = strings.ReplaceAll(s, "\u2013", "-")
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

// truncate cuts s to at most max bytes on a rune boundary, marking the cut.
func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	cut := s[:max-3]
	for !utf8.ValidString(cut) && len(cut) > 0 {
		cut = cut[:len(cut)-1]
	}
	return strings.TrimSpace(cut) + "..."
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is effectively unreachable; fall back to a
		// time-derived value rather than failing registration.
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// ModelVerdict is the fixed output shape a small model returns for one
// item: verdict, evidence, options if needed, next state.
type ModelVerdict struct {
	Verdict     string   `json:"verdict"`
	Evidence    string   `json:"evidence,omitempty"`
	ArtifactRef string   `json:"artifact_ref,omitempty"`
	Options     []Option `json:"options,omitempty"`
	Question    string   `json:"question,omitempty"`
	NextState   State    `json:"next_state"`
}

// ParseModelOutput validates raw model output against an item. Anything
// malformed, out of shape, or asking for an illegal transition is an error
// and must not transition state.
func (p Policy) ParseModelOutput(it Item, data []byte) (ModelVerdict, error) {
	p = p.normalized()
	var v ModelVerdict
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return ModelVerdict{}, fmt.Errorf("%w: %v", ErrInvalidModelOutput, err)
	}
	switch v.Verdict {
	case "ready", "blocked", "decision", "watching", "held", "done", "resumed", "no_change":
	default:
		return ModelVerdict{}, fmt.Errorf("%w: I do not know what %q means here", ErrInvalidModelOutput, v.Verdict)
	}
	if !validState(v.NextState) {
		return ModelVerdict{}, fmt.Errorf("%w: I do not know the state %q", ErrInvalidModelOutput, v.NextState)
	}
	if !CanTransition(it.State, v.NextState) {
		return ModelVerdict{}, fmt.Errorf("%w: this cannot go from %s to %s", ErrInvalidModelOutput, it.State, v.NextState)
	}
	if v.Verdict == "decision" {
		if v.NextState != StateDecisionPending {
			return ModelVerdict{}, fmt.Errorf("%w: asking you means waiting on your answer", ErrInvalidModelOutput)
		}
		d := Decision{
			FollowThroughID: it.ID,
			Question:        v.Question,
			Options:         v.Options,
		}
		if err := p.ValidateDecision(d); err != nil {
			return ModelVerdict{}, fmt.Errorf("%w: %v", ErrInvalidModelOutput, err)
		}
	} else if len(v.Options) > 0 {
		return ModelVerdict{}, fmt.Errorf("%w: choices only make sense when I am asking you", ErrInvalidModelOutput)
	}
	if len(v.Evidence) > 2000 {
		return ModelVerdict{}, fmt.Errorf("%w: that is more detail than I can keep here", ErrInvalidModelOutput)
	}
	if v.ArtifactRef != "" && (len(v.ArtifactRef) > 512 || strings.ContainsAny(v.ArtifactRef, "\n\r")) {
		return ModelVerdict{}, fmt.Errorf("%w: point me at the prepared work with a plain path or name", ErrInvalidModelOutput)
	}
	// A model verdict can never widen authority: resuming requires the item
	// to already carry resume authority.
	if v.NextState == StateResumed && it.AuthorityLevel != AuthorityResumeApprovedWork {
		return ModelVerdict{}, fmt.Errorf("%w: picking this back up needs your go-ahead first", ErrInvalidModelOutput)
	}
	v.Evidence = truncate(cleanText(v.Evidence), 500)
	return v, nil
}

// StatePacket renders the bounded job packet a model receives for one item.
// It is capped so a small model never administers a queue, only one item.
func (p Policy) StatePacket(it Item, evidence string) string {
	p = p.normalized()
	allowed := "get things ready, nothing more"
	switch it.AuthorityLevel {
	case AuthorityObserve:
		allowed = "just watch and report back"
	case AuthorityResumeApprovedWork:
		allowed = "get things ready, or pick back up work already approved"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "While %s is waiting", cleanText(it.Title))
	if it.Objective != "" {
		fmt.Fprintf(&b, " (%s)", truncate(cleanText(it.Objective), 400))
	}
	fmt.Fprintf(&b, ", it is %s.\n", sessionStatePhrase(it))
	if it.BlockerSummary != "" {
		fmt.Fprintf(&b, "It is stuck on: %s\n", truncate(cleanText(it.BlockerSummary), 300))
	}
	if evidence != "" {
		fmt.Fprintf(&b, "What just changed: %s\n", truncate(cleanText(evidence), 500))
	}
	if it.PrepareHint != "" {
		fmt.Fprintf(&b, "Getting this ready would help: %s\n", truncate(cleanText(it.PrepareHint), 300))
	}
	fmt.Fprintf(&b, "You may %s.\n", allowed)
	b.WriteString("Reply with your judgement, what you saw, where the prepared work is, " +
		"choices if the user needs to decide, and what should happen next. " +
		"Never publish, spend, delete, message anyone else, or claim something got better without measuring it.\n")
	return truncate(b.String(), p.StatePacketCap)
}

// SessionContext renders the capped injection for a returning session: only
// open items visible in the scope, decision and ready items first. It is
// meant to sit past the cache seam, never in the stable prefix. An empty
// result means inject nothing.
func (p Policy) SessionContext(items []Item, runScope, sessionID string) string {
	p = p.normalized()
	open := make([]Item, 0, len(items))
	for _, it := range items {
		if !it.Open() || !VisibleInScope(it, runScope) {
			continue
		}
		if sessionID != "" && it.SessionID != "" && it.SessionID != sessionID {
			continue
		}
		open = append(open, it)
	}
	if len(open) == 0 {
		return ""
	}
	sort.SliceStable(open, func(i, j int) bool {
		return stateRank(open[i].State) < stateRank(open[j].State)
	})
	lines := []string{"Things still open from earlier:"}
	for _, it := range open {
		line := "- " + cleanText(it.Title) + ": " + sessionStatePhrase(it)
		if it.BlockerSummary != "" && it.State != StateReady && it.State != StateDecisionPending {
			line += "; " + truncate(cleanText(it.BlockerSummary), 120)
		}
		if len(it.PreparedArtifactRefs) > 0 {
			line += "; something is ready to show"
		}
		candidate := strings.Join(append(append([]string{}, lines...), line), "\n")
		if len(candidate) > p.SessionContextCap {
			break
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 {
		return truncate(lines[0]+" "+cleanText(open[0].Title), p.SessionContextCap)
	}
	return strings.Join(lines, "\n")
}

func stateRank(s State) int {
	switch s {
	case StateDecisionPending:
		return 0
	case StateReady:
		return 1
	case StateBlocked:
		return 2
	case StatePreparing:
		return 3
	case StateWatching:
		return 4
	case StateResumed:
		return 5
	case StateHeld:
		return 6
	}
	return 7
}

// sessionStatePhrase says where an open item stands in plain words, the
// way a person would describe it, never the registry's state names. It
// feeds the per-request tail and the evening digest alike.
func sessionStatePhrase(it Item) string {
	switch it.State {
	case StateDecisionPending:
		return "waiting on you"
	case StateReady:
		return "ready for you to look at"
	case StateBlocked:
		return "stuck"
	case StatePreparing:
		return "being prepared"
	case StateWatching:
		return "waiting on a change"
	case StateResumed:
		return "back in progress"
	case StateHeld:
		return "put aside"
	}
	return "still open"
}

// DigestKind names a rhythm view over open items.
type DigestKind string

const (
	DigestMorning DigestKind = "morning"
	DigestEvening DigestKind = "evening"
	DigestMistake DigestKind = "mistake"
)

// Digest is a deterministic rhythm view. Fingerprints records exactly what
// the digest covered so the caller can suppress repeats across rhythm and
// follow-through delivery.
type Digest struct {
	Kind         DigestKind
	Text         string
	Lines        []string
	Fingerprints []string
	ItemIDs      []string
}

// DigestFingerprint identifies one item's contribution to a digest. The same
// item in the same state with the same evidence never repeats.
func DigestFingerprint(it Item) string {
	return Fingerprint(it.ID, string(it.State), it.LastFingerprint, it.DecisionID)
}

// BuildDigest assembles a morning, evening, or mistake digest from registry
// state. Items whose digest fingerprint is in alreadySent are skipped, as
// are duplicates inside the digest itself. An empty Text means send
// nothing.
func (p Policy) BuildDigest(kind DigestKind, items []Item, decisions []Decision, now time.Time, alreadySent map[string]bool) Digest {
	p = p.normalized()
	pendingByItem := map[string]Decision{}
	for _, d := range decisions {
		if d.State == DecisionPending {
			pendingByItem[d.FollowThroughID] = d
		}
	}
	type entry struct {
		line string
		it   Item
	}
	var sections []struct {
		title   string
		entries []entry
	}
	add := func(title string, it Item, line string) {
		for i := range sections {
			if sections[i].title == title {
				sections[i].entries = append(sections[i].entries, entry{line, it})
				return
			}
		}
		sections = append(sections, struct {
			title   string
			entries []entry
		}{title, []entry{{line, it}}})
	}
	sorted := append([]Item(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if stateRank(sorted[i].State) != stateRank(sorted[j].State) {
			return stateRank(sorted[i].State) < stateRank(sorted[j].State)
		}
		return sorted[i].Title < sorted[j].Title
	})
	dayStart := time.Date(now.In(p.Location).Year(), now.In(p.Location).Month(), now.In(p.Location).Day(), 0, 0, 0, 0, p.Location)
	for _, it := range sorted {
		switch kind {
		case DigestMorning:
			switch {
			case it.State == StateDecisionPending:
				q := ""
				if d, ok := pendingByItem[it.ID]; ok {
					q = ": " + truncate(cleanText(d.Question), 140)
				}
				add("Waiting on you", it, cleanText(it.Title)+q)
			case it.State == StateReady:
				add("Ready to look at", it, cleanText(it.Title)+readySuffix(it))
			case it.State == StateResumed:
				add("Back on", it, cleanText(it.Title))
			}
		case DigestEvening:
			switch {
			case it.Open() && !it.LastChangedAt.IsZero() && !it.LastChangedAt.Before(dayStart):
				add("Moved today", it, cleanText(it.Title)+": "+sessionStatePhrase(it))
			case it.State == StateBlocked || it.State == StateWatching:
				add("Still stuck", it, cleanText(it.Title)+blockedSuffix(it))
			case it.State == StateDecisionPending:
				add("Needs your call", it, cleanText(it.Title))
			case it.State == StateReady:
				add("Ready to look at", it, cleanText(it.Title)+readySuffix(it))
			}
		case DigestMistake:
			switch {
			case it.BlockerKind == BlockerFailedWork && it.Open():
				add("Work got lost", it, cleanText(it.Title)+blockedSuffix(it))
			case it.State == StateExpired:
				add("Let go", it, cleanText(it.Title))
			case it.NotificationCount > p.DailyCap:
				add("Mentioned a lot", it, fmt.Sprintf("%s: mentioned %d times", cleanText(it.Title), it.NotificationCount))
			case it.Open() && it.BackoffLevel >= 6:
				add("Keeps getting stuck", it, cleanText(it.Title)+blockedSuffix(it))
			}
		}
	}
	if kind == DigestMistake {
		for _, d := range decisions {
			if d.State != DecisionExpired {
				continue
			}
			for _, it := range sorted {
				if it.ID == d.FollowThroughID {
					add("Questions that timed out", it, cleanText(it.Title)+": "+truncate(cleanText(d.Question), 140))
				}
			}
		}
	}
	digest := Digest{Kind: kind}
	seen := map[string]bool{}
	var out []string
	for _, section := range sections {
		var lines []string
		for _, e := range section.entries {
			fp := DigestFingerprint(e.it)
			if seen[fp] || alreadySent[fp] {
				continue
			}
			seen[fp] = true
			lines = append(lines, "- "+e.line)
			digest.Fingerprints = append(digest.Fingerprints, fp)
			digest.ItemIDs = append(digest.ItemIDs, e.it.ID)
		}
		if len(lines) > 0 {
			out = append(out, section.title+":")
			out = append(out, lines...)
			digest.Lines = append(digest.Lines, lines...)
		}
	}
	if len(out) == 0 {
		return Digest{Kind: kind}
	}
	digest.Text = strings.Join(out, "\n")
	return digest
}

func readySuffix(it Item) string {
	if len(it.PreparedArtifactRefs) > 0 {
		return ": something ready to show you"
	}
	return ""
}

func blockedSuffix(it Item) string {
	if it.BlockerSummary != "" {
		return ": " + truncate(cleanText(it.BlockerSummary), 140)
	}
	return ""
}
