package followthrough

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

	"ceraa/harness/flock"
	"ceraa/internal/atomicfile"
)

const schemaVersion = 1

const (
	maxTransitionsKept   = 50
	maxNotifiedKept      = 100
	maxProcessedEvents   = 500
	summaryCap           = 500
	defaultItemLifetime  = 30 * 24 * time.Hour
	reconcileActor       = "watcher"
	notificationActor    = "watcher"
	decisionExpiryReason = "the question timed out"
)

// registry is the on-disk document. One JSON file, atomically replaced at
// 0600, holding items, decisions, daily notification counts, and processed
// event IDs for duplicate delivery protection.
type registry struct {
	Version         int            `json:"version"`
	Items           []Item         `json:"items,omitempty"`
	Decisions       []Decision     `json:"decisions,omitempty"`
	NotifyCounts    map[string]int `json:"notify_counts,omitempty"`
	ProcessedEvents []string       `json:"processed_events,omitempty"`
}

// Store is the durable follow-through registry. Every operation reloads the
// document under a file lock and persists before returning, so a restart
// never replays a message or loses a transition. State is persisted before
// any notification is handed out.
type Store struct {
	path   string
	policy Policy
	now    func() time.Time
	mu     sync.Mutex
}

// NewStore opens (or lazily creates) the registry at path.
func NewStore(path string, policy Policy) *Store {
	return &Store{path: path, policy: policy.normalized(), now: time.Now}
}

// Policy returns the store policy.
func (s *Store) Policy() Policy { return s.policy }

// Path returns the registry file path.
func (s *Store) Path() string { return s.path }

// SetClock overrides the clock. Tests use it; production leaves time.Now.
func (s *Store) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

func (s *Store) load() (*registry, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return &registry{Version: schemaVersion, NotifyCounts: map[string]int{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc registry
	if err := json.Unmarshal(data, &doc); err != nil {
		// A corrupt registry is never silently reset: open commitments
		// would vanish. Surface the error and leave the file untouched.
		return nil, fmt.Errorf("the list of open things is damaged: %w", err)
	}
	if doc.Version == 0 {
		doc.Version = schemaVersion
	}
	if doc.NotifyCounts == nil {
		doc.NotifyCounts = map[string]int{}
	}
	return &doc, nil
}

func (s *Store) save(doc *registry) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	doc.Version = schemaVersion
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(s.path, append(data, '\n'), 0o600)
}

// mutate runs fn against a freshly loaded document under lock and persists
// it when fn reports a change. fn returns (changed, err).
func (s *Store) mutate(fn func(doc *registry) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	lock, err := flock.Acquire(s.path + ".lock")
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	doc, err := s.load()
	if err != nil {
		return err
	}
	changed, err := fn(doc)
	if changed {
		if saveErr := s.save(doc); saveErr != nil {
			return saveErr
		}
	}
	return err
}

func (s *Store) read(fn func(doc *registry) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return err
	}
	return fn(doc)
}

func findItem(doc *registry, id string) *Item {
	for i := range doc.Items {
		if doc.Items[i].ID == id {
			return &doc.Items[i]
		}
	}
	return nil
}

func findDecision(doc *registry, id string) *Decision {
	for i := range doc.Decisions {
		if doc.Decisions[i].ID == id {
			return &doc.Decisions[i]
		}
	}
	return nil
}

func recordTransition(it *Item, to State, actor, reason, prevPrint, newPrint string, at time.Time) {
	it.Transitions = append(it.Transitions, Transition{
		From:            it.State,
		To:              to,
		Actor:           actor,
		Reason:          truncate(cleanText(reason), summaryCap),
		PrevFingerprint: prevPrint,
		NewFingerprint:  newPrint,
		At:              at,
	})
	if len(it.Transitions) > maxTransitionsKept {
		it.Transitions = it.Transitions[len(it.Transitions)-maxTransitionsKept:]
	}
	it.State = to
	it.UpdatedAt = at
}

// transitionTo validates and applies a state move on a loaded item.
func transitionTo(it *Item, to State, actor, reason, newPrint string, at time.Time) error {
	if !CanTransition(it.State, to) {
		return fmt.Errorf("%w: %s to %s", ErrInvalidTransition, it.State, to)
	}
	if it.State == to {
		it.UpdatedAt = at
		return nil
	}
	recordTransition(it, to, actor, reason, it.LastFingerprint, newPrint, at)
	return nil
}

