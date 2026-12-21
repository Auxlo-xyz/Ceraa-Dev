// Package sessionstore persists session history and operation state.
// Each session is stored as an atomically replaced JSON document with recovery checkpoints.
// Fork support creates a new session by copying history up to a turn boundary.
package sessionstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/harness/flock"
	"ceraa/harness/llm"
	"ceraa/harness/redact"
	"ceraa/internal/atomicfile"
	"ceraa/internal/logger"
	"ceraa/internal/sessiondb"
	"ceraa/internal/textutil"
	"encoding/binary"
)

// schemaVersion marks the record format. Version 4 moves the messages out of
// the record into the message log (msglog.go) and carries the MsgLog and
// MsgSeq markers; version 3 records load unchanged and migrate on their next
// save.
const schemaVersion = 4

type OperationStatus string

const (
	StatusPending   OperationStatus = "pending"
	StatusRunning   OperationStatus = "running"
	StatusCompleted OperationStatus = "completed"
	StatusFailed    OperationStatus = "failed"
	StatusCanceled  OperationStatus = "canceled"
	StatusUnknown   OperationStatus = "unknown"
)

// IsTerminal reports whether the operation has reached an end state.
// The legacy "canceled_unknown" value older records may carry is
// terminal too; nothing writes it or "cancel_requested" anymore, and
// recovery still reads the latter as an interrupted operation.
func (s OperationStatus) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusCanceled, StatusUnknown, "canceled_unknown":
		return true
	}
	return false
}

// IsTerminal reports whether a run has reached an end state.
func (s RunStatus) IsTerminal() bool {
	switch s {
	case RunCompleted, RunFailed, RunCanceled, RunInterrupted:
		return true
	}
	return false
}

// TaskState is a background child's outcome vocabulary, stated once:
// producer (tool), durable record (here), transport (inbox) and
// renderer (telegram) used to each carry bare strings, with
// "interrupted" invented only in telegram.
type TaskState string

const (
	TaskRunning     TaskState = "running"
	TaskCompleted   TaskState = "completed"
	TaskFailed      TaskState = "failed"
	TaskStopped     TaskState = "stopped"
	TaskInterrupted TaskState = "interrupted"
)

type RunStatus string

const (
	RunRunning     RunStatus = "running"
	RunCompleted   RunStatus = "completed"
	RunFailed      RunStatus = "failed"
	RunCanceled    RunStatus = "canceled"
	RunInterrupted RunStatus = "interrupted"
)

type Operation struct {
	ID     string          `json:"id"`
	Tool   string          `json:"tool"`
	Args   map[string]any  `json:"args,omitempty"`
	Status OperationStatus `json:"status"`
	Output string          `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
	// Images are image paths this operation produced, kept as paths so a session
	// file does not carry a copy of every screenshot it has seen.
	Images        []string       `json:"images,omitempty"`
	ThreadID      string         `json:"thread_id,omitempty"`
	RunID         string         `json:"run_id,omitempty"`
	ToolCallID    string         `json:"tool_call_id,omitempty"`
	SpecType      string         `json:"spec_type,omitempty"`
	SpecArgs      map[string]any `json:"spec_args,omitempty"`
	ResultPresent bool           `json:"result_present,omitempty"`
}

// TransitionTo moves the operation to next unless it is already
// terminal. A late duplicate result used to flip completed to failed
// because persistence overwrote terminal states unconditionally; the
// first terminal outcome is the record.
func (o *Operation) TransitionTo(next OperationStatus) bool {
	if o.Status.IsTerminal() {
		return false
	}
	o.Status = next
	return true
}

type Message struct {
	Role              llm.Role `json:"role"`
	Content           string   `json:"content,omitempty"`
	ToolCallID        string   `json:"tool_call_id,omitempty"`
	ToolName          string   `json:"tool_name,omitempty"`
	ToolResult        string   `json:"tool_result,omitempty"`
	ToolResultPresent bool     `json:"tool_result_present,omitempty"`
	// ToolImages are image paths a read produced, kept as paths so a session file
	// does not carry a copy of every screenshot it has ever seen.
	ToolImages       []string        `json:"tool_images,omitempty"`
	ResultStatus     OperationStatus `json:"result_status,omitempty"`
	ToolCall         *ToolCallRef    `json:"tool_call,omitempty"`
	ToolCalls        []ToolCallRef   `json:"tool_calls,omitempty"`
	Reasoning        string          `json:"reasoning,omitempty"`
	ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
	// ReasoningNormalized marks the details as already coalesced, so saves and
	// request builds skip the JSON round-trip over them. A session recorded
	// before the flag loads with it unset and normalizes once on its next save.
	ReasoningNormalized bool            `json:"reasoning_normalized,omitempty"`
	Usage               llm.UsageInfo   `json:"usage,omitempty"`
	Compaction          *CompactionInfo `json:"compaction,omitempty"`
	// At is the wall-clock instant the message was written to the store,
	// stamped in saveUnlocked: one instant per save, the same way attempts
	// and events carry created_at/updated_at. A pointer because omitempty
	// never omits a value time.Time, so an unstamped legacy message would
	// marshal a zero-epoch key into every line of a transcript that has not
	// been written since the upgrade. Nil means predates the field: the
	// message stamps once on its first post-upgrade save and a transcript
	// whose head shares one stamp is that backfill, not a burst of activity.
	At *time.Time `json:"at,omitempty"`
}

// UnmarshalJSON accepts the legacy "summary" key beside "memory": records
// stored before the rename (and any blob the migration pass has not reached
// yet) still load. Writes always carry the new key, so stored records
// converge on it the next time the session saves.
func (c *CompactionInfo) UnmarshalJSON(data []byte) error {
	type plain CompactionInfo
	var raw struct {
		plain
		LegacySummary string `json:"summary"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = CompactionInfo(raw.plain)
	if c.Memory == "" {
		c.Memory = raw.LegacySummary
	}
	return nil
}