// CreateItem registers a commitment with design defaults: prepare-only
// authority, watching state, first check one interval out, redacted watch
// target, and a bounded lifetime. A caller-supplied ID must be unique.
func (s *Store) CreateItem(it Item) (Item, error) {
	now := s.now()
	if it.ID == "" {
		it.ID = newID("ft")
	}
	it.OwnerScope = NormalizeScope(it.OwnerScope)
	if it.State == "" {
		it.State = StateWatching
	}
	if it.AuthorityLevel == "" {
		it.AuthorityLevel = AuthorityPrepare
	}
	if it.WatchKind == "" {
		it.WatchKind = WatchManual
	}
	if it.WatchTargetRedacted == "" && it.WatchTarget != "" {
		it.WatchTargetRedacted = RedactTarget(it.WatchTarget)
	}
	it.Title = truncate(cleanText(it.Title), 200)
	it.Objective = truncate(cleanText(it.Objective), 1000)
	it.BlockerSummary = truncate(cleanText(it.BlockerSummary), summaryCap)
	it.PrepareHint = truncate(cleanText(it.PrepareHint), summaryCap)
	if it.CreatedAt.IsZero() {
		it.CreatedAt = now
	}
	it.UpdatedAt = now
	if it.NextCheckAt.IsZero() && it.Open() {
		it.NextCheckAt = now.Add(s.policy.IntervalFor(it))
	}
	if it.ExpiresAt.IsZero() {
		it.ExpiresAt = now.Add(defaultItemLifetime)
	}
	if err := ValidateItem(it); err != nil {
		return Item{}, err
	}
	err := s.mutate(func(doc *registry) (bool, error) {
		if findItem(doc, it.ID) != nil {
			return false, ErrItemExists
		}
		doc.Items = append(doc.Items, it)
		return true, nil
	})
	if err != nil {
		return Item{}, err
	}
	return it, nil
}

// UpsertBySource registers an item unless an open one already exists for
// the same scope and source, in which case the existing record is returned
// unchanged. This is the blocked-goal and subagent registration path:
// repeated registration never duplicates a commitment.
func (s *Store) UpsertBySource(it Item) (Item, bool, error) {
	var existing *Item
	err := s.read(func(doc *registry) error {
		for i := range doc.Items {
			cand := doc.Items[i]
			if cand.Open() && NormalizeScope(cand.OwnerScope) == NormalizeScope(it.OwnerScope) &&
				cand.SourceKind == it.SourceKind && cand.SourceID != "" && cand.SourceID == it.SourceID {
				cp := cand
				existing = &cp
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return Item{}, false, err
	}
	if existing != nil {
		return *existing, false, nil
	}
	created, err := s.CreateItem(it)
	return created, err == nil, err
}

// GetItem returns one item by ID.
func (s *Store) GetItem(id string) (Item, error) {
	var out Item
	found := false
	err := s.read(func(doc *registry) error {
		if it := findItem(doc, id); it != nil {
			out = *it
			found = true
		}
		return nil
	})
	if err != nil {
		return Item{}, err
	}
	if !found {
		return Item{}, ErrItemNotFound
	}
	return out, nil
}

// ListItems returns items visible in runScope, oldest first. Scope
// isolation is enforced here so callers cannot leak owner items into a
// group surface by forgetting to filter.
func (s *Store) ListItems(runScope string) ([]Item, error) {
	var out []Item
	err := s.read(func(doc *registry) error {
		out = FilterVisible(doc.Items, runScope)
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, err
}

// ListAllItems returns every item regardless of scope. Watcher and
// reconcile use it internally; owner surfaces must use ListItems.
func (s *Store) ListAllItems() ([]Item, error) {
	var out []Item
	err := s.read(func(doc *registry) error {
		out = append(out, doc.Items...)
		return nil
	})
	return out, err
}

// ListDecisions returns decisions for items visible in runScope, or all
// decisions when runScope is empty and the caller is internal machinery.
// Pass a real scope on any owner surface.
func (s *Store) ListDecisions(runScope string) ([]Decision, error) {
	var out []Decision
	err := s.read(func(doc *registry) error {
		if runScope == "" {
			out = append(out, doc.Decisions...)
			return nil
		}
		visible := map[string]bool{}
		for _, it := range FilterVisible(doc.Items, runScope) {
			visible[it.ID] = true
		}
		for _, d := range doc.Decisions {
			if visible[d.FollowThroughID] {
				out = append(out, d)
			}
		}
		return nil
	})
	return out, err
}

// GetDecision returns one decision by ID.
func (s *Store) GetDecision(id string) (Decision, error) {
	var out Decision
	found := false
	err := s.read(func(doc *registry) error {
		if d := findDecision(doc, id); d != nil {
			out = *d
			found = true
		}
		return nil
	})
	if err != nil {
		return Decision{}, err
	}
	if !found {
		return Decision{}, ErrDecisionNotFound
	}
	return out, nil
}

// PendingDecision returns the pending decision for an item, if any.
func (s *Store) PendingDecision(itemID string) (Decision, bool, error) {
	var out Decision
	found := false
	err := s.read(func(doc *registry) error {
		for _, d := range doc.Decisions {
			if d.FollowThroughID == itemID && d.State == DecisionPending {
				out = d
				found = true
			}
		}
		return nil
	})
	return out, found, err
}

// Transition moves an item through the state machine and records the audit
// entry. Illegal moves change nothing.
func (s *Store) Transition(itemID string, to State, actor, reason string) (Item, error) {
	now := s.now()
	var out Item
	err := s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if err := transitionTo(it, to, actor, reason, it.LastFingerprint, now); err != nil {
			return false, err
		}
		out = *it
		return true, nil
	})
	return out, err
}

// UpdateItem applies a caller mutation to a loaded item, then validates the
// result and any state change against the state machine. Identity fields
// (ID, scope, creator) cannot be changed through it.
func (s *Store) UpdateItem(itemID string, actor string, fn func(*Item) error) (Item, error) {
	now := s.now()
	var out Item
	err := s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		before := *it
		if err := fn(it); err != nil {
			return false, err
		}
		it.ID = before.ID
		it.OwnerScope = before.OwnerScope
		it.CreatorID = before.CreatorID
		it.CreatorRole = before.CreatorRole
		it.CreatedAt = before.CreatedAt
		if it.State != before.State {
			if !CanTransition(before.State, it.State) {
				return false, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, before.State, it.State)
			}
			to := it.State
			it.State = before.State
			recordTransition(it, to, actor, "updated", before.LastFingerprint, it.LastFingerprint, now)
		}
		it.BlockerSummary = truncate(cleanText(it.BlockerSummary), summaryCap)
		it.LastProbeSummary = truncate(cleanText(it.LastProbeSummary), summaryCap)
		if err := ValidateItem(*it); err != nil {
			return false, err
		}
		it.UpdatedAt = now
		out = *it
		return true, nil
	})
	return out, err
}

// BeginPreparation fences a preparation run: the item moves to preparing
// with the child and attempt recorded before the run starts, so a restart
// can tell live work from lost work. Authority must permit preparation.
func (s *Store) BeginPreparation(itemID, childID, attemptID string) (Item, error) {
	now := s.now()
	var out Item
	err := s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if err := CheckAuthority(*it, ActionPreparePack); err != nil {
			return false, err
		}
		if err := transitionTo(it, StatePreparing, "preparation", "getting things ready", it.LastFingerprint, now); err != nil {
			return false, err
		}
		it.ChildID = childID
		it.AttemptID = attemptID
		it.UpdatedAt = now
		out = *it
		return true, nil
	})
	return out, err
}

// CompletePreparation records a finished preparation run and moves the item
// to the outcome state. A stale attempt ID is rejected so a late report
// from a replaced child cannot overwrite newer state.
func (s *Store) CompletePreparation(itemID, attemptID string, outcome State, artifactRefs []string, summary string) (Item, error) {
	now := s.now()
	var out Item
	err := s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if it.AttemptID != "" && attemptID != "" && it.AttemptID != attemptID {
			return false, fmt.Errorf("%w: that preparation was already replaced", ErrInvalidTransition)
		}
		switch outcome {
		case StateReady, StateDecisionPending, StateBlocked, StateWatching, StateHeld:
		default:
			return false, fmt.Errorf("%w: preparation cannot finish as %s", ErrInvalidTransition, outcome)
		}
		if err := transitionTo(it, outcome, "preparation", summary, it.LastFingerprint, now); err != nil {
			return false, err
		}
		for _, ref := range artifactRefs {
			ref = strings.TrimSpace(ref)
			if ref == "" || len(ref) > 512 {
				continue
			}
			known := false
			for _, have := range it.PreparedArtifactRefs {
				if have == ref {
					known = true
				}
			}
			if !known {
				it.PreparedArtifactRefs = append(it.PreparedArtifactRefs, ref)
			}
		}
		it.PreparedFingerprint = it.LastFingerprint
		it.LastPreparedAt = now
		it.ChildID = ""
		it.AttemptID = ""
		it.UpdatedAt = now
		out = *it
		return true, nil
	})
	return out, err
}