type CompactionInfo struct {
	Memory string `json:"memory"`
	Recent string `json:"recent,omitempty"`
	Seq    int    `json:"seq"`
	// Tier and Generation drive tier distillation: new folds land at tier 1
	// young, survivors promote to old, and old blocks of one tier merge into
	// the next. Zero values read as tier 1 young, so checkpoints written
	// before tiers existed need no migration.
	Tier       int    `json:"tier,omitempty"`
	Generation string `json:"generation,omitempty"`
	Survived   int    `json:"survived,omitempty"`
	// Delivered is the delivered set as the last fold judged it: one entry
	// content-hash id per line.
	//
	// Vestigial. It existed so a fold could record what the model had been told
	// about, and the memory feature it served is retired. The compaction carry
	// chain still threads it (carry at compaction.go, and CheckpointDelivered
	// reads it back), but the Carry hook that would have populated it from the
	// memory side has no non-test caller, so carry is a pass-through and
	// nothing in the product reads the set for any purpose.
	//
	// Kept rather than deleted because removing it means changing the fold carry
	// chain, which is compaction behaviour and out of scope for the memory
	// retirement. It is a removal candidate on its own terms.
	//
	// omitempty so a checkpoint with nothing to say writes the bytes it always
	// wrote and a session stored before this field loads unchanged: an absent
	// key is an empty set, schemaVersion stays 3, loadUnlocked needs no default
	// and Recover needs no branch.
	Delivered []string `json:"delivered,omitempty"`
}

type ToolCallRef struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Args             string `json:"arguments"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

func (m Message) AllToolCalls() []ToolCallRef {
	if len(m.ToolCalls) > 0 {
		return m.ToolCalls
	}
	if m.ToolCall != nil {
		return []ToolCallRef{*m.ToolCall}
	}
	return nil
}

// CheckpointDelivered is every delivered id the standing checkpoints carry, in
// first-seen order with blanks and repeats dropped.
//
// It is the union across checkpoints rather than the newest set because a fold
// keeps every earlier checkpoint standing, and the newest one is not always the
// one holding an id: a checkpoint written before this field existed carries
// none, and a later fold can decline to carry. Taking the union is what makes
// the result monotone, which is the direction that loses nothing silently.
func (s *Session) CheckpointDelivered() []string {
	if s == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, message := range s.Messages {
		if message.Compaction == nil {
			continue
		}
		for _, id := range message.Compaction.Delivered {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

type Run struct {
	ID             string             `json:"id"`
	User           string             `json:"user,omitempty"`
	Status         RunStatus          `json:"status"`
	Step           int                `json:"step"`
	Requests       int                `json:"requests"`
	Usage          llm.UsageInfo      `json:"usage,omitempty"`
	Cost           llm.CostInfo       `json:"cost"`
	InputBreakdown llm.TokenBreakdown `json:"input_breakdown,omitempty"`
	// Requests records the per-request split, not just the run total. The total
	// says a run cost 197,084 tokens of tool output; this says which request made
	// it jump, which is the difference between an opportunity that can be acted on
	// and one that can only be sized.
	//
	// The counts are the local estimate, computed from the messages actually sent,
	// so they are available before the provider answers and are trustworthy even
	// when its own reporting is a running total. A run that never reaches a
	// request keeps an empty list rather than a zero entry.
	RequestBreakdown []llm.RequestTokenBreakdown `json:"request_breakdown,omitempty"`
	// UsageTrust records whether the provider's token counts describe these
	// requests. Some endpoints report a running total instead, which makes both
	// the cache ratio and the cost fiction, so cost is left unpriced when it does
	// not.
	UsageTrust   llm.UsageTrust `json:"usage_trust,omitempty"`
	PricingModel string         `json:"pricing_model,omitempty"`
	// ProviderHost is the endpoint the run was billed by, so cache behaviour can
	// be attributed to a route rather than only to a model name.
	ProviderHost  string `json:"provider_host,omitempty"`
	PricingStatus string `json:"pricing_status,omitempty"`
	// PricingFetchedAt and the model envelope belong to the run rather than the
	// session: they are set when the run is made, and two runs of one session
	// can disagree about the model they used.
	PricingFetchedAt   time.Time `json:"pricing_fetched_at,omitempty"`
	ModelContextWindow int       `json:"model_context_window,omitempty"`
	ModelMaxTokens     int       `json:"model_max_tokens,omitempty"`
	ReasoningOptions   []string  `json:"reasoning_options,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Error     string    `json:"error,omitempty"`
}

// ToolDeclaration is one tool definition as it stood when its window opened:
// name, description and JSON schema, kept verbatim so a tool that leaves the
// registry can still be declared until the next fold.
type ToolDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolWindow freezes the tool declarations for one prefix epoch.
//
// Within an epoch the prompt is append-only, so the tools array must be
// byte-identical on every request or the provider's cached prefix dies. The
// registry can still change mid-window (a tool gated by a secret, a plugin
// coming or going); the snapshot is what the request declares, and the
// deviation reaches the model as one appended notice instead.
type ToolWindow struct {
	Epoch int `json:"epoch"`
	// Generation is the Dev Mode flip counter the window froze under. A
	// later flip bumps the counter and the next run rebuilds the window
	// once; without a flip the frozen declarations stand.
	Generation   int               `json:"generation,omitempty"`
	Declarations []ToolDeclaration `json:"declarations,omitempty"`
	// Notice is the digest of the deviation the model was last told about, so
	// one deviation is announced once rather than every turn.
	Notice string `json:"notice,omitempty"`
}