// CreateDecision records a decision for an item, superseding any pending
// decision for the same item, and moves the item to decision_pending. A
// superseded decision can never execute. Expiry defaults to the policy
// decision expiry (7 days).
func (s *Store) CreateDecision(d Decision) (Decision, Item, error) {
	now := s.now()
	if d.ID == "" {
		d.ID = newID("ftd")
	}
	d.Question = truncate(cleanText(d.Question), summaryCap)
	d.ContextSummary = truncate(cleanText(d.ContextSummary), summaryCap)
	d.RecommendationReason = truncate(cleanText(d.RecommendationReason), summaryCap)
	for i := range d.Options {
		d.Options[i].Label = truncate(cleanText(d.Options[i].Label), 120)
		d.Options[i].Cost = truncate(cleanText(d.Options[i].Cost), 200)
		d.Options[i].Risk = truncate(cleanText(d.Options[i].Risk), 200)
	}
	if err := s.policy.ValidateDecision(d); err != nil {
		return Decision{}, Item{}, err
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	if d.ExpiresAt.IsZero() {
		d.ExpiresAt = now.Add(s.policy.DecisionExpiry)
	}
	d.State = DecisionPending
	var outItem Item
	err := s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, d.FollowThroughID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if findDecision(doc, d.ID) != nil {
			return false, fmt.Errorf("%w: that question already exists", ErrInvalidDecision)
		}
		if !CanTransition(it.State, StateDecisionPending) {
			return false, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, it.State, StateDecisionPending)
		}
		version := 1
		for i := range doc.Decisions {
			old := &doc.Decisions[i]
			if old.FollowThroughID == d.FollowThroughID {
				if old.Version >= version {
					version = old.Version + 1
				}
				if old.State == DecisionPending {
					old.State = DecisionSuperseded
					old.SupersededBy = d.ID
				}
			}
		}
		d.Version = version
		doc.Decisions = append(doc.Decisions, d)
		if err := transitionTo(it, StateDecisionPending, "decision", d.Question, it.LastFingerprint, now); err != nil {
			return false, err
		}
		it.DecisionID = d.ID
		if it.BlockerKind == "" {
			it.BlockerKind = BlockerDecision
		}
		it.UpdatedAt = now
		outItem = *it
		return true, nil
	})
	if err != nil {
		return Decision{}, Item{}, err
	}
	return d, outItem, nil
}

// AnswerDecision records an owner's tap. The answer is bound to the item's
// scope: an answer arriving in another scope is refused. Expired and
// superseded decisions cannot execute. The item moves to the option's next
// state, or resumed by default; resuming requires resume authority or an
// explicit option action the owner just chose, which is itself the
// approval, so the tap is honoured either way.
func (s *Store) AnswerDecision(decisionID, optionID, answerScope, answeredBy string) (Decision, Item, Option, error) {
	return s.answerDecision("", decisionID, optionID, answerScope, answeredBy)
}

// AnswerDecisionEvent is AnswerDecision with duplicate-delivery protection:
// a repeated stable event ID is ignored instead of resuming twice.
func (s *Store) AnswerDecisionEvent(eventID, decisionID, optionID, answerScope, answeredBy string) (Decision, Item, Option, error) {
	return s.answerDecision(eventID, decisionID, optionID, answerScope, answeredBy)
}

func (s *Store) answerDecision(eventID, decisionID, optionID, answerScope, answeredBy string) (Decision, Item, Option, error) {
	now := s.now()
	var outDecision Decision
	var outItem Item
	var outOption Option
	err := s.mutate(func(doc *registry) (bool, error) {
		if eventID != "" {
			for _, seen := range doc.ProcessedEvents {
				if seen == eventID {
					return false, ErrDuplicateEvent
				}
			}
		}
		d := findDecision(doc, decisionID)
		if d == nil {
			return false, ErrDecisionNotFound
		}
		it := findItem(doc, d.FollowThroughID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if !VisibleInScope(*it, answerScope) {
			return false, fmt.Errorf("%w: that question does not belong to %s", ErrScopeViolation, NormalizeScope(answerScope))
		}
		if d.State != DecisionPending {
			return false, fmt.Errorf("%w: that question is already %s", ErrDecisionNotPending, d.State)
		}
		if !d.ExpiresAt.IsZero() && now.After(d.ExpiresAt) {
			d.State = DecisionExpired
			if it.State == StateDecisionPending {
				_ = transitionTo(it, StateHeld, reconcileActor, decisionExpiryReason, it.LastFingerprint, now)
			}
			return true, fmt.Errorf("%w: that question timed out", ErrDecisionNotPending)
		}
		var chosen *Option
		for i := range d.Options {
			if d.Options[i].ID == optionID {
				chosen = &d.Options[i]
			}
		}
		if chosen == nil {
			return false, fmt.Errorf("%w: %q is not one of the choices", ErrInvalidDecision, optionID)
		}
		next := chosen.NextState
		if next == "" {
			next = StateResumed
		}
		if !CanTransition(it.State, next) {
			return false, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, it.State, next)
		}
		d.State = DecisionAnswered
		d.AnsweredAt = now
		d.AnswerOptionID = optionID
		d.AnsweredBy = answeredBy
		if err := transitionTo(it, next, "owner", "you chose: "+chosen.Label, it.LastFingerprint, now); err != nil {
			return false, err
		}
		it.PendingNotification = false
		it.PendingFingerprint = ""
		it.UpdatedAt = now
		if eventID != "" {
			doc.ProcessedEvents = append(doc.ProcessedEvents, eventID)
			if len(doc.ProcessedEvents) > maxProcessedEvents {
				doc.ProcessedEvents = doc.ProcessedEvents[len(doc.ProcessedEvents)-maxProcessedEvents:]
			}
		}
		outDecision = *d
		outItem = *it
		outOption = *chosen
		return true, nil
	})
	if err != nil {
		// The expiry path persists the expired mark even though it reports
		// an error to the caller.
		return Decision{}, Item{}, Option{}, err
	}
	return outDecision, outItem, outOption, nil
}

// ExpireDue expires pending decisions past their deadline (items are held,
// not re-asked) and open items past their lifetime. It returns what
// changed so the watcher can notify once where action is needed.
func (s *Store) ExpireDue(now time.Time) (expiredDecisions []Decision, expiredItems []Item, err error) {
	err = s.mutate(func(doc *registry) (bool, error) {
		changed := false
		for i := range doc.Decisions {
			d := &doc.Decisions[i]
			if d.State == DecisionPending && !d.ExpiresAt.IsZero() && now.After(d.ExpiresAt) {
				d.State = DecisionExpired
				expiredDecisions = append(expiredDecisions, *d)
				changed = true
				if it := findItem(doc, d.FollowThroughID); it != nil && it.State == StateDecisionPending {
					_ = transitionTo(it, StateHeld, reconcileActor, decisionExpiryReason, it.LastFingerprint, now)
					it.NextCheckAt = now.Add(s.policy.MaxBackoff)
				}
			}
		}
		for i := range doc.Items {
			it := &doc.Items[i]
			if it.Open() && it.State != StateDecisionPending && !it.ExpiresAt.IsZero() && now.After(it.ExpiresAt) {
				if err := transitionTo(it, StateExpired, reconcileActor, "sat too long and was let go", it.LastFingerprint, now); err == nil {
					expiredItems = append(expiredItems, *it)
					changed = true
				}
			}
		}
		return changed, nil
	})
	return expiredDecisions, expiredItems, err
}