type Session struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	// Kind records what a session is when it is not a main chat: the task
	// tool's child sessions carry their "explore"/"general" kind here, so a
	// restarted process can resume a child it no longer holds in memory.
	Kind             string           `json:"kind,omitempty"`
	TitleSource      string           `json:"title_source,omitempty"`
	TitleGeneratedAt time.Time        `json:"title_generated_at,omitempty"`
	TitleAttempts    int              `json:"title_attempts,omitempty"`
	TitleLastAttempt time.Time        `json:"title_last_attempt,omitempty"`
	Messages         []Message        `json:"messages"`
	Operations       []Operation      `json:"operations"`
	Runs             []Run            `json:"runs,omitempty"`
	RunEvents        []RunEvent       `json:"run_events,omitempty"`
	Attempts         []Attempt        `json:"attempts,omitempty"`
	ExternalActions  []ExternalAction `json:"external_actions,omitempty"`
	Version          int              `json:"version"`
	ParentID         string           `json:"parent_id,omitempty"`

	// Scope is the privacy scope the session belongs to, stamped by the
	// runner from the surface that owns the run: "owner" for the operator's
	// own surfaces (CLI, TUI, Mini App, Telegram DM) and
	// "telegram-group:<chat id>" for a Telegram group. The recent-sessions
	// block only ever excerpts sessions whose scope matches the receiving
	// session exactly, so a group conversation can never surface in a DM
	// or another group. Empty means unstamped (a record that predates the
	// field, or a tg-<nano> session whose chat is not recoverable from the
	// id); unstamped sessions are neither excerpted nor shown excerpts
	// until a run stamps them. omitempty so unstamped records write the
	// bytes they always wrote.
	Scope string `json:"scope,omitempty"`
	// WorkDir is the base name of the working directory the session last
	// ran in, for display in session digests. Base name only: the digest
	// is shown to the model, and a full path is noise there.
	WorkDir string `json:"work_dir,omitempty"`
	// RecentWatermark is when this session last received a
	// <recent-sessions> block (first message or idle-resume refresh).
	// The idle refresh fires only when other in-scope sessions changed
	// after it. Pointer because omitempty never omits a zero time.Time.
	RecentWatermark *time.Time `json:"recent_watermark,omitempty"`

	// UserFirstName and UserUsername are the Telegram sender profile captured
	// from message updates and rendered into the stable prompt as a <user>
	// block. First name is untrusted free-form text and is sanitized at
	// render; omitempty so sessions without a captured profile write the
	// bytes they always wrote.
	UserFirstName string `json:"user_first_name,omitempty"`
	UserUsername  string `json:"user_username,omitempty"`
	// UserTimezone is the IANA zone reported by the Mini App, the only
	// surface where it exists: Telegram updates carry no timezone.
	UserTimezone string `json:"user_timezone,omitempty"`

	// TaskState is set on a subagent child once its outcome is delivered to
	// the parent: completed, stopped, failed or interrupted. A child with no
	// state is either still running or was lost with the process, which is
	// how restart recovery tells the two cases apart from disk alone.
	TaskState TaskState `json:"task_state,omitempty"`
	// TaskOwner is the boot-epoch stamp of the process instance that
	// spawned or resumed this child. Orphan recovery may only mark a
	// child interrupted when the stamp names another process and no
	// live entry exists here: proof of restart, not a guess at run
	// start. Empty is a pre-stamp record, treated as another process.
	TaskOwner string `json:"task_owner,omitempty"`

	// RecordedReads and RecordedWrites carry the file paths RecordedFiles
	// derived from operations that pruneRunHistory has since dropped, so the
	// "Relevant Files" grounding a fold appends stays cumulative over the
	// session instead of silently shrinking to the last opKeep operations.
	// omitempty so sessions without them write unchanged bytes.
	RecordedReads  []string `json:"recorded_reads,omitempty"`
	RecordedWrites []string `json:"recorded_writes,omitempty"`

	// Lifetime carries the totals pruneRunHistory has folded off the tail:
	// the runs, tool calls, tokens and spend the kept window no longer
	// shows. The board adds these to the kept window, so its headline
	// numbers stay lifetime totals instead of capping at runKeep/opKeep.
	// nil for records written before it existed; applyDefaults seeds it.
	// Errors stay window-only on purpose: they are a current-health signal.
	Lifetime *LifetimeStats `json:"lifetime,omitempty"`

	// PrefixRewrites counts how many times this session has rewritten the front
	// of the prompt: a fold, a tier merge, or a checkpoint-chain roll.
	//
	// It is the observable half of the cache contract. Everything inside an
	// epoch is append-only, so a request is the previous request with a suffix
	// and the provider reads the whole prefix warm; a rewrite is the one event
	// that breaks that, and it should be rare, deliberate and countable. A
	// number that climbs faster than the number of folds is a second writer
	// touching the front of the history, which is the bug this exists to make
	// visible.
	//
	// omitempty so a session that has never rewritten writes the bytes it always
	// wrote and loads unchanged with schemaVersion 3.
	PrefixRewrites int `json:"prefix_rewrites,omitempty"`

	// BondSnapshot pins the rendered bond.md block for one prefix epoch
	// and model tier. Background consolidation may rewrite bond.md at
	// any time; without pinning, that rewrite would land mid-session
	// in the stable prefix and invalidate the whole cached history.
	// The snapshot refreshes only when PrefixRewrites moves (a fold
	// already rewrites the front) or the tier changes.
	BondSnapshot      string `json:"bond_snapshot,omitempty"`
	BondSnapshotEpoch int    `json:"bond_snapshot_epoch,omitempty"`
	BondSnapshotTier  string `json:"bond_snapshot_tier,omitempty"`
	// EnvSnapshot pins the rendered <environment> block (machine
	// specs, effective cgroup limits, companions) for one prefix
	// epoch, the same contract as BondSnapshot: detection refreshes
	// only when PrefixRewrites moves or a new session starts, never
	// mid-epoch where a changed disk-free figure would invalidate
	// the cached prefix.
	EnvSnapshot      string `json:"env_snapshot,omitempty"`
	EnvSnapshotEpoch int    `json:"env_snapshot_epoch,omitempty"`
	// BondSnapshotAt is when the snapshot froze. Rule and correction
	// claims newer than it ride the hot-delta tail overlay instead of
	// busting the cached prefix; the next snapshot refresh reconciles
	// them into the core and clears HotDeltaShown.
	BondSnapshotAt *time.Time `json:"bond_snapshot_at,omitempty"`
	// HotDeltaShown lists claim ids already injected via the overlay
	// in this epoch, so a correction is paid for once, in the message
	// that first carried it, and replays from history after that.
	HotDeltaShown []string `json:"hot_delta_shown,omitempty"`

	// HarvestWatermark is how many leading messages a memory harvest
	// (a compaction fold or an idle/session-close micro-harvest) has
	// already covered. Messages at or after it are the dirty window
	// the next micro-harvest gate counts. It is a message count, not
	// a time, because the gate counts turns and a fold rewrites the
	// transcript under any clock. A fold re-anchors it past the new
	// checkpoint; zero on a record that predates the field means the
	// gate starts after the latest checkpoint instead. omitempty so
	// a session that has never harvested writes unchanged bytes.
	HarvestWatermark int `json:"harvest_watermark,omitempty"`
	// HarvestRetryAfter bounds micro-harvest retries after a failed
	// flush: the idle sweep leaves the session alone until it passes,
	// so a provider outage costs one attempt per window, not one per
	// sweep. Nil means no failure is being waited out.
	HarvestRetryAfter *time.Time `json:"harvest_retry_after,omitempty"`

	// ToolWindow is the frozen tool declaration set for the current prefix
	// epoch. Nil until the first run builds one; rebuilt automatically on the
	// first turn after a fold, because a fold bumps PrefixRewrites.
	ToolWindow *ToolWindow `json:"tool_window,omitempty"`

	// OperatorHostsCache memoizes the hosts the operator named, which the
	// coordinator derives from the user turns. OperatorHostsUserCount is the
	// number of user messages it was computed over; a different count (a
	// steer, a fold) recomputes. Never persisted: the derivation is cheap and
	// the cache is the caller's working state, not the record's.
	OperatorHostsCache     string `json:"-"`
	OperatorHostsUserCount int    `json:"-"`

	// PrefixSignature is the shape of the last request this session sent: one
	// entry per message, its kind and its length. It exists so the first request
	// of the next run can be compared against the last request of the previous
	// one.
	//
	// The comparison cannot live in the client, because a client is built per
	// run and its in-memory prefix state dies with it. It cannot live in a
	// process global either, because a subagent session interleaving with the
	// main one corrupts it: the audit then reports a divergence at item1 for a
	// conversation whose prefix never moved. Per session is the only scope where
	// the thing being compared is actually the same conversation.
	PrefixSignature string `json:"prefix_signature,omitempty"`
	// PrefixSignatureEpoch is PrefixRewrites as of the moment PrefixSignature
	// was written. A divergence is only a regression when the epoch matches: a
	// fold or a chain roll is supposed to change the front of the history, and
	// warning about it would bury the warning that matters.
	PrefixSignatureEpoch int `json:"prefix_signature_epoch,omitempty"`

	// MsgLog marks the record's transcript as living in the message log
	// (msglog.go): the record itself carries no messages, and each one sits
	// under its own key, sess-msg\x00<id>\x00<seq>, so a save appends the
	// turn instead of rewriting the whole transcript. A record without the
	// marker still carries its messages the old way, and migrates on its next
	// save. The marker is also the rollback line: a binary that predates it
	// loads such a record as a session with no messages, because the field
	// means nothing to it.
	MsgLog bool `json:"msg_log,omitempty"`
	// MsgSeq counts the message records the log holds for this session: the
	// sequence of the last record plus one. Saves keep it in step with the
	// log inside one transaction, so a load can trust it as the expected
	// record count.
	MsgSeq int `json:"msg_seq,omitempty"`
}