// DeleteBySessionIDs cascades session deletion to items and their
// decisions, following the existing tombstone pattern.
func (s *Store) DeleteBySessionIDs(sessionIDs []string) (int, error) {
	deleted := map[string]bool{}
	for _, id := range sessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			deleted[id] = true
		}
	}
	if len(deleted) == 0 {
		return 0, nil
	}
	removed := 0
	err := s.mutate(func(doc *registry) (bool, error) {
		goneItems := map[string]bool{}
		items := doc.Items[:0]
		for _, it := range doc.Items {
			if deleted[it.SessionID] {
				goneItems[it.ID] = true
				removed++
				continue
			}
			items = append(items, it)
		}
		doc.Items = items
		decisions := doc.Decisions[:0]
		for _, d := range doc.Decisions {
			if goneItems[d.FollowThroughID] {
				continue
			}
			decisions = append(decisions, d)
		}
		doc.Decisions = decisions
		return removed > 0, nil
	})
	return removed, err
}

// NotifyKind classifies a proactive message for the delivery policy.
type NotifyKind string

const (
	NotifyReady          NotifyKind = "ready"
	NotifyDecision       NotifyKind = "decision"
	NotifyBlockerCleared NotifyKind = "blocker_cleared"
	NotifyFailedWork     NotifyKind = "failed_work"
	NotifyChanged        NotifyKind = "changed"
	NotifyReview         NotifyKind = "review"
	NotifyExpiry         NotifyKind = "expiry"
	NotifyRecovery       NotifyKind = "recovery"
	NotifySafety         NotifyKind = "safety"
)

// NotifyVerdict is the delivery policy outcome. Exactly one of Send, Pend,
// or Suppress is set, with a plain reason.
type NotifyVerdict struct {
	Send     bool
	Pend     bool
	Suppress bool
	Reason   string
}

// EvaluateNotification applies the notification policy without persisting
// anything: same fingerprint never repeats, recovery only closes announced
// items, quiet hours and the daily cap pend ordinary messages, and a
// changed fingerprint inside cooldown pends instead of sending. Urgent
// safety messages bypass quiet hours and the cap but never dedupe.
func (p Policy) EvaluateNotification(it Item, kind NotifyKind, fingerprint string, urgent bool, now time.Time, sentToday int) NotifyVerdict {
	p = p.normalized()
	if fingerprint == "" {
		return NotifyVerdict{Suppress: true, Reason: "nothing really changed"}
	}
	if fingerprint == it.LastNotifiedPrint || fingerprint == it.ClaimedFingerprint {
		return NotifyVerdict{Suppress: true, Reason: "already mentioned this"}
	}
	for _, seen := range it.NotifiedFingerprints {
		if seen == fingerprint {
			return NotifyVerdict{Suppress: true, Reason: "already mentioned this"}
		}
	}
	if kind == NotifyRecovery && !it.Announced {
		return NotifyVerdict{Suppress: true, Reason: "only things you were told about get a closing note"}
	}
	if urgent {
		return NotifyVerdict{Send: true, Reason: "urgent"}
	}
	if p.InQuietHours(now) {
		return NotifyVerdict{Pend: true, Reason: "quiet hours, holding it for later"}
	}
	if sentToday >= p.DailyCap {
		return NotifyVerdict{Pend: true, Reason: "mentioned enough for today"}
	}
	if p.Cooldown > 0 && !it.LastNotifiedAt.IsZero() && now.Sub(it.LastNotifiedAt) < p.Cooldown {
		return NotifyVerdict{Pend: true, Reason: "mentioned this too recently"}
	}
	return NotifyVerdict{Send: true, Reason: "something real changed"}
}

// SentToday returns the ordinary proactive message count for a scope today.
func (s *Store) SentToday(scope string, now time.Time) (int, error) {
	count := 0
	err := s.read(func(doc *registry) error {
		count = doc.NotifyCounts[s.policy.DayKey(scope, now)]
		return nil
	})
	return count, err
}

// ClaimNotification evaluates the policy and persists the outcome before
// any message is sent. A Send verdict claims the fingerprint and counts
// against the daily cap immediately, so a restart or a second tick cannot
// repeat it. The caller delivers, then calls ConfirmNotification on success
// or FailNotification on failure. A Pend verdict records the pending change
// for a later tick. Suppress changes nothing.
func (s *Store) ClaimNotification(itemID string, kind NotifyKind, fingerprint, summary string, urgent bool, now time.Time) (NotifyVerdict, Item, error) {
	var verdict NotifyVerdict
	var out Item
	err := s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		sent := doc.NotifyCounts[s.policy.DayKey(it.OwnerScope, now)]
		verdict = s.policy.EvaluateNotification(*it, kind, fingerprint, urgent, now, sent)
		out = *it
		switch {
		case verdict.Send:
			it.ClaimedFingerprint = fingerprint
			it.PendingNotification = false
			it.PendingFingerprint = ""
			it.PendingKind = ""
			it.PendingSummary = ""
			if !urgent {
				doc.NotifyCounts[s.policy.DayKey(it.OwnerScope, now)] = sent + 1
			}
			it.UpdatedAt = now
			out = *it
			return true, nil
		case verdict.Pend:
			it.PendingNotification = true
			it.PendingFingerprint = fingerprint
			it.PendingKind = string(kind)
			it.PendingSummary = truncate(cleanText(summary), summaryCap)
			it.UpdatedAt = now
			out = *it
			return true, nil
		default:
			return false, nil
		}
	})
	return verdict, out, err
}

// ConfirmNotification marks a claimed notification as actually delivered:
// the fingerprint joins the never-repeat set and the item counts as
// announced.
func (s *Store) ConfirmNotification(itemID, fingerprint string, now time.Time) error {
	return s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if fingerprint != "" && it.ClaimedFingerprint != "" && it.ClaimedFingerprint != fingerprint {
			return false, fmt.Errorf("%w: that note was already handled another way", ErrInvalidTransition)
		}
		if fingerprint == "" {
			fingerprint = it.ClaimedFingerprint
		}
		it.ClaimedFingerprint = ""
		if fingerprint != "" {
			it.LastNotifiedPrint = fingerprint
			known := false
			for _, seen := range it.NotifiedFingerprints {
				if seen == fingerprint {
					known = true
				}
			}
			if !known {
				it.NotifiedFingerprints = append(it.NotifiedFingerprints, fingerprint)
				if len(it.NotifiedFingerprints) > maxNotifiedKept {
					it.NotifiedFingerprints = it.NotifiedFingerprints[len(it.NotifiedFingerprints)-maxNotifiedKept:]
				}
			}
		}
		it.LastNotifiedAt = now
		it.NotificationCount++
		it.Announced = true
		it.UpdatedAt = now
		return true, nil
	})
}

// FailNotification reports that delivery failed. The owner was not told, so
// the claim is released, the daily count is returned, and the change pends
// for a later tick instead of being marked sent.
func (s *Store) FailNotification(itemID, fingerprint, summary string, now time.Time) error {
	return s.mutate(func(doc *registry) (bool, error) {
		it := findItem(doc, itemID)
		if it == nil {
			return false, ErrItemNotFound
		}
		if fingerprint == "" {
			fingerprint = it.ClaimedFingerprint
		}
		if it.ClaimedFingerprint == fingerprint {
			key := s.policy.DayKey(it.OwnerScope, now)
			if doc.NotifyCounts[key] > 0 {
				doc.NotifyCounts[key]--
			}
		}
		it.ClaimedFingerprint = ""
		it.PendingNotification = true
		it.PendingFingerprint = fingerprint
		if summary != "" {
			it.PendingSummary = truncate(cleanText(summary), summaryCap)
		}
		it.UpdatedAt = now
		return true, nil
	})
}

// ApplyModelOutput validates model output and applies it only when valid.
// Invalid output changes nothing and returns the validation error.
func (s *Store) ApplyModelOutput(itemID string, data []byte, actor string) (ModelVerdict, Item, error) {
	it, err := s.GetItem(itemID)
	if err != nil {
		return ModelVerdict{}, Item{}, err
	}
	verdict, err := s.policy.ParseModelOutput(it, data)
	if err != nil {
		return ModelVerdict{}, it, err
	}
	now := s.now()
	var out Item
	err = s.mutate(func(doc *registry) (bool, error) {
		cur := findItem(doc, itemID)
		if cur == nil {
			return false, ErrItemNotFound
		}
		// Revalidate against current state in case it moved since the read.
		if _, err := s.policy.ParseModelOutput(*cur, data); err != nil {
			return false, err
		}
		if verdict.Verdict == "decision" {
			// Decision creation is a separate explicit step so options are
			// recorded as a durable decision, not a bare state move.
			return false, fmt.Errorf("%w: asking the user needs a proper question with choices", ErrInvalidModelOutput)
		}
		if err := transitionTo(cur, verdict.NextState, actor, verdict.Evidence, cur.LastFingerprint, now); err != nil {
			return false, err
		}
		if verdict.ArtifactRef != "" {
			known := false
			for _, have := range cur.PreparedArtifactRefs {
				if have == verdict.ArtifactRef {
					known = true
				}
			}
			if !known {
				cur.PreparedArtifactRefs = append(cur.PreparedArtifactRefs, verdict.ArtifactRef)
			}
		}
		if verdict.Evidence != "" {
			cur.LastProbeSummary = verdict.Evidence
		}
		cur.UpdatedAt = now
		out = *cur
		return true, nil
	})
	return verdict, out, err
}