func (s *Session) DisplayTitle() string {
	if title := strings.TrimSpace(s.Title); title != "" {
		if cleaned := strings.TrimSpace(textutil.StripInjectedBlocks(title)); cleaned != "" {
			return truncateTitle(cleaned)
		}
	}
	for _, message := range s.Messages {
		if message.Role != llm.RoleUser {
			continue
		}
		text := strings.TrimSpace(textutil.StripInjectedBlocks(redact.SecretsInText(message.Content)))
		if text == "" || strings.HasPrefix(text, "[goal continuation]") {
			continue
		}
		return truncateTitle(text)
	}
	return "Untitled session"
}

func truncateTitle(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	return textutil.TruncateRunes(value, 56, "...")
}

// LifetimeStats is a session's cumulative work past the kept run and
// operation window. pruneRunHistory folds each entry it drops in, so the
// numbers only ever grow; the board adds them to the kept window for the
// lifetime view.
type LifetimeStats struct {
	Runs             int64            `json:"runs,omitempty"`
	ToolCalls        int64            `json:"tool_calls,omitempty"`
	InputTokens      int64            `json:"input_tokens,omitempty"`
	OutputTokens     int64            `json:"output_tokens,omitempty"`
	CacheReadTokens  int64            `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64            `json:"cache_write_tokens,omitempty"`
	SpendUSD         float64          `json:"spend_usd,omitempty"`
	Models           map[string]int64 `json:"models,omitempty"`
}

// EnsureLifetime gives the session a lifetime block, so folds can write
// into it without every caller nil-checking first.
func (s *Session) EnsureLifetime() {
	if s.Lifetime == nil {
		s.Lifetime = &LifetimeStats{}
	}
	if s.Lifetime.Models == nil {
		s.Lifetime.Models = map[string]int64{}
	}
}

// foldRun accumulates one run into a lifetime block, in the same unit the
// activity board sums its window from: usage tokens, known-cost spend only,
// and total tokens per priced model.
func foldRun(lt *LifetimeStats, run *Run) {
	lt.InputTokens += int64(run.Usage.InputTokens)
	lt.OutputTokens += int64(run.Usage.OutputTokens)
	lt.CacheReadTokens += int64(run.Usage.CachedInputTokens)
	lt.CacheWriteTokens += int64(run.Usage.CacheWriteTokens)
	if run.Cost.Known {
		lt.SpendUSD += run.Cost.TotalUSD
	}
	if model := strings.TrimSpace(run.PricingModel); model != "" {
		if lt.Models == nil {
			lt.Models = map[string]int64{}
		}
		lt.Models[model] += int64(run.Usage.InputTokens + run.Usage.OutputTokens +
			run.Usage.CachedInputTokens + run.Usage.CacheWriteTokens)
	}
}

// FoldRuns folds runs the kept window no longer holds into Lifetime.
func (s *Session) FoldRuns(runs []Run) {
	if len(runs) == 0 {
		return
	}
	s.EnsureLifetime()
	s.Lifetime.Runs += int64(len(runs))
	for i := range runs {
		foldRun(s.Lifetime, &runs[i])
	}
}

// FoldOps folds tool operations the kept window no longer holds into
// Lifetime's tool-call count.
func (s *Session) FoldOps(ops []Operation) {
	if len(ops) == 0 {
		return
	}
	s.EnsureLifetime()
	s.Lifetime.ToolCalls += int64(len(ops))
}

// FinalTotals returns everything the record still accounts for: the folded
// lifetime plus the kept window. The delete path folds this into the
// deleted-stats tally before erasing the session, so a deleted session's
// stats stay on the books while its context goes.
func (s *Session) FinalTotals() LifetimeStats {
	var out LifetimeStats
	if s.Lifetime != nil {
		out = *s.Lifetime
	}
	if out.Models == nil {
		out.Models = map[string]int64{}
	}
	out.Runs += int64(len(s.Runs))
	out.ToolCalls += int64(len(s.Operations))
	for i := range s.Runs {
		foldRun(&out, &s.Runs[i])
	}
	return out
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lock(); err != nil {
		return err
	}
	defer s.unlock()
	if err := s.st.Delete(id); err != nil {
		return err
	}
	for _, suffix := range []string{".memory.json", ".compacted.json", ".todos.json", ".goal.json"} {
		if err := os.Remove(filepath.Join(s.dir, id+suffix)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("delete session %s sidecar %s: %w", id, suffix, err)
		}
	}
	return nil
}

func (s *Session) Clear() error {
	s.Messages = []Message{}
	s.Operations = []Operation{}
	s.Runs = []Run{}
	s.ExternalActions = []ExternalAction{}
	// The rewrite counter goes with the transcript: an empty session has rewritten
	// nothing.
	s.PrefixRewrites = 0
	s.PrefixSignature = ""
	s.PrefixSignatureEpoch = 0
	// The harvest watermark counts messages in the transcript being
	// cleared; keeping it would mark the next conversation harvested
	// before it happens.
	s.HarvestWatermark = 0
	s.HarvestRetryAfter = nil
	return nil
}

type Store struct {
	mu       sync.Mutex
	dir      string
	fileLock *flock.Lock
	// st is where session records live. Production stores carry records in
	// faze, the shared session database; the file layout survives as the
	// import source on first open and as the tests' backend.
	st storage
}

// migrateSnapshots moves the pre-unification .snapshots tree under
// .state/ on first open of the new layout. When the new location already
// holds snapshots the legacy tree is left untouched.
func migrateSnapshots(dir string) error {
	legacy := filepath.Join(dir, ".snapshots")
	now := filepath.Join(dir, ".state", "snapshots")
	if fi, err := os.Stat(now); err == nil && fi.IsDir() {
		return nil
	}
	if fi, err := os.Stat(legacy); err != nil || !fi.IsDir() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(now), 0o700); err != nil {
		return err
	}
	return os.Rename(legacy, now)
}

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := migrateSnapshots(dir); err != nil {
		return nil, err
	}
	// The process that holds the faze database uses it directly. The daemon
	// serves the socket but must never serve itself through it: a record
	// sent over the socket costs a marshal, a base64 encode and two decodes
	// to travel between goroutines of one process, and hundreds of those
	// round-trips per run are what ballooned the daemon's heap. A process
	// locked out of the database (another process holds the flock) falls
	// back to the daemon's socket when it answers.
	var st storage = newFazeStorage()
	if _, dberr := sessiondb.DB(); dberr != nil {
		if sock, serr := socketPath(); serr == nil {
			if ss, ok := dialSessionSocket(sock); ok {
				st = ss
			}
		}
	}
	// Only the process holding the faze database converts the cold legacy
	// records; a socket client reaches the daemon's already-migrated store.
	if fs, direct := st.(*fazeStorage); direct {
		// The format one level down runs first: records written before
		// the gzip switch are rewritten in place, so the record-format
		// passes below never see a legacy zstd frame (the read path
		// refuses one). Cheap to repeat.
		if n, rerr := fs.RecompressZstdRecords(); rerr != nil {
			logger.Get().Warn(fmt.Sprintf("sessionstore: zstd recompression pass failed: %v", rerr))
		} else if n > 0 {
			logger.Get().Info(fmt.Sprintf("sessionstore: recompressed %d legacy zstd record(s) as gzip", n))
		}
		// One pass at open converts the records that never re-save (cold
		// sessions) to the message-log form; records already in that form are
		// left alone, so this is cheap to repeat on every boot.
		if n, merr := fs.MigrateSessionLogs(); merr != nil {
			logger.Get().Warn(fmt.Sprintf("sessionstore: legacy record migration failed: %v", merr))
		} else if n > 0 {
			logger.Get().Info(fmt.Sprintf("sessionstore: migrated %d legacy session record(s) to the message log", n))
		}
		// The same shape, one namespace over: records still carrying the
		// legacy "summary" key converge on "memory" at open, so the old
		// spelling stops living on disk. Cheap to repeat; the decode side
		// accepts the old key regardless, so a failure here loses nothing.
		if n, kerr := fs.migrateMemoryKeys(); kerr != nil {
			logger.Get().Warn(fmt.Sprintf("sessionstore: memory-key migration failed: %v", kerr))
		} else if n > 0 {
			logger.Get().Info(fmt.Sprintf("sessionstore: migrated %d stored record(s) from the summary key to memory", n))
		}
	}
	return &Store{dir: dir, st: st}, nil
}

// Dir is where this store keeps its files, and the sidecars beside them: the
// compaction archive lives next to the session it came from, so a tool that
// reads the archive resolves it from here rather than being told a second
// path that can drift from this one.
func (s *Store) Dir() string {
	return s.dir
}

func (s *Store) AcquireRun(id string) (func(), error) {
	path, err := s.runLockPath(id)
	if err != nil {
		return nil, err
	}
	lock, err := flock.Acquire(path)
	if err != nil {
		return nil, err
	}
	return func() { _ = lock.Release() }, nil
}

// TryAcquireRun is AcquireRun without blocking: cascade delete uses it
// to refuse deleting a session whose run is in flight, since that run
// would recreate the record on its next save.
func (s *Store) TryAcquireRun(id string) (func(), error) {
	path, err := s.runLockPath(id)
	if err != nil {
		return nil, err
	}
	lock, err := flock.TryAcquire(path)
	if err != nil {
		return nil, err
	}
	return func() { _ = lock.Release() }, nil
}

func (s *Store) runLockPath(id string) (string, error) {
	hash := sha256.Sum256([]byte(id))
	stateDir := filepath.Join(s.dir, ".state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(stateDir, ".run-"+hex.EncodeToString(hash[:])+".lock"), nil
}

// Exists reports whether a session has ever been written.
//
// Load answers an unknown id with an empty session rather than an error, which
// is right for the caller about to start one and wrong for a handler routing on
// the id: there a mistyped conversation and a brand new one are the same
// response. This is the distinction Load deliberately does not make.
func (s *Store) Exists(id string) bool {
	return s.st.Exists(id)
}

// LastModified reports when a session was last written, without loading it.
//
// The idle sweeper uses it as last activity: every completed turn saves, so
// the file's mtime is the last time the conversation moved. No schema change,
// no migration: a timestamp field would need backfilling for every existing
// session, and the filesystem already records it.
func (s *Store) LastModified(id string) (time.Time, error) {
	return s.st.Modified(id)
}

func (s *Store) Load(id string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lock(); err != nil {
		return nil, err
	}
	defer s.unlock()
	return s.loadUnlocked(id)
}

// directStore is a backend that can hand back a decoded session and take
// one for saving without a JSON round-trip through []byte. Backends without
// it keep the byte path, which behaves identically and just pays the two
// extra encode/decode passes.
type directStore interface {
	loadSessionDirect(id string) (*Session, error)
	saveSessionDirect(sess *Session, memory []byte) error
}

// MigrateSessionLogs converts legacy whole-transcript records to the message
// log form. Backends without a message log have nothing to convert and
// report zero.
func (s *Store) MigrateSessionLogs() (int, error) {
	if m, ok := s.st.(interface{ MigrateSessionLogs() (int, error) }); ok {
		return m.MigrateSessionLogs()
	}
	return 0, nil
}

// applyDefaults fills the nil slices and stamps the schema version a fresh
// or legacy record arrives without.
func (s *Store) applyDefaults(sess *Session) {
	if sess.Version == 0 {
		sess.Version = schemaVersion
	}
	if sess.Messages == nil {
		sess.Messages = []Message{}
	}
	if sess.Operations == nil {
		sess.Operations = []Operation{}
	}
	if sess.Runs == nil {
		sess.Runs = []Run{}
	}
	if sess.RunEvents == nil {
		sess.RunEvents = []RunEvent{}
	}
	if sess.Attempts == nil {
		sess.Attempts = []Attempt{}
	}
	if sess.ExternalActions == nil {
		sess.ExternalActions = []ExternalAction{}
	}
	if sess.Lifetime == nil {
		sess.Lifetime = &LifetimeStats{}
	}
}

func (s *Store) loadUnlocked(id string) (*Session, error) {
	if ds, ok := s.st.(directStore); ok {
		sess, err := ds.loadSessionDirect(id)
		if errors.Is(err, os.ErrNotExist) {
			return &Session{ID: id, Version: schemaVersion}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("load session %s: %w", id, err)
		}
		s.applyDefaults(sess)
		return sess, nil
	}
	b, err := s.st.Load(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Session{ID: id, Version: schemaVersion}, nil
		}
		return nil, fmt.Errorf("load session %s: %w", id, err)
	}
	var sess Session
	if err := json.Unmarshal(b, &sess); err != nil {
		return nil, fmt.Errorf("decode session %s: %w", id, err)
	}
	s.applyDefaults(&sess)
	return &sess, nil
}

func (s *Store) Save(sess *Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lock(); err != nil {
		return err
	}
	defer s.unlock()
	return s.saveUnlocked(sess)
}

func (s *Store) saveUnlocked(sess *Session) error {
	if sess.Version == 0 {
		sess.Version = schemaVersion
	}
	redactForPersistence(sess)
	// Reasoning is stored one block per turn, not one per streamed chunk. A turn
	// that streamed a thousand chunks used to persist a thousand entries, each
	// repeating type/format/index, and the trim that measures stored bytes cut a
	// real conversation because of them. Normalizing on write repairs sessions
	// recorded before the merge learned to coalesce, at no cost to the text.
	for i := range sess.Messages {
		if len(sess.Messages[i].ReasoningDetails) == 0 {
			continue
		}
		if sess.Messages[i].ReasoningNormalized {
			continue
		}
		sess.Messages[i].ReasoningDetails = llm.NormalizeReasoningDetails(sess.Messages[i].ReasoningDetails)
		sess.Messages[i].ReasoningNormalized = len(sess.Messages[i].ReasoningDetails) > 0
	}
	// Stamp the write instant. Call sites append messages and save right
	// behind the append, so the save time is the write time to within the
	// save's own latency, and stamping here keeps the runner and both
	// bridges free of per-call-site churn. A zero At stamps once on the
	// first save that sees it and never moves after that.
	stamp := time.Now()
	for i := range sess.Messages {
		if sess.Messages[i].At == nil {
			at := stamp
			sess.Messages[i].At = &at
		}
	}
	if ds, ok := s.st.(directStore); ok {
		var memory []byte
		if _, ok := s.st.(memoryWriter); ok {
			memory = sessionMetaOf(sess)
		}
		return ds.saveSessionDirect(sess, memory)
	}
	b, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("encode session %s: %w", sess.ID, err)
	}
	if sw, ok := s.st.(memoryWriter); ok {
		if memory := sessionMetaOf(sess); memory != nil {
			return sw.SaveWithMemory(sess.ID, b, memory)
		}
	}
	return s.st.Save(sess.ID, b)
}

// redactForPersistence scrubs credential-shaped and registered secret
// values out of everything the record retains: message text, tool-call
// arguments, operation args and spec args (the translated command, file
// content and request body ride there), tool summaries inside those
// args, outputs, errors, compaction memories, attempt summaries and
// external-action results. Execution already ran on the raw values;
// the stored copy is history, and history must not become the place a
// credential outlives its store. Structured args are copied, never
// mutated in place, because the live spec shares the map. The secret
// and env_var reference keys keep their values: they name a stored
// secret, they are not one.
func redactForPersistence(sess *Session) {
	if sess == nil {
		return
	}
	sess.Title = redact.SecretsInText(sess.Title)
	for i := range sess.Messages {
		m := &sess.Messages[i]
		m.Content = redact.SecretsInText(m.Content)
		m.ToolResult = redact.SecretsInText(m.ToolResult)
		m.Reasoning = redact.SecretsInText(m.Reasoning)
		if m.ToolCall != nil {
			m.ToolCall.Args = redactArgsJSON(m.ToolCall.Args)
		}
		for j := range m.ToolCalls {
			m.ToolCalls[j].Args = redactArgsJSON(m.ToolCalls[j].Args)
		}
		if m.Compaction != nil {
			m.Compaction.Memory = redact.SecretsInText(m.Compaction.Memory)
			m.Compaction.Recent = redact.SecretsInText(m.Compaction.Recent)
		}
	}
	for i := range sess.Operations {
		op := &sess.Operations[i]
		op.Args = redactArgsMap(op.Args)
		op.SpecArgs = redactArgsMap(op.SpecArgs)
		op.Output = redact.SecretsInText(op.Output)
		op.Error = redact.SecretsInText(op.Error)
	}
	for i := range sess.Runs {
		sess.Runs[i].User = redact.SecretsInText(sess.Runs[i].User)
		sess.Runs[i].Error = redact.SecretsInText(sess.Runs[i].Error)
	}
	for i := range sess.RunEvents {
		sess.RunEvents[i].Error = redact.SecretsInText(sess.RunEvents[i].Error)
	}
	for i := range sess.Attempts {
		sess.Attempts[i].Summary = redact.SecretsInText(sess.Attempts[i].Summary)
		for j := range sess.Attempts[i].Evidence {
			sess.Attempts[i].Evidence[j].URI = redact.SecretsInText(sess.Attempts[i].Evidence[j].URI)
		}
	}
	for i := range sess.ExternalActions {
		sess.ExternalActions[i].Result = redactArgsMap(sess.ExternalActions[i].Result)
		sess.ExternalActions[i].Error = redact.SecretsInText(sess.ExternalActions[i].Error)
	}
}

func redactArgsMap(args map[string]any) map[string]any {
	if args == nil {
		return nil
	}
	refs := map[string]any{}
	scrubbed := make(map[string]any, len(args))
	for k, v := range args {
		if k == "secret" || k == "env_var" {
			refs[k] = v
			continue
		}
		scrubbed[k] = v
	}
	out, _ := redact.Secrets(scrubbed).(map[string]any)
	if out == nil {
		out = scrubbed
	}
	for k, v := range refs {
		out[k] = v
	}
	return out
}

func redactArgsJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return redact.SecretsInText(raw)
	}
	encoded, err := json.Marshal(redactArgsMap(args))
	if err != nil {
		return redact.SecretsInText(raw)
	}
	return string(encoded)
}

// Memories reads the memory index: every session's id, write time, and the
// memory recorded at its last save. A record that predates the index carries
// no memory. A backend without an index returns an error, and the caller
// falls back to loading sessions.
func (s *Store) Memories() ([]SessionMetaRecord, error) {
	lister, ok := s.st.(memoryLister)
	if !ok {
		return nil, fmt.Errorf("session store: no memory index")
	}
	raws, err := lister.ListMemories()
	if err != nil {
		return nil, err
	}
	out := make([]SessionMetaRecord, 0, len(raws))
	for id, raw := range raws {
		rec := SessionMetaRecord{ID: id}
		if len(raw) == 8 {
			rec.UpdatedAt = time.Unix(0, int64(binary.BigEndian.Uint64(raw)))
		} else {
			var meta SessionMeta
			if json.Unmarshal(raw, &meta) == nil && meta.MtimeNS != 0 {
				rec.UpdatedAt = time.Unix(0, meta.MtimeNS)
				rec.Meta = &meta
			}
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *Store) lock() error {
	stateDir := filepath.Join(s.dir, ".state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("lock session store: %w", err)
	}
	lockPath := filepath.Join(stateDir, ".lock")
	lock, err := flock.Acquire(lockPath)
	if err != nil {
		return fmt.Errorf("lock session store: %w", err)
	}
	s.fileLock = lock
	return nil
}

func (s *Store) unlock() {
	if s.fileLock != nil {
		if rerr := s.fileLock.Release(); rerr != nil {
			logger.Get().Warn("sessionstore: release file lock: " + rerr.Error())
		}
		s.fileLock = nil
	}
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	return atomicfile.Write(path, data, mode)
}

func (s *Store) Update(id string, update func(*Session) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.lock(); err != nil {
		return err
	}
	defer s.unlock()
	sess, err := s.loadUnlocked(id)
	if err != nil {
		return err
	}
	if err := update(sess); err != nil {
		return err
	}
	return s.saveUnlocked(sess)
}

func Recover(sess *Session) bool {
	changed := false
	if sess.Messages == nil {
		sess.Messages = []Message{}
	}
	if sess.Operations == nil {
		sess.Operations = []Operation{}
	}
	if sess.Runs == nil {
		sess.Runs = []Run{}
	}
	if sess.RunEvents == nil {
		sess.RunEvents = []RunEvent{}
	}
	if sess.ExternalActions == nil {
		sess.ExternalActions = []ExternalAction{}
	}

	operations := make(map[string]*Operation, len(sess.Operations))
	for i := range sess.Operations {
		op := &sess.Operations[i]
		key := op.ToolCallID
		if key == "" {
			key = op.ID
		}
		if key != "" {
			operations[key] = op
		}
		if op.Status == StatusPending || op.Status == StatusRunning || op.Status == "cancel_requested" {
			op.Status = StatusUnknown
			op.Error = "operation outcome is unknown after restart"
			changed = true
		}
		if op.Status.IsTerminal() && !op.ResultPresent {
			op.ResultPresent = true
			changed = true
		}
	}
	for i := range sess.Runs {
		if sess.Runs[i].Status == RunRunning {
			sess.Runs[i].Status = RunInterrupted
			sess.Runs[i].Error = "run interrupted before completion"
			changed = true
			if event, ok := sess.CurrentRunEvent(sess.Runs[i].ID); !ok || event.Status != RunInterrupted {
				sess.AppendRunEvent(RunEvent{Type: RunEventInterrupted, RunID: sess.Runs[i].ID, Status: RunInterrupted, CreatedAt: time.Now(), Error: sess.Runs[i].Error})
			}
		}
	}

	results := make(map[string]bool)
	for _, message := range sess.Messages {
		if message.Role == llm.RoleTool && message.ToolCallID != "" {
			if message.ToolResultPresent || message.ToolResult != "" {
				results[message.ToolCallID] = true
			}
		}
	}
	recovered := make([]Message, 0, len(sess.Messages))
	for _, message := range sess.Messages {
		if message.Role == llm.RoleTool && message.ToolCallID != "" && !message.ToolResultPresent && message.ToolResult != "" {
			message.ToolResultPresent = true
			changed = true
		}
		recovered = append(recovered, message)
		for _, call := range message.AllToolCalls() {
			if results[call.ID] {
				continue
			}
			result := "Error: operation outcome is unknown after restart"
			status := StatusUnknown
			if op := operations[call.ID]; op != nil {
				if op.Output != "" || op.ResultPresent || op.Status == StatusCompleted || op.Status == StatusFailed || op.Status == StatusCanceled {
					if op.Output != "" {
						result = op.Output
					} else if op.Error != "" {
						result = "Error: " + op.Error
					}
					status = op.Status
				}
			}
			recovered = append(recovered, Message{
				Role:              llm.RoleTool,
				ToolCallID:        call.ID,
				ToolName:          call.Name,
				ToolResult:        result,
				ToolResultPresent: true,
				ResultStatus:      status,
			})
			results[call.ID] = true
			changed = true
		}
	}
	sess.Messages = recovered
	return changed
}

func (s *Store) List() ([]string, error) {
	return s.st.List()
}

// IsSubagentID reports whether id has the child-session shape the
// subagent factory mints (<parent>-sub-<kind>-<counter>-<stamp>), the
// single mint site being internal/subagent. The stamp is the factory's
// per-process base36 UnixNano suffix, so a counter restarted with the
// process cannot reuse a previous child's id. Ids minted before the
// stamp existed carry no suffix and still count. Forks keep the -fork-
// shape and stay top-level: they are copies a user picks from the same
// lists.
func IsSubagentID(id string) bool {
	i := strings.LastIndex(id, "-sub-")
	if i < 0 {
		return false
	}
	kind, rest, ok := strings.Cut(id[i+len("-sub-"):], "-")
	if !ok {
		return false
	}
	switch kind {
	case "explore", "general", "review":
	default:
		return false
	}
	counter, stamp, hasStamp := strings.Cut(rest, "-")
	if counter == "" {
		return false
	}
	for _, r := range counter {
		if r < '0' || r > '9' {
			return false
		}
	}
	if !hasStamp {
		return true
	}
	// strconv.FormatInt(n, 36) emits lowercase digits and letters only,
	// and the stamp is the last segment: anything else is not a minted id.
	if stamp == "" {
		return false
	}
	for _, r := range stamp {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') {
			return false
		}
	}
	return true
}

// IsSubagent reports whether the session is a subagent child rather
// than a top-level session a user picks, counts, or matches against.
func (sess *Session) IsSubagent() bool {
	return sess.Kind != "" || IsSubagentID(sess.ID)
}

// ListTopLevel returns only top-level sessions. Subagent children stay
// loadable by id (the factory resumes them directly) but are not
// separate sessions for lists, counts, or memory matching.
func (s *Store) ListTopLevel() ([]string, error) {
	ids, err := s.List()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !IsSubagentID(id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// Fork creates a new session copying the parent's messages up to and including
// the message at the given index. Operations are not copied.
func (s *Store) Fork(parentID string, messageIndex int) (*Session, error) {
	parent, err := s.Load(parentID)
	if err != nil {
		return nil, err
	}
	if messageIndex >= len(parent.Messages) {
		return nil, fmt.Errorf("message index %d out of range (len=%d)", messageIndex, len(parent.Messages))
	}
	childID := parentID + "-fork-" + fmt.Sprintf("%d", len(parent.Messages))
	child := &Session{
		ID:              childID,
		ParentID:        parentID,
		Version:         schemaVersion,
		Messages:        make([]Message, messageIndex+1),
		Operations:      []Operation{},
		ExternalActions: []ExternalAction{},
	}
	copy(child.Messages, parent.Messages[:messageIndex+1])
	if err := s.Save(child); err != nil {
		return nil, err
	}
	return child, nil
}