// ReconcileResult describes one restart-recovery outcome.
type ReconcileResult struct {
	ItemID     string
	Title      string
	Action     string // retry_scheduled, decision_created, decision_expired, item_expired
	Loss       string
	DecisionID string
}

// Reconcile runs on boot. A preparation run with no live child and no
// report becomes failed_work: idempotent preparation is rescheduled for
// retry, anything else becomes a decision stating exactly what was lost.
// Expired decisions hold their items and expired items close. liveChild
// reports whether a preparation child is still running; nil means no child
// is live.
func (s *Store) Reconcile(now time.Time, liveChild func(childID string) bool) ([]ReconcileResult, error) {
	var results []ReconcileResult
	expiredDecisions, expiredItems, err := s.ExpireDue(now)
	if err != nil {
		return nil, err
	}
	for _, d := range expiredDecisions {
		results = append(results, ReconcileResult{
			ItemID: d.FollowThroughID, Action: "decision_expired",
			Loss: "That question timed out: " + d.Question, DecisionID: d.ID,
		})
	}
	for _, it := range expiredItems {
		results = append(results, ReconcileResult{
			ItemID: it.ID, Title: it.Title, Action: "item_expired",
			Loss: "That sat too long, so I let it go.",
		})
	}
	items, err := s.ListAllItems()
	if err != nil {
		return results, err
	}
	for _, it := range items {
		if it.State != StatePreparing {
			continue
		}
		if it.ChildID != "" && liveChild != nil && liveChild(it.ChildID) {
			continue
		}
		loss := "I was getting this ready when Ceraa restarted, and that work did not survive"
		// No child or attempt ids in what the user reads: the loss is
		// the same either way, and the ids only help in logs.
		if it.IdempotentPreparation {
			updated, err := s.UpdateItem(it.ID, reconcileActor, func(cur *Item) error {
				cur.State = StateWatching
				cur.BlockerKind = BlockerFailedWork
				cur.BlockerSummary = loss + ". I will try again."
				cur.ChildID = ""
				cur.AttemptID = ""
				cur.NextCheckAt = now
				cur.BackoffLevel = 0
				return nil
			})
			if err != nil {
				return results, err
			}
			_ = updated
			results = append(results, ReconcileResult{
				ItemID: it.ID, Title: it.Title, Action: "retry_scheduled", Loss: loss,
			})
			continue
		}
		// Non-idempotent or authority-sensitive work becomes a decision,
		// never a silent retry.
		if _, err := s.UpdateItem(it.ID, reconcileActor, func(cur *Item) error {
			cur.BlockerKind = BlockerFailedWork
			cur.BlockerSummary = loss
			cur.ChildID = ""
			cur.AttemptID = ""
			return nil
		}); err != nil {
			return results, err
		}
		decision, _, err := s.CreateDecision(Decision{
			FollowThroughID: it.ID,
			Question:        "I lost the prep work for \"" + it.Title + "\" in a restart. Redo it, leave it, or drop it?",
			ContextSummary:  loss + ". Nothing prepared was saved.",
			Options: []Option{
				{ID: "retry", Label: "Redo the prep", Action: "get it ready again from scratch", Reversible: true, NextState: StatePreparing},
				{ID: "hold", Label: "Leave it", Action: "put it aside and stop checking for now", Reversible: true, NextState: StateHeld},
				{ID: "close", Label: "Drop it", Action: "let it go for good", Reversible: false, NextState: StateDone},
			},
			RecommendedOptionID:  "hold",
			RecommendationReason: "redoing it blind could repeat something, so that is your call",
		})
		if err != nil {
			return results, err
		}
		results = append(results, ReconcileResult{
			ItemID: it.ID, Title: it.Title, Action: "decision_created",
			Loss: loss, DecisionID: decision.ID,
		})
	}
	return results, nil
}
