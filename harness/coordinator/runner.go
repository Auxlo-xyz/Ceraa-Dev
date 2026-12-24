package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"ceraa/harness/cachewarm"
	"ceraa/harness/compaction"
	"ceraa/harness/contextbuilder"
	"ceraa/harness/evaluation"
	"ceraa/harness/goal"
	"ceraa/harness/inbox"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/operator"
	"ceraa/harness/permission"
	"ceraa/harness/question"
	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/contextpack"
	"ceraa/internal/sessiontombstone"

	"ceraa/harness/tool"
	"ceraa/internal/agentnote"
	"ceraa/internal/auditlog"
	"ceraa/internal/envs"
	"ceraa/internal/envspec"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
	"ceraa/internal/proactivity"
)

type RunnerConfig struct {
	SessionID string
	// ChatID is the transport-native address of the chat the run belongs to: a
	// Telegram chat id, or a WhatsApp JID. It is carried for tools whose
	// destination is that chat, such as send_media, and is bound here rather
	// than accepted as a tool argument, so a model can name a file and
	// nothing else.
	ChatID string
	// Scope is the privacy scope of this run for the recent-sessions
	// block: "owner" for the operator's own surfaces, or
	// "telegram-group:<chat id>" for a group. ChatID, when set, wins
	// over Scope, so a group run can never inherit an owner default.
	// Empty leaves resolution to the session stamp and id shape; an
	// unresolvable scope gets no block and is never excerpted.
	Scope string
	// ActorID, ActorRole and ActorSource name who asked for the run, for
	// the audit log: a Telegram user id with role owner or member, or
	// "local"/owner for the operator's own terminal. Empty reads as an
	// unattributed local run rather than guessing an identity.
	ActorID      string
	ActorRole    string
	ActorSource  string
	SystemPrompt string
	// UserTimezone is the IANA zone of the person in the chat, when the front
	// end knows it. Telegram updates carry none; the Mini App reports it. It
	// rides the config rather than the session so a mid-run write cannot be
	// lost to the run's own session save.
	UserTimezone string
	// Reasoning selects the level every request asks for.
	Reasoning llm.ReasonLevel
	// ReasoningEfforts and ReasoningDefault are the model's declared thinking
	// vocabulary, resolved from the catalog when the provider was added. Empty
	// means unresolved, and the level is clamped conservatively rather than
	// guessed at.
	ReasoningEfforts []string
	ReasoningDefault string
	StopWhenIdle     bool
	// PlanMode marks a run that is producing a plan rather than changing the
	// tree. It is a refusal condition for the goal continuation loop: a plan
	// touches no files by definition, so a continuation in plan mode can only
	// produce more plan text, which is the one shape guaranteed to spend turns
	// without ever converging. The front-end knows the mode and passes it here;
	// the runner does not infer it from the prompt text.
	PlanMode bool
	// ToolSummaries marks a user-facing run whose renderer shows a
	// model-written summary per tool call (Dev Mode off in Telegram).
	// Children leave it false: nobody renders their summaries, so they
	// neither pay the schema bytes nor the output tokens.
	ToolSummaries bool
	// ToolWindowGeneration is the Dev Mode flip counter from the front-end.
	// A frozen window stamped with an older generation rebuilds once on the
	// next run; equal generation keeps the frozen behaviour untouched.
	// Children leave it zero and never flip, so their windows stay frozen.
	ToolWindowGeneration int
	Model                llm.ProviderConfig
	ContextLimit         int
	MaxOutputTokens      int
	WorkDir              string
	ToolOutputDir        string
	MaxToolResultChars   int
	MaxConcurrentTools   int
	// MaxRequests is a soft ceiling on model requests for one run, graduated rather
	// than hard: past MaxRequests the run is told to wrap up, past YieldAt it is
	// driven to a single final answer so partial findings still come back, and only
	// past YieldAt+HardGrace is it abandoned.
	//
	// A hard cut would discard whatever the run had found, which is the worst
	// outcome available: the work is paid for and thrown away. Zero means no limit.
	MaxRequests int
	// YieldAt and HardGrace are read only when MaxRequests is set.
	YieldAt   int
	HardGrace int
	// BudgetNotice is delivered to the model when the soft ceiling is crossed.
	BudgetNotice        func(requests, soft int) string
	GoalDir             string
	NotesDir            string
	ModelCatalogURL     string
	ModelCatalogCache   string
	ModelCatalogRefresh time.Duration

	// InstructionRules compiles the project's instruction file into the rules
	// that tool-result delivery selects from. Nil disables instruction delivery
	// entirely, which is a configuration rather than a failure.
	//
	// It is a loader and not a snapshot because the file on disk has to stay the
	// source of truth rather than becoming a startup artefact: a caller wires
	// its instruction store's own refresh here and gets whatever the file says
	// at the start of the run, including an empty rule set on a project that
	// has not written one yet.
	//
	// It is a function rather than a value because nothing on the hot path is
	// allowed to read or parse a file. The runner builds one instructionSource
	// per run from this function, and that source calls it exactly once and
	// holds the result for the life of the run, so the per-step cost is a
	// snapshot read rather than an open, a read and a compile. A per-step reload
	// would be the exact defect this feature exists to remove, and it would
	// look like a working feature the whole time.
	//
	// Once per run, not once per session, is deliberate: a rule file edited
	// mid-run would otherwise put two revisions of the same project instruction
	// into one transcript with nothing marking which is current. The next run
	// picks the edit up, which is the same boundary the memory tail line uses
	// and for the same reason.
	InstructionRules func() instruction.Snapshot
	// InstructionStale reports whether the file InstructionRules compiled from
	// has changed since. A nil field keeps the once-per-run frozen snapshot;
	// a set one recompiles on the next read after an edit, so a rules file
	// touched mid-run is not invisible for the rest of the run.
	InstructionStale func() bool
	EvaluationStore  *evaluation.Store
	Inbox            *inbox.Inbox
	// WaitForBackgroundTasks holds a finishing run open until the
	// background children it spawned have delivered their reports.
	// Children always run in the background, on every surface; this only
	// decides how a report reaches a session with no idle wake. Telegram
	// leaves it off and its supervisor starts a fresh run on the report.
	// One-shot CLI and the terminal set it, because ending the turn or
	// the process would strand the report.
	WaitForBackgroundTasks bool
	OperationPool          *operation.LocalManager
	Compactor              *compaction.Compactor
	// CacheWarmer keeps this session's prompt cache alive after a run finishes.
	//
	// One warmer per daemon, handed to every runner that shares a session, and
	// nil for any caller that does not construct one - a CLI process that exits
	// after a turn has nothing left to keep warm.
	//
	// The runner arms it at the end of a successful run and disarms it at the
	// start of the next, so a keepalive can never land in front of a real turn
	// for the same session.
	CacheWarmer      *cachewarm.Warmer
	ResolveModel     func(context.Context) (llm.ProviderConfig, error)
	ForcedCompaction func() bool
	// OnFileMutated is called once per successfully completed file mutation, with
	// the path. It exists so a search index can be kept current at the point the
	// write actually succeeded, rather than by a timer or a watcher.
	//
	// At the tool boundary specifically because that is the only place the written
	// path is known to be on disk, and the only place where "the agent changed a
	// file" is an event rather than an inference.
	OnFileMutated      func(path string)
	AuthorizeTool      func(context.Context, string, string, map[string]any) (bool, error)
	NeedsAuthorization func(string, map[string]any) bool
	AdjustSpec         func(*operation.Spec)
	Callbacks          Callbacks
}

type Config = RunnerConfig

type Callbacks struct {
	OnContent   func(string)
	OnReasoning func(string)
	// OnStepReasoningOnly fires after a step that ended in a tool call, which is
	// how this runner defines a final answer: a step with no calls is the answer,
	// so a step with calls was still working. A provider that puts its reasoning on
	// the content channel leaves a consumer unable to tell that text from the
	// answer by looking at it, because the two interleave and the split lands
	// mid-word. It can be told.
	OnStepReasoningOnly func()
	// OnToolStart carries the model-written summary (sanitized, may be
	// empty) beside the raw args, so a renderer can headline the intent
	// without parsing it back out of a flattened line.
	OnToolStart       func(string, string, map[string]any, string)
	OnToolDone        func(string, string, operation.ResultEvent)
	OnCompactionStart func()
	// OnRetry fires before each provider retry wait, with the error, the attempt
	// number and the delay. A gateway backoff runs to about a minute and a silent
	// wait that long is indistinguishable from a hang.
	OnRetry func(error, int, time.Duration)
	// OnStreamRestart fires when a request is being resent because the connection
	// dropped mid-answer. The resend regenerates the answer from the beginning,
	// so a surface holding what the failed attempt streamed has to drop it or the
	// reader is shown the answer twice. Nothing is retracted on a terminal
	// surface: text already printed cannot be taken back, which is why a renderer
	// that buffers may leave this unwired and rely on OnRetry to explain the gap.
	OnStreamRestart  func()
	OnCompactionDone func(bool, error)
	// OnUsage carries the run's trust verdict beside the counts. The provider's
	// input figure can be a running total rather than this request, and a renderer
	// that is told only the number has no way to leave it out.
	OnUsage func(llm.UsageInfo, llm.UsageTrust)
	OnCost  func(llm.CostInfo, string)
	OnDone  func(string)
	OnError func(error)
	// OnRunStarted and OnRunFinished expose durable run identity to transport
	// owners without moving lifecycle ownership out of the coordinator.
	OnRunStarted  func(string)
	OnRunFinished func(string, sessionstore.RunStatus)
	// OnSteerPrompt fires when a prompt submitted into the live run has been
	// appended to the conversation at a tool boundary. The text is the full
	// prompt; surfaces render a summary line of their own shape.
	OnSteerPrompt func(string)
	// OnTaskResult fires when a background child's report has been appended to
	// the conversation. Surfaces render a summary line of their own shape.
	OnTaskResult func(id, kind string, state sessionstore.TaskState)
}

type Result struct {
	Final         string
	Usage         llm.UsageInfo
	Cost          llm.CostInfo
	PricingStatus string
}

type Runner struct {
	cfg        RunnerConfig
	store      *sessionstore.Store
	reg        *tool.Registry
	opMgr      *operation.LocalManager
	catalog    *llm.CatalogClient
	evaluation *evaluation.Store
	cb         Callbacks

	// memory scores each incoming user message against the compacted
	// summaries and builds the related-memory block above it. Pointer so
	// composite-literal constructions stay valid; nil is handled in Run.
	memory *memoryMatcher

	// identityOnce guards identity, which is resolved from the provider on first
	// use and then held for the life of the run.
	identityOnce sync.Once
	identity     string

	// codexOnce and codexNative hold the same resolution for the transport
	// shape, which decides whether stored reasoning reaches the provider at all.
	// Resolved alongside the identity and for the same reason: the answer comes
	// from the credential store, and asking once per run is the difference
	// between a flag and a store read on every step.
	codexOnce   sync.Once
	codexNative bool

	// contextLimit is the effective budget, recalibrated whenever the model
	// changes rather than fixed at construction. Guarded because a model switch
	// can arrive on a different goroutine from the run reading it.
	contextMu     sync.RWMutex
	contextLimit  int
	contextSource llm.ContextWindowSource
	contextLogged bool

	// envBlock renders the <environment> machine-specs block for the
	// stable prefix. Nil means envspec.Block on the real machine;
	// tests inject a fixed block so prefix assertions stay hermetic.
	envBlock func() string

	// instructions is the instruction delivery state for this run: the compiled
	// rules, the run's delivered set, and the scope matcher.
	//
	// Nil means no instruction source was configured, and every read below
	// answers rather than panicking: instruction delivery is optional, and a run
	// must not fail over a feature it was not given.
	instructions *instructionSource

	// trimmedSeen remembers, per run, the trimmed tool results already sent, keyed
	// by a hash of the content. Scoped to the run because that is where the repeat
	// happens: a model that reads a long file, loses the tail to the cap, and
	// reads it again within the same task. Re-reading across runs is rarer, and
	// carrying the map between them would need persistence and invalidation for a
	// smaller win.
	trimmedMu    sync.Mutex
	trimmedSeen  map[string]struct{}
	trimmedOrder []string
	// trimmedEpoch is the sess.PrefixRewrites value the map was last read
	// against. A fold rewrites the front the hashes describe, so a mismatch
	// clears the map before the next collapse decision.
	trimmedEpoch int
	// promptMu guards promptTail, the run-scoped prompts that ride the next
	// request without entering the session: the budget yield, the corrective
	// tool-call retry, the final-content retry, and the goal continuation.
	// Persisted copies kept instructing every later turn long after the
	// condition that produced them had passed, and one continuation per step
	// piled a hundred user turns into a session's history.
	promptMu   sync.Mutex
	promptTail []llm.Item
	goalTail   []llm.Item
	// goalTailSent dedupes the active-goal block within a run: identical
	// goal state re-injected every step taught GPT models to narrate
	// "the goal is still active" back. Changed state rides immediately;
	// unchanged state re-rides every eighth refresh as a drift guard.
	goalTailSent  string
	goalTailSkips int
	// followTail is the open follow-through block, deduped on the same
	// terms as the goal block: changed state rides immediately,
	// unchanged state re-rides every eighth refresh.
	followTail      []llm.Item
	followTailSent  string
	followTailSkips int
	// stateTail is the deterministic work-state block (stateblock.go),
	// deduped on the same terms. stateSig/stateRendered cache the
	// render so git is consulted only when the operation log moves.
	stateTail      []llm.Item
	stateTailSent  string
	stateTailSkips int
	stateSig       string
	stateRendered  string
	// summaryRepairs bounds summary repair retries per run; a valid
	// summary resets it. After the cap the natural server-derived label
	// is the last resort, never a raw command or path.
	summaryRepairs int
	// batchScripts holds run_batch envelope specs by parent call id, so
	// aggregation knows every sub-call (including ones that failed
	// preparation) and any script return template.
	batchScripts map[string]batchScript

	// stepModel is the provider config resolved for the current step.
	// ResolveModel can read the credential store, and a step used to
	// resolve it again inside request assembly for the media check
	// and cache key, on top of the step's own resolution. The step
	// resolves once and assembly reads this; it is cleared when the
	// run finishes so a later side channel never keys on a stale
	// credential.
	stepModel *llm.ProviderConfig
	// fingerprinter carries the incremental prompt hash chain across
	// steps of a run, so fingerprinting an appended turn hashes the
	// new items instead of re-marshalling the whole history twice.
	fingerprinter *promptFingerprinter
	// usedCallIDs is the running set of tool call ids already in the
	// transcript, extended by the messages appended since the last
	// check instead of rebuilt over the whole history per step.
	// usedCallEpoch is the PrefixRewrites value it was built under; a
	// fold rewrites the transcript and forces a rebuild.
	usedCallIDs   map[string]struct{}
	usedCallCount int
	usedCallEpoch int
	usedCallSess  string
	// goalStore is the goal store for cfg.GoalDir, opened once
	// instead of per refresh (goal.New pays a MkdirAll each time).
	goalStore    *goal.Store
	goalStoreDir string
	// goalRender caches the rendered active-goal block by the goal's
	// version fields plus the minute bucket its pacing phrases round
	// to, so an unchanged goal is not re-rendered per step. The goal
	// itself is still loaded per step: a tool can rewrite it between
	// steps and the next request must see the new plan.
	goalRenderKey string
	goalRender    string
	// saveBatch coalesces session saves inside prepareTools, where a
	// batch of declined calls each persisted the whole session before
	// the batch's own save. Depth-counted; flush points are explicit
	// where durability matters (before any tool is dispatched).
	saveBatch   int
	savePending bool

	// taskSignals is pinged by the default background-delivery wiring
	// after each report is submitted to the inbox, so a waiting run can
	// tell a report in flight from no report at all.
	taskSignals chan struct{}
}

// Launcher is the coordinator-owned execution seam used by transports that
// already have a claimed request. Implementations must run through the
// coordinator so Runner.Run acquires the session lock; callers must not create
// another Runner for the same session.
type Launcher interface {
	Launch(context.Context, string) error
}

// Launch runs one user request through this coordinator. The returned result
// is intentionally hidden because scheduler completion is fenced by its own
// claimed attempt.
func (r *Runner) Launch(ctx context.Context, user string) error {
	_, err := r.Run(ctx, user)
	return err
}

// ContextLimit reports the effective context budget and where it came from.
func (r *Runner) ContextLimit() (int, llm.ContextWindowSource) {
	r.contextMu.RLock()
	defer r.contextMu.RUnlock()
	if r.contextLimit > 0 {
		return r.contextLimit, r.contextSource
	}
	// Before the first calibration, fall back to the configured value so a caller
	// that asks early gets a real number rather than zero.
	if r.cfg.ContextLimit > 0 {
		return r.cfg.ContextLimit, llm.ContextFromProfile
	}
	return llm.FallbackContextWindow, llm.ContextFromDefault
}

// effectiveContextLimit is the budget messages are assembled against.
func (r *Runner) effectiveContextLimit() int {
	limit, _ := r.ContextLimit()
	return limit
}

// tierBudgets sizes the deterministic context snapshot for the
// current model. Small models get capped bond, delta, and top
// matches; larger models get the fuller snapshot.
func (r *Runner) tierBudgets() config.TierBudgets {
	limit, _ := r.ContextLimit()
	return config.BudgetsForTier(config.TierForModel(r.cfg.Model.Model, limit))
}

// recalibrateContextLimit re-resolves the budget for the current model and pushes
// it into the compactor.
//
// This exists because the limit is a property of the model, not of the process.
// It used to be a constant baked in at construction, so switching to a model with
// a different window left the runner budgeting against the old one, and the
// catalog entry carrying the real window was recorded on the run and never read.
// That is the worst of both: the truth was fetched and discarded.
func (r *Runner) recalibrateContextLimit(meta llm.ModelMetadata, lookupErr error) llm.ContextWindowDecision {
	model := r.cfg.Model.Model
	decision := llm.ContextWindowDecision{Model: model, Configured: r.cfg.ContextLimit}
	if lookupErr == nil {
		decision.AdvertisedWindow = meta.ContextWindow
	}
	limit, source := llm.ResolveContextWindow(r.cfg.ContextLimit, meta)
	decision.Limit, decision.Source = limit, source

	r.contextMu.Lock()
	changed := limit != r.contextLimit
	r.contextLimit, r.contextSource = limit, source
	first := !r.contextLogged
	r.contextLogged = true
	r.contextMu.Unlock()

	if r.cfg.Compactor != nil {
		r.cfg.Compactor.ContextLimit = limit
	}
	// Log the first resolution and every change. A silent recalibration is how a
	// budget ends up wrong with nothing to explain it.
	if first || changed {
		logger.Info("Context budget recalibrated: " + decision.String())
	}
	return decision
}

// promptCacheKey identifies the reusable prefix for the provider's cache router,
// excluding the session id.
//
// It has no production caller. The request path builds its key with
// sessionPromptCacheKey, which DOES include the session, so this variant is dead
// code that exists only to be asserted on by a test. The two docstrings
// contradicted each other for long enough that this one was assumed to be the
// live behaviour, and a cache investigation was then run on that false premise.
//
// The earlier claim here - that a brand-new session's first request "still
// reported cached tokens" - was never measured and is not the reason the live
// provider reports cached=0 on a cold start. Code Assist is the active
// transport and it does not read this value at all; it routes on req.SessionID
// via codeAssistSessionID.
func promptCacheKey(model llm.ProviderConfig) string {
	return sessionPromptCacheKey(model, "")
}

// sessionPromptCacheKey namespaces the cache by session as well as by endpoint
// and model.
//
// It was keyed on the endpoint and model alone, which is the same string for
// every session and every run this install has ever made. The provider namespaces
// its cache by that key, so all of them share one bucket, and a request is free
// to match a stale prefix left by an earlier run instead of its own.
//
// That is not a hypothetical. A measured run showed the cache reporting the same
// 3584-token hit on requests 1, 3, 5 and 7 while the conversation grew from 3876
// to 13736 tokens, and then alternating 8704 and 14848 on later ones. A prefix
// cache serving the current conversation climbs monotonically, because each
// request re-sends everything the last one did. Repeating values are other
// runs' entries, and the hit rate that follows is noise rather than a ceiling.
//
// Scoping to the session keeps a run's entries from colliding with anything
// else while still reusing the prefix across every request inside that run,
// which is where all of the saving is.
//
// The digests are kept short on purpose. OpenAI accepts at most 64 characters of
// prompt_cache_key and silently ignores anything longer, so the endpoint digest
// is truncated to fit alongside the session digest instead of being written in
// full and then clamped at the wire.
func sessionPromptCacheKey(model llm.ProviderConfig, sessionID string) string {
	digest := sha256.Sum256([]byte(model.BaseURL + "\x00" + model.Model))
	key := fmt.Sprintf("ceraa-%x", digest[:8])
	if sessionID == "" {
		return key
	}
	return key + "-" + shortHash(sessionID)
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum[:6])
}

func New(cfg RunnerConfig, store *sessionstore.Store, reg *tool.Registry) *Runner {
	if cfg.Model.BaseURL == "" {
		cfg.Model = llm.DefaultConfig()
	}
	if cfg.MaxOutputTokens <= 0 {
		cfg.MaxOutputTokens = 8192
	}
	if cfg.MaxToolResultChars <= 0 {
		cfg.MaxToolResultChars = 7000
	}
	if cfg.MaxConcurrentTools <= 0 {
		cfg.MaxConcurrentTools = 20
	}
	if cfg.GoalDir == "" {
		cfg.GoalDir = "sessions"
	}
	// The level is clamped once, here, so every request the runner makes carries
	// a level the model said it accepts. It is the only place the configured
	// level and the resolved vocabulary are both in hand, and doing it per
	// request would mean the transport guessing.
	cfg.Reasoning = llm.Thinking{Efforts: cfg.ReasoningEfforts, Default: cfg.ReasoningDefault, Known: len(cfg.ReasoningEfforts) > 0}.Resolved(cfg.Reasoning)
	if cfg.ToolOutputDir == "" {
		cfg.ToolOutputDir = defaultToolOutputDir(cfg.GoalDir)
	}
	opMgr := cfg.OperationPool
	if opMgr == nil {
		opMgr = operation.NewWithBuffer(&toolRunner{reg: reg}, 4096)
	}
	opMgr.SetConcurrencyLimit(cfg.MaxConcurrentTools)
	// The webfetch page cache keys by session, so the tool needs to know which
	// session its calls serve. The registry can be rebuilt per run, which is
	// why the cache itself is package-level: a per-run rebuild would drop an
	// instance cache between exactly the runs whose repeat fetches it absorbs.
	if reg != nil {
		if wt, ok := reg.Get("webfetch"); ok {
			if setter, ok := wt.(interface{ SetSessionScope(string) }); ok {
				setter.SetSessionScope(cfg.SessionID)
			}
		}
	}
	catalog := llm.NewCatalogClient(cfg.ModelCatalogURL, cfg.ModelCatalogCache, cfg.ModelCatalogRefresh)
	taskSignals := make(chan struct{}, 64)
	cfg = wireBackgroundDelivery(cfg, store, reg, taskSignals)
	r := &Runner{cfg: cfg, store: store, reg: reg, opMgr: opMgr, catalog: catalog, evaluation: cfg.EvaluationStore, cb: cfg.Callbacks, taskSignals: taskSignals}
	// The instruction source is built here, once, at the one place that knows a
	// run has started.
	//
	// Built from the loader rather than from an already-compiled snapshot so the
	// file is read here, at the start of the run, and never again: the holder
	// loads once on first use and then serves the same snapshot for every
	// remaining step. Nothing about delivery is allowed to depend on when the
	// rule file was last written.
	if cfg.InstructionRules != nil {
		// instructionMatcher is harness/memory's glob grammar, so a rule's scope
		// is answered by the same matcher a memory's applies is. newInstructionSource
		// substitutes this default when handed a nil matcher, so the runner passing
		// nil would still work - but passing it explicitly keeps the dependency
		// visible at the construction site rather than three files away.
		r.instructions = newInstructionSource(cfg.InstructionRules, instructionMatcher, cfg.InstructionStale)
	}
	// Seed the budget from what is known without a network call, and push it into
	// the compactor now. The run refines this from the catalog, but between
	// construction and that lookup the compactor must not be holding whatever
	// default it was constructed with.
	seed, seedSource := llm.ResolveContextWindow(cfg.ContextLimit, llm.ModelMetadata{})
	r.contextLimit, r.contextSource = seed, seedSource
	if cfg.Compactor != nil {
		cfg.Compactor.ContextLimit = seed
	}
	return r
}

// operatorHosts returns the hosts the operator named in this session.
//
// It reads the transcript rather than the model's last message, because the
// operator's intent is stated in their own turns: a target named three
// messages ago is still a target they asked about, and a target the model
// produced on its own is not.
func operatorHosts(sess *sessionstore.Session) string {
	if sess == nil {
		return ""
	}
	// Memoized over the count of user messages: only a user turn adds a host,
	// so appends of assistant or tool output never invalidate the cache, and
	// a steer or a fold changes the count and recomputes.
	count := 0
	for i := range sess.Messages {
		if sess.Messages[i].Role == llm.RoleUser {
			count++
		}
	}
	if count == sess.OperatorHostsUserCount {
		return sess.OperatorHostsCache
	}
	var text strings.Builder
	for _, message := range sess.Messages {
		if message.Role != llm.RoleUser {
			continue
		}
		text.WriteString(message.Content)
		text.WriteString("\n")
	}
	hosts := operator.Join(operator.Hosts(text.String()))
	sess.OperatorHostsCache = hosts
	sess.OperatorHostsUserCount = count
	return hosts
}

// Operations returns the manager owned by the coordinator.
func (r *Runner) Operations() *operation.LocalManager {
	if r == nil {
		return nil
	}
	return r.opMgr
}

// auditBase is the attribution every audit event from this run carries:
// who asked, in which chat and scope, in which session. Callers add the
// event type, outcome and summary.
func (r *Runner) auditBase(sess *sessionstore.Session, runID string) auditlog.Event {
	actorID := strings.TrimSpace(r.cfg.ActorID)
	role := strings.TrimSpace(r.cfg.ActorRole)
	source := strings.TrimSpace(r.cfg.ActorSource)
	if actorID == "" {
		actorID = "local"
	}
	if role == "" {
		role = "owner"
	}
	if source == "" {
		source = "local"
	}
	return auditlog.Event{
		Actor:     auditlog.Actor{ID: actorID, Role: role, Source: source},
		Scope:     r.resolveScope(sess),
		ChatID:    r.cfg.ChatID,
		SessionID: r.cfg.SessionID,
		RunID:     runID,
	}
}

type toolRunner struct {
	reg *tool.Registry
}

// defaultToolOutputDir keeps spooled tool output beside the sessions rather
// than in the OS temp dir. A pointer to a spool file is a promise the file
// will be there when the model follows it, and the temp dir is wiped on reboot
// and whenever the host feels like it. GoalDir is the sessions directory in
// every caller that sets one, so the spool sits next to the transcript that
// points at it. The store only ever reads *.json, so the subdirectory is
// invisible to it.
func defaultToolOutputDir(goalDir string) string {
	if trimmed := strings.TrimSpace(goalDir); trimmed != "" {
		return filepath.Join(trimmed, ".state", "tool-output")
	}
	return filepath.Join(paths.SessionDir(), ".state", "tool-output")
}

func (r *toolRunner) RunTool(ctx context.Context, spec operation.Spec) (string, time.Duration, error) {
	t, ok := r.reg.Get(spec.Type)
	if !ok {
		return "", 0, fmt.Errorf("I do not know how to run that here: %s", spec.Type)
	}
	// Tool timing diagnostics: every call logs its wall time and outcome so a
	// slow send, write or browse is visible in the runtime log. Logging only:
	// the call itself is untouched, and a tool that has no runner still fails
	// before any timing is taken.
	start := time.Now()
	var out string
	var err error
	if runner, ok := t.(operation.ContextRunner); ok {
		out, err = runner.RunContext(ctx, spec)
	} else if runner, ok := t.(tool.Runner); !ok {
		return "", 0, fmt.Errorf("tool %s does not support Run", spec.Type)
	} else {
		out, err = runner.Run(spec)
	}
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ceraa: tool %s took %s error: %v\n", spec.Type, elapsed, err)
	} else {
		fmt.Fprintf(os.Stderr, "ceraa: tool %s took %s\n", spec.Type, elapsed)
	}
	return out, elapsed, err
}

// memoryContext is the session's own context, the secondary half of the
// memory query: the session title, the active goal's objective, and the
// working directory's base name. A short follow-up ("human check") then
// carries the entities of the conversation it belongs to instead of
// matching every unrelated session that shares its words.
func (r *Runner) memoryContext(sess *sessionstore.Session) string {
	parts := []string{}
	if title := strings.TrimSpace(sess.Title); title != "" {
		parts = append(parts, title)
	}
	goalStore, goalErr := r.openGoalStore()
	if goalErr == nil {
		if current, exists, loadErr := goalStore.Load(goal.SessionKey(r.cfg.SessionID)); loadErr == nil && exists && current.Status == goal.StatusActive {
			if objective := strings.TrimSpace(current.Objective); objective != "" {
				parts = append(parts, objective)
			}
		}
	}
	if r.cfg.WorkDir != "" {
		parts = append(parts, filepath.Base(r.cfg.WorkDir))
	}
	return strings.Join(parts, " ")
}

func (r *Runner) Run(ctx context.Context, user string) (Result, error) {
	if r.store == nil {
		return Result{}, fmt.Errorf("session store is required")
	}
	if r.reg == nil {
		return Result{}, fmt.Errorf("tool registry is required")
	}
	// Installed once per run rather than at construction, because the runner is
	// the thing being constructed and the compactor arrives in the config ahead
	// of it. From here on, a compaction triggered anywhere inside this run
	// summarises over the same request the turns are sending.
	r.attachLiveRequest()
	r.stepModel = nil
	release, err := r.store.AcquireRun(r.cfg.SessionID)
	if err != nil {
		return Result{}, fmt.Errorf("acquire session run: %w", err)
	}
	defer release()
	if !r.store.Exists(r.cfg.SessionID) {
		// A fresh record under a reused fixed id (the mini app web
		// session) lifts the cascade-delete tombstone, so derived
		// writers work for the new conversation.
		for _, dir := range []string{
			filepath.Join(r.store.Dir(), ".state"),
			filepath.Dir(config.ClaimsFile()),
			r.notesDir(),
			filepath.Dir(r.notesDir()),
		} {
			_ = sessiontombstone.Clear(sessiontombstone.Path(dir), r.cfg.SessionID)
		}
	}
	defer r.clearPromptTail()
	// A keepalive armed for this session is about to be superseded by a real
	// request for the same bytes. Two requests for one prefix is the cost this
	// feature exists to avoid, so it is cancelled before anything is loaded.
	r.disarmCacheWarm()
	sess, err := r.store.Load(r.cfg.SessionID)
	if err != nil {
		return Result{}, fmt.Errorf("load session: %w", err)
	}
	if sessionstore.Recover(sess) {
		if err := r.store.Save(sess); err != nil {
			return Result{}, fmt.Errorf("recover session: %w", err)
		}
	}
	// A /tool-output/ pointer only resolves inside the container that wrote
	// it. After a reset the file is gone; say so up front instead of spending
	// the model's next read on discovering the ENOENT.
	if note := staleToolOutputPointerNote(sess); note != "" {
		sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + note})
	}
	// Recalibrate the context budget before any prompt, memory, or
	// hot-delta assembly reads a tier from it. Assembly first pinned a
	// large-tier bond from the seed limit, then the first request
	// flipped to standard and reset the hot-delta watermark twice.
	if r.catalog == nil {
		r.catalog = llm.NewCatalogClient(r.cfg.ModelCatalogURL, r.cfg.ModelCatalogCache, r.cfg.ModelCatalogRefresh)
	}
	pricingMetadata, pricingErr := r.catalog.Lookup(ctx, r.cfg.Model.Model)
	r.recalibrateContextLimit(pricingMetadata, pricingErr)
	if len(sess.Messages) == 0 {
		sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleSystem, Content: r.systemPrompt(sess)})
	} else if sess.Messages[0].Role == llm.RoleSystem && sess.Messages[0].Compaction == nil {
		// The system prompt carries the model-identity block, so a session opened
		// on one provider kept naming that provider after a switch: the stored copy
		// said Hermes while the run was on xAI. Nothing forced a rewrite, because
		// this was written only when the session was empty.
		//
		// Refreshed rather than appended, and only when it actually differs. The
		// runner strips this message from every request (see messages), so the
		// stored copy is a record rather than an input, which is what makes a stale
		// record safe to correct and a rewritten one free of cache cost. Guarding on
		// inequality keeps an unchanged prompt from rewriting the file every turn.
		if current := r.systemPrompt(sess); sess.Messages[0].Content != current {
			sess.Messages[0].Content = current
		}
	}
	// Pending system notes enter here, ahead of the turn's user message.
	// Tail append only: the prefix above is untouched, so the provider prompt
	// cache keeps its hit; splicing a note into the system prompt would
	// invalidate it for the whole conversation.
	for _, note := range agentnote.Drain() {
		sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + note.Body})
	}
	if notice := r.syncToolWindow(sess); notice != "" {
		sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + notice})
	}
	if user != "" {
		content := user
		if !strings.HasPrefix(user, memoryNotePrefix) && !strings.HasPrefix(user, "<related-memory>") && !strings.HasPrefix(user, "<recent-sessions>") && !strings.HasPrefix(user, "<hot-delta>") {
			if r.memory == nil {
				r.memory = newMemoryMatcher()
			}
			r.memory.budgets = r.tierBudgets()
			r.memory.notesDir = r.notesDir()
			r.memory.claimsFile = config.ClaimsFile()
			r.memory.packsDir = contextpack.DefaultDir()
			// Recent-sessions selection happens before related-memory so
			// the excerpted sessions can be suppressed there for this
			// turn; rendering happens after, so the two blocks share
			// one combined budget. First message of a top-level
			// session, or a resume after a day idle with in-scope
			// movement since the watermark: those are the only
			// injecting turns, and the block then persists inside this
			// message like related-memory, replaying byte-identical.
			scope := r.resolveScope(sess)
			r.stampSessionScope(sess, scope)
			var recentDigests []recentDigest
			var recentCfg recentSessionsConfig
			injecting := false
			if scope != "" && !sess.IsSubagent() && !sessionstore.IsSubagentID(r.cfg.SessionID) {
				now := time.Now()
				first, lastActive := sessionActivity(sess)
				switch {
				case first:
					recentDigests, recentCfg = r.recentSelection(scope, nil, now)
					injecting = true
				case !lastActive.IsZero() && now.Sub(lastActive) >= recentSessionsIdleAfter:
					since := lastActive
					if sess.RecentWatermark != nil {
						since = *sess.RecentWatermark
					}
					recentDigests, recentCfg = r.recentSelection(scope, &since, now)
					injecting = true
				}
				if injecting {
					watermark := now
					sess.RecentWatermark = &watermark
				}
			}
			if len(recentDigests) > 0 {
				r.memory.suppressSessions = make(map[string]bool, len(recentDigests))
				for _, d := range recentDigests {
					r.memory.suppressSessions[d.ID] = true
				}
			}
			// The related-memory note rides inside the user message rather
			// than beside it as an ephemeral turn: persisted content replays
			// byte-identical on every later request, while an ephemeral turn
			// above the newest user message would vanish from the projection
			// on the next run and die the provider's cached prefix from that
			// point on. Same trap the once-per-run memory tail documents.
			var workDir string
			if r.cfg.WorkDir != "" {
				workDir = filepath.Base(r.cfg.WorkDir)
			}
			// One memory context per message: it loads the goal, and
			// the pack query below shares the same secondary text.
			memoryCtx := r.memoryContext(sess)
			related, relatedMeta := r.memory.blockForWithMeta(r.store.Dir(), config.MemoryQuery{
				Primary:        user,
				Secondary:      memoryCtx,
				CurrentSession: r.cfg.SessionID,
				WorkDir:        workDir,
				// The run's privacy scope bounds injection: a group
				// run, whoever triggered it, matches group and shared
				// memory only, so owner history never lands in front
				// of members. Unresolved scope fails closed.
				PrivacyScope: privacyScopeOrNone(scope),
			})
			r.memory.suppressSessions = nil
			// Business context packs load matched sections only,
			// under their own cap, scope-bound like memory. The
			// block rides in the user message for the same cache
			// reason as related-memory.
			if packBlock := r.memory.packBlockFor(config.MemoryQuery{
				Primary: user, Secondary: memoryCtx,
				PrivacyScope: privacyScopeOrNone(scope),
			}); packBlock != "" {
				if related != "" {
					related = packBlock + "\n\n" + related
				} else {
					related = packBlock
				}
			}
			// Memrie dual-run over the related block alone (packs
			// stay old-store): shadow injects old and logs the
			// diff, cutover injects the engine, any degradation
			// injects old. Never blocks past the client deadline.
			var bondAge time.Duration
			if sess.BondSnapshotAt != nil {
				bondAge = time.Since(*sess.BondSnapshotAt)
			}
			related = r.memrieRelated(related, relatedMeta, user, scope, bondAge)
			if related != "" {
				content = related + "\n\n" + user
			}
			if len(recentDigests) > 0 {
				budget := recentCfg.budget
				if combined := r.tierBudgets().RecentCombinedChars - len(related); combined < budget {
					budget = combined
				}
				if block := renderRecentSessions(recentDigests, time.Now(), budget); block != "" {
					content = block + "\n\n" + content
				}
			}
			// Hot delta last so it leads the tail: corrections since
			// the bond snapshot override everything behind them.
			if hot := r.hotDeltaBlock(sess, scope); hot != "" {
				content = hot + "\n\n" + content
			}
		}
		sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: content})
	}
	runID := fmt.Sprintf("run_%d", time.Now().UnixNano())
	// Attempt lineage: every run opens a pending attempt on the session and
	// closes it at finish with its outcome and a transcript evidence ref, so
	// an interrupted long-horizon run leaves a structured record of what it
	// was doing and what remains, not just a status field.
	_ = sess.AddAttempt(sessionstore.Attempt{
		ID:        fmt.Sprintf("attempt-%s", runID),
		RunID:     runID,
		Kind:      "run",
		Outcome:   sessionstore.OutcomePending,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	})
	now := time.Now()
	sess.Runs = append(sess.Runs, sessionstore.Run{ID: runID, User: user, Status: sessionstore.RunRunning, CreatedAt: now, UpdatedAt: now})
	sess.AppendRunEvent(sessionstore.RunEvent{Type: sessionstore.RunEventStarted, RunID: runID, Status: sessionstore.RunRunning, CreatedAt: now})
	if err := r.store.Save(sess); err != nil {
		return Result{}, fmt.Errorf("save run: %w", err)
	}
	// The audit record of who asked: a redacted preview and a hash of the
	// ask, never the prompt itself.
	if strings.TrimSpace(user) != "" {
		ev := r.auditBase(sess, runID)
		ev.Type = "run.started"
		ev.Summary = auditlog.Preview(user, 200)
		ev.Detail = map[string]string{
			"prompt_hash":  auditlog.HashText(user),
			"prompt_chars": strconv.Itoa(len(user)),
			"model":        r.cfg.Model.Model,
		}
		auditlog.RecordBestEffort(ev)
	}
	if r.cb.OnRunStarted != nil {
		r.cb.OnRunStarted(runID)
	}
	var runUsage llm.UsageInfo
	var runBreakdown llm.TokenBreakdown
	// runRequests is the per-request split, persisted with the run on finish.
	runRequests := make([]llm.RequestTokenBreakdown, 0, 16)
	// prevMessageCount is the length of the last request the session sent, so
	// the first request of this run is fingerprinted against it too: a rewrite
	// between runs (a fold, a re-render) is then attributable, not guessed.
	prevMessageCount := 0
	for i := len(sess.Runs) - 1; i >= 0; i-- {
		if n := len(sess.Runs[i].RequestBreakdown); n > 0 {
			prevMessageCount = sess.Runs[i].RequestBreakdown[n-1].MessageCount
			break
		}
	}
	// runTrust is the verdict on whether the provider's counts describe these
	// requests. Held per run so cost and the reported cache ratio can be withheld
	// when they do not. Starts trusted because an unmeasured run is not evidence
	// of a bad provider.
	var runTrust = llm.UsageTrust{Trusted: true}
	var runCost llm.CostInfo
	pricingStatus := pricingMetadata.PricingStatus(pricingErr)
	pricingUsable := pricingStatus == "current"

	// accounting owns the run's totals and the decision about whether they may be
	// priced. See runAccounting for why an untrustworthy run yields no cost.
	accounting := newRunAccounting(pricingMetadata, pricingUsable)
	for i := range sess.Runs {
		if sess.Runs[i].ID == runID {
			sess.Runs[i].PricingModel = r.cfg.Model.Model
			sess.Runs[i].ProviderHost = r.cfg.Model.BaseURL
			sess.Runs[i].PricingStatus = pricingStatus
			sess.Runs[i].PricingFetchedAt = pricingMetadata.PricingFetchedAt
			sess.Runs[i].ModelContextWindow = pricingMetadata.ContextWindow
			sess.Runs[i].ModelMaxTokens = pricingMetadata.MaxTokens
			sess.Runs[i].ReasoningOptions = pricingMetadata.ReasoningOptions
		}
	}
	if err := r.store.Save(sess); err != nil {
		return Result{PricingStatus: pricingStatus}, fmt.Errorf("save pricing metadata: %w", err)
	}
	if r.cfg.Compactor != nil {
		r.cfg.Compactor.OnUsage = func(delta llm.UsageInfo) {
			accounting.Add(delta, nil)
			runUsage, runCost, runTrust = accounting.Usage(), accounting.Cost(), accounting.Trust()
			if r.cb.OnUsage != nil {
				r.cb.OnUsage(runUsage, runTrust)
			}
			if r.cb.OnCost != nil {
				r.cb.OnCost(runCost, pricingStatus)
			}
		}
	}

	// The step horizon and the thrash trip count belong to the run record,
	// so both are declared here and filled by the step loop below: finish
	// closes over them and stamps them into the run and the evaluation store.
	step := 0
	thrash := newThrashTracker()
	auditFinished := false
	finish := func(status sessionstore.RunStatus, runErr error) error {
		for i := range sess.Runs {
			if sess.Runs[i].ID == runID {
				sess.Runs[i].Status = status
				sess.Runs[i].UpdatedAt = time.Now()
				sess.Runs[i].Usage = runUsage
				sess.Runs[i].Cost = runCost
				sess.Runs[i].InputBreakdown = runBreakdown
				sess.Runs[i].RequestBreakdown = runRequests
				sess.Runs[i].UsageTrust = runTrust
				sess.Runs[i].ProviderHost = r.cfg.Model.BaseURL
				sess.Runs[i].PricingStatus = pricingStatus
				sess.Runs[i].PricingFetchedAt = pricingMetadata.PricingFetchedAt
				if runErr != nil {
					sess.Runs[i].Error = runErr.Error()
				}
				for j := range sess.Attempts {
					attempt := &sess.Attempts[j]
					if attempt.RunID != runID || attempt.Outcome != sessionstore.OutcomePending {
						continue
					}
					lifecycle := ClassifyRun(status, runErr)
					attempt.Outcome = lifecycle.Outcome
					if lifecycle.ActionRequired != sessionstore.ActionNone {
						attempt.ActionRequired = lifecycle.ActionRequired
					}
					attempt.Evidence = append(attempt.Evidence, sessionstore.NewEvidenceRef(
						"run:"+runID, "transcript", "session://"+sess.ID+"/runs/"+runID, "", time.Now()))
					attempt.UpdatedAt = time.Now()
				}
				// Recorded here rather than at start, because the counts are only
				// final once the run has finished delivering.
				//

			}
		}
		if r.evaluation != nil {
			requests := 0
			var startedAt time.Time
			for _, run := range sess.Runs {
				if run.ID == runID {
					requests = run.Requests
					startedAt = run.CreatedAt
					break
				}
			}
			var wallClock int64
			if !startedAt.IsZero() {
				wallClock = time.Since(startedAt).Milliseconds()
			}
			_ = r.evaluation.Record(evaluation.RunMetrics{
				ID:        runID,
				Success:   status == sessionstore.RunCompleted,
				Tokens:    runUsage.TotalTokens,
				Requests:  requests,
				Cost:      runCost.TotalUSD,
				CostKnown: runCost.Known,
				// What a bare success flag hides: how hard the run fought the
				// harness, how long it held the session, and whether the
				// token figures behind the cost are trustworthy at all.
				ThrashTrips: thrash.Trips(),
				Steps:       step,
				WallClockMS: wallClock,
				Untrusted:   !runTrust.Trusted,
			})
			if runCost.Known {
				if _, err := r.evaluation.Baseline("default"); errors.Is(err, evaluation.ErrBaselineNotFound) {
					_ = r.evaluation.SetBaselineFromRuns("default")
				}
			}
			// The quality guard finally runs in production: with
			// CERAA_EVAL_MAX_COST_PER_TASK set, every recorded run is checked
			// against the default baseline and a regression is logged loudly
			// instead of only being discoverable by hand later.
			if threshold, err := strconv.ParseFloat(strings.TrimSpace(envs.Get("EVAL_MAX_COST_PER_TASK")), 64); err == nil && threshold > 0 {
				if summary, err := r.evaluation.Summary(); err == nil {
					if err := r.evaluation.Guard("default", summary, threshold); err != nil && !errors.Is(err, evaluation.ErrBaselineNotFound) {
						logger.Warn(fmt.Sprintf("evalguard run=%s %v", runID, err))
					}
				}
			}
		}
		eventType := sessionstore.RunEventCompleted
		switch status {
		case sessionstore.RunFailed:
			eventType = sessionstore.RunEventFailed
		case sessionstore.RunCanceled:
			eventType = sessionstore.RunEventCanceled
		case sessionstore.RunInterrupted:
			eventType = sessionstore.RunEventInterrupted
		}
		event := sessionstore.RunEvent{Type: eventType, RunID: runID, Status: status, Step: 0, CreatedAt: time.Now()}
		if runErr != nil {
			event.Error = runErr.Error()
		}
		sess.AppendRunEvent(event)
		if err := r.store.Save(sess); err != nil {
			r.stepModel = nil
			return err
		}
		// A completed run leaves a warm prefix that dies with the provider's
		// TTL. A keepalive is armed only when one is worth sending, and only for
		// a run that finished: a failed run's history may be half-written, and
		// the next turn has to repair it anyway.
		if runErr == nil {
			warmTokens := 0
			if n := len(runRequests); n > 0 {
				warmTokens = runRequests[n-1].Breakdown.Total()
			}
			// The keepalive must see the endpoint the run actually used, not
			// the static template: runtime flags like AnthropicNative decide
			// which TTL the entry was written with.
			warmCfg := r.resolvedCacheModel()
			r.armCacheWarm(sess, warmCfg, pricingMetadata, warmTokens)
		}
		if runErr != nil && r.cb.OnError != nil {
			r.cb.OnError(runErr)
		}
		if !auditFinished {
			auditFinished = true
			ev := r.auditBase(sess, runID)
			ev.Type = "run.finished"
			ev.Outcome = string(status)
			ev.DurationMS = time.Since(now).Milliseconds()
			ev.Detail = map[string]string{
				"steps":        strconv.Itoa(step),
				"total_tokens": strconv.Itoa(runUsage.TotalTokens),
				"model":        r.cfg.Model.Model,
			}
			if runErr != nil {
				ev.Summary = auditlog.Preview(runErr.Error(), 200)
			}
			auditlog.RecordBestEffort(ev)
		}
		if r.cb.OnRunFinished != nil {
			r.cb.OnRunFinished(runID, status)
		}
		r.stepModel = nil
		return runErr
	}

	// Graduated request budget. Counted here because this is the one place every
	// turn passes through, including turns after compaction and goal continuations,
	// so a cap placed at the call site would miss them.
	soft, yieldAt, hardAt := r.budgetPoints()
	// This run starts a rollback window: everything it mutates through the
	// write and edit tools is restorable until the next goal boundary or run.
	_ = operation.MarkRollbackBoundaryForSession(r.cfg.SessionID)
	// The skill recommender's slot for this run. A create_goal arms it; the
	// next tool result carries whatever it matched. Nil until then, so the
	// common path with no goal costs nothing.
	var skillRec *skillRecSlot
	budgetWarned, budgetYielded := false, false
	goalContinuations := 0
	// toolCalls counts the calls that actually ran, not the turns that carried
	// them. A turn can dispatch several calls at once, so the number that says
	// "this is a multi-step task" is the work done, not the requests spent.
	toolCalls := 0
	correctiveSignature := ""
	correctiveStreak := 0
	autoHealFailures := 0
	degradation := newDegradationTracker()
	pendingDegradationFold := false
	pendingDegradationReason := ""
	truncationContinuations := 0
	stallRetries := 0
	stallFolded := false
	// A session already carrying pseudo calls or repetition in its
	// recent history folds before the first request, not after fresh
	// damage. Fold, never reset: memory, capped user turns, and the
	// retained tail carry the work forward.
	if degradation.seedFromHistory(sess) {
		r.foldForDegradation(ctx, sess, degradation, "degraded recent history")
	}
	finalContentRetryUsed := false
	goalEmptyRetries := 0
	refusalNudged := false
	forceFinalResponse := false
	for {
		if soft > 0 {
			switch {
			case step >= hardAt:
				// Past the grace after being told to stop. Abandon it, but say so
				// rather than returning nothing, because the caller has to be able to
				// tell "this child gave up" from "this child finished".
				logger.Warn(fmt.Sprintf("run abandoned for %s: %d requests, hard limit %d", r.cfg.SessionID, step, hardAt))
				return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed,
					fmt.Errorf("this ran too long and was stopped before it finished; ask again and it can pick up from the saved goal and notes"))
			case step >= yieldAt && !budgetYielded:
				// Force one final text-only answer. The point is to convert what was
				// found into a report before giving up on it.
				budgetYielded = true
				forceFinalResponse = true
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Stop here and tell the user where things stand: what you found, what you changed, and what is still unfinished. No more tool calls."})
			case step >= soft && !budgetWarned:
				budgetWarned = true
				notice := "You have spent a while on this. Finish what you are in the middle of and report where things stand. " +
					"If it runs much longer, it will be stopped and asked to report as things are."
				if r.cfg.BudgetNotice != nil {
					notice = r.cfg.BudgetNotice(step, soft)
				}
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: notice})
			}
		}
		for i := range sess.Runs {
			if sess.Runs[i].ID == runID {
				sess.Runs[i].Step = step
				sess.Runs[i].Requests++
				sess.Runs[i].Usage = runUsage
				sess.Runs[i].Cost = runCost
				sess.Runs[i].InputBreakdown = runBreakdown
				sess.Runs[i].RequestBreakdown = runRequests
				sess.Runs[i].UsageTrust = runTrust
				sess.Runs[i].ProviderHost = r.cfg.Model.BaseURL
				sess.Runs[i].UpdatedAt = time.Now()
			}
		}
		if err := r.store.Save(sess); err != nil {
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
		}
		if _, err := r.handleInbox(ctx, sess); err != nil {
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunInterrupted, err)
		}
		if r.cfg.Compactor != nil {
			forced := r.cfg.ForcedCompaction != nil && r.cfg.ForcedCompaction()
			if forced || r.cfg.Compactor.NeedsCompaction(sess) {
				if r.cb.OnCompactionStart != nil {
					r.cb.OnCompactionStart()
				}
				ok, err := r.cfg.Compactor.Compact(ctx, sess)
				runBreakdown.Compaction += r.cfg.Compactor.LastPromptTokens
				if r.cb.OnCompactionDone != nil {
					r.cb.OnCompactionDone(ok, err)
				}
				if err != nil {
					if forced {
						return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, fmt.Errorf("compaction: %w", err))
					}
				} else if ok {
					// A fold rewrote the transcript: the tool results that
					// carried delivered instructions are gone from what the
					// model sees, so the delivered set starts over. Leaving it
					// standing kept every advisory rule suppressed for the rest
					// of the run even though nothing of it remained in context
					// - the epoch seam instruction.Reset documents but nothing
					// was calling.
					r.instructions.Seen().Reset()
					if notice := r.syncToolWindow(sess); notice != "" {
						sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + notice})
					}
					for i := range sess.Runs {
						if sess.Runs[i].ID == runID {
							sess.Runs[i].Usage = runUsage
							sess.Runs[i].InputBreakdown = runBreakdown
							sess.Runs[i].RequestBreakdown = runRequests
							sess.Runs[i].UsageTrust = runTrust
							sess.Runs[i].ProviderHost = r.cfg.Model.BaseURL
						}
					}
					if err := r.store.Save(sess); err != nil {
						return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
					}
				}
			}
		}
		modelConfig := r.cfg.Model
		if r.cfg.ResolveModel != nil {
			resolved, resolveErr := r.cfg.ResolveModel(ctx)
			if resolveErr != nil {
				return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, fmt.Errorf("resolve provider credentials: %w", resolveErr))
			}
			modelConfig = resolved
		}
		// One resolution per step: request assembly reads stepModel
		// for the media check and cache key instead of resolving
		// again through the credential store.
		stepResolved := modelConfig
		r.stepModel = &stepResolved
		// Applied after resolution, because the provider config is rebuilt per run
		// and a hook set on the caller's copy would not survive that.
		if r.cb.OnRetry != nil {
			modelConfig.OnRetry = r.cb.OnRetry
		}
		toolDefs := r.toolDefs(sess)
		requestToolChoice := ""
		if forceFinalResponse {
			requestToolChoice = "none"
		}
		// The run's own prompts ride here, after everything the session
		// projects, as per-request suffixes a cache breakpoint must never sit
		// on. The compactor's live request stays tail-clean by design. They
		// are refreshed before assembly. Their size is not estimated
		// locally; assembly budgets from provider-reported usage only.
		r.refreshGoalTail()
		r.refreshFollowThroughTail(sess)
		r.refreshStateTail(sess)
		promptTail := append([]llm.Item{r.dateTailItem(sess)}, r.promptTailItems()...)
		baseMessages := r.messages(sess, toolDefs)
		if len(sess.Messages) > 1 && !hasConversationTurn(baseMessages) {
			// A run that had history to send lost all of it in assembly, leaving
			// only the system prompt. Sending that
			// would be forwarded as an empty messages array and refused by the
			// provider with "messages must not be empty (2013)", which is a
			// transport-shaped report for a budget problem we can see here. Fail
			// locally, before the request exists on the wire, with the one thing
			// the owner can act on.
			runErr := fmt.Errorf("this conversation has grown too large to continue here; start a new chat, or compact this one first")
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, runErr)
		}
		requestMessages := baseMessages
		if len(promptTail) > 0 {
			requestMessages = append(append([]llm.Item(nil), baseMessages...), promptTail...)
		}
		request := llm.StreamRequest{
			Messages:        requestMessages,
			Tools:           toolDefs,
			Reason:          r.cfg.Reasoning,
			MaxTokens:       r.cfg.MaxOutputTokens,
			ToolChoice:      requestToolChoice,
			PromptCacheKey:  sessionPromptCacheKey(modelConfig, r.cfg.SessionID),
			SystemCacheSeam: r.systemCacheSeam(sess),
			SessionID:       r.cfg.SessionID,

			EphemeralTailCount: len(promptTail),
		}
		// No local breakdown is estimated; the field stays zero and the
		// provider-reported counts beside it are the record.
		breakdown := llm.TokenBreakdown{}
		if traceCache {
			logCachePrefix(sess, step, request.Messages, request.Tools, breakdown)
		}
		// Kept per request rather than only summed into the run total. The sum
		// sizes the problem; the list says which request created it, which is what
		// makes an opportunity actionable instead of merely large.
		if r.fingerprinter == nil {
			r.fingerprinter = newPromptFingerprinter()
		}
		historyHash, prefixHash := r.fingerprinter.fingerprints(toolDefs, requestMessages, prevMessageCount)
		prevMessageCount = len(requestMessages)
		runRequests = append(runRequests, llm.RequestTokenBreakdown{Step: step, Breakdown: breakdown, PrefixHash: prefixHash, HistoryHash: historyHash, MessageCount: len(requestMessages)})
		var content strings.Builder
		var reasoning strings.Builder
		// How much of the reasoning has already been handed to the callback, so
		// the next slice can be taken rather than the whole thing resent.
		reasoningSent := 0
		var reasoningDetails []json.RawMessage
		var calls []llm.StreamedToolCall
		var usage llm.UsageInfo
		finishReason := ""
		streamRepetition := false
		streamCheckAt := 4096
		// firstTokenAt opens this request's decode window at the first delta
		// that carried generated output, so the wait for the provider to
		// start is not divided into the rate.
		var firstTokenAt time.Time
		// The stream gets its own context so a stall can abandon the request
		// without making the run look like a cancellation: ctx stays clean, so
		// the failure below is reported as one and carries the reason.
		stall := newStallWatch(stallLimit)
		streamCtx, cancelStream := context.WithCancel(ctx)
		stall.Start(cancelStream)
		// The opening of the answer is withheld until it is known not to be a
		// refusal. Once the nudge has been spent in this run, or the answer is a
		// forced report, holding the text would only add latency.
		contentFilter := &streamPseudoFilter{}
		reasoningFilter := &streamPseudoFilter{}
		gate := newRefusalGate(func(text string) {
			content.WriteString(text)
			if r.cb.OnContent != nil {
				if shown := contentFilter.feed(text); shown != "" {
					r.cb.OnContent(shown)
				}
			}
		})
		if !refusalNudged && !forceFinalResponse {
			gate.hold()
		}
		// A connection that drops mid-answer is resent, and the resend produces
		// the same answer again from its first token. Everything the failed
		// attempt streamed is dropped here before the new one arrives: the
		// content and reasoning buffers, the tool calls it may already have
		// started, and whatever the refusal gate was still holding. The surfaces
		// are told for the same reason, or their previews carry both copies.
		//
		// What the run's accounting already folded in stays folded: usage is
		// reported at the end of a stream, so a drop that lands after it is the
		// rare case where one request is counted twice rather than not at all.
		modelConfig.OnStreamRestart = func() {
			content.Reset()
			reasoning.Reset()
			finishReason = ""
			streamRepetition = false
			streamCheckAt = 4096
			reasoningSent = 0
			reasoningDetails = nil
			calls = nil
			usage = llm.UsageInfo{}
			firstTokenAt = time.Time{}
			gate.reset()
			contentFilter.reset()
			reasoningFilter.reset()
			if r.cb.OnStreamRestart != nil {
				r.cb.OnStreamRestart()
			}
		}
		client := llm.New(modelConfig)
		err = client.Stream(streamCtx, request, func(delta llm.ProviderResponse) {
			if firstTokenAt.IsZero() && (delta.Content != "" || delta.Reasoning != "" || len(delta.ToolCalls) > 0) {
				firstTokenAt = time.Now()
			}
			if delta.FinishReason != "" {
				finishReason = llm.NormalizeFinishReason(delta.FinishReason)
			}
			if countsAsProgress(delta) {
				stall.Kick()
			}
			if delta.Content != "" {
				if gate.observe(delta.Content) {
					cancelStream()
				}
			}
			if delta.Reasoning != "" {
				reasoning.WriteString(delta.Reasoning)
				// Only the newly arrived part, matching OnContent above. This passed
				// the whole accumulated string, and every consumer appends what it
				// is handed, so each delta reprinted everything seen so far: one
				// greeting became a screenful of the same sentence, each repetition
				// one delta longer than the last.
				if r.cb.OnReasoning != nil && reasoning.Len() > reasoningSent {
					if shown := reasoningFilter.feed(reasoning.String()[reasoningSent:]); shown != "" {
						r.cb.OnReasoning(shown)
					}
					reasoningSent = reasoning.Len()
				}
			}
			if len(delta.ReasoningDetails) > 0 {
				reasoningDetails = append(reasoningDetails, append(json.RawMessage(nil), delta.ReasoningDetails...))
			}
			if len(delta.ToolCalls) > 0 {
				// A tool call is action, not refusal: the held opening is the
				// preamble to work and has to reach the renderer.
				gate.release()
				calls = llm.MergeStreamedToolCalls(calls, delta.ToolCalls)
			}
			if delta.Usage != nil {
				usage.Add(*delta.Usage)
				accounting.Add(*delta.Usage, &delta.UsageRaw)
				runUsage, runCost, runTrust = accounting.Usage(), accounting.Cost(), accounting.Trust()
				if r.cb.OnUsage != nil {
					r.cb.OnUsage(runUsage, runTrust)
				}
			}
			// Early degradation cancel: a proven repetition cycle or an
			// accumulated output far past the requested cap stops the
			// stream now instead of letting the user watch a screenful
			// collapse. Checked at growing thresholds, not per delta.
			if total := content.Len() + reasoning.Len(); total >= streamCheckAt {
				streamCheckAt = total + 4096
				ceiling := r.cfg.MaxOutputTokens * 8
				if ceiling < 65536 {
					ceiling = 65536
				}
				if total > ceiling {
					finishReason = "length"
					streamRepetition = true
					cancelStream()
				} else if _, ok := collapseRepeatedProse(content.String()); ok {
					streamRepetition = true
					cancelStream()
				} else if _, ok := collapseRepeatedProse(reasoning.String()); ok {
					streamRepetition = true
					cancelStream()
				}
			}
		})
		// The response body ended: close the decode window. It closes even
		// when the stream failed, because the tokens that did arrive were
		// streamed over exactly this span.
		streamedAt := time.Now()
		stall.Stop()
		cancelStream()
		gate.release()
		contentFilter.finish()
		reasoningFilter.finish()
		// Keep this request's provider-reported billing split in the record.
		// No local section estimate sits beside it.
		if n := len(runRequests); n > 0 {
			if trust := llm.ReconcileUsage(usage); trust.Trusted {
				runRequests[n-1].PromptTokens = usage.InputTokens
				runRequests[n-1].CachedTokens = usage.CachedInputTokens
				runRequests[n-1].CacheWriteTokens = usage.CacheWriteTokens
				runRequests[n-1].OutputTokens = usage.OutputTokens
				runRequests[n-1].ReasoningTokens = usage.ReasoningTokens
				// Timed only when the provider's counts were trusted: a rate
				// over a guessed token count is worse than no rate, and
				// measureThroughput skips a run with any untimed request
				// rather than divide by part of its time.
				if !firstTokenAt.IsZero() {
					runRequests[n-1].FirstTokenAt = firstTokenAt
					runRequests[n-1].StreamedAt = streamedAt
				}
			}
		}
		// Replaces whatever the canceled request returned, because "context
		// canceled" is true and useless: the owner needs to know the provider
		// held the connection open and said nothing.
		isStall := false
		if stallErr := stall.Err(); stallErr != nil {
			logger.Warn(stallErr.Error())
			err = stallErr
			isStall = true
		}
		// A stream cancelled by the repetition/ceiling guard is not a
		// provider failure: the partial is handled below as degradation.
		if streamRepetition && ctx.Err() == nil && !isStall {
			err = nil
		}
		// The refusal was withheld and the request was abandoned on purpose, so
		// the cancellation error is noise. Re-ask with the nudge and let the
		// model investigate instead of concluding.
		if gate.firedRefusal() && ctx.Err() == nil && !refusalNudged {
			refusalNudged = true
			logger.Warn(fmt.Sprintf("run %s opened with a refusal; asking it to investigate before concluding", r.cfg.SessionID))
			sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: refusalNudgePrompt})
			if saveErr := r.store.Save(sess); saveErr != nil {
				return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, saveErr)
			}
			step++
			continue
		}
		if r.cb.OnCost != nil {
			r.cb.OnCost(runCost, pricingStatus)
		}
		for i := range sess.Runs {
			if sess.Runs[i].ID == runID {
				sess.Runs[i].Usage = runUsage
				sess.Runs[i].Cost = runCost
				sess.Runs[i].InputBreakdown = runBreakdown
				sess.Runs[i].RequestBreakdown = runRequests
				sess.Runs[i].UsageTrust = runTrust
				sess.Runs[i].ProviderHost = r.cfg.Model.BaseURL
			}
		}
		if saveErr := r.store.Save(sess); saveErr != nil {
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, saveErr)
		}
		if err != nil {
			// A stall repairs inside the run: retry once, then fold and
			// retry once. Never end the run asking the user to resend.
			if isStall && ctx.Err() == nil && stallRetries < 1 {
				stallRetries++
				logger.Warn(fmt.Sprintf("run %s stalled; retrying in-run", r.cfg.SessionID))
				step++
				continue
			}
			if isStall && ctx.Err() == nil && !stallFolded {
				stallFolded = true
				degradation.note("stall", degradationFoldScore)
				if r.foldForDegradation(ctx, sess, degradation, "provider stall") {
					step++
					continue
				}
			}
			if r.cfg.Compactor != nil && (r.cfg.Compactor.IsOverflow(sess) || llm.IsContextOverflow(err)) {
				if r.cb.OnCompactionStart != nil {
					r.cb.OnCompactionStart()
				}
				ok, compactErr := r.cfg.Compactor.FoldNow(ctx, sess)
				runBreakdown.Compaction += r.cfg.Compactor.LastPromptTokens
				if r.cb.OnCompactionDone != nil {
					r.cb.OnCompactionDone(ok, compactErr)
				}
				if compactErr == nil && ok {
					// Same epoch as the scheduled fold above: delivered
					// instructions become eligible again once their notes left
					// the transcript.
					r.instructions.Seen().Reset()
					if notice := r.syncToolWindow(sess); notice != "" {
						sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + notice})
					}
					for i := range sess.Runs {
						if sess.Runs[i].ID == runID {
							sess.Runs[i].Usage = runUsage
							sess.Runs[i].InputBreakdown = runBreakdown
							sess.Runs[i].RequestBreakdown = runRequests
							sess.Runs[i].UsageTrust = runTrust
							sess.Runs[i].ProviderHost = r.cfg.Model.BaseURL
						}
					}
					if saveErr := r.store.Save(sess); saveErr != nil {
						return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, saveErr)
					}
					continue
				}
			}
			status := sessionstore.RunFailed
			if ctx.Err() != nil {
				status = sessionstore.RunCanceled
			}
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(status, err)
		}

		if !budgetYielded {
			// Budget yield is the only sticky within-run tail; continuation and
			// corrective nudges are one-shot for the single turn that needed them,
			// otherwise every later tool result ends with a synthetic user turn
			// telling the model to keep going.
			r.setPromptTail()
		}
		if forceFinalResponse {
			calls = nil
			if llm.ContainsTextToolCall(content.String()) {
				content.Reset()
			} else if containsPseudoCall(content.String()) {
				stripped := stripPseudoNoise(content.String())
				content.Reset()
				content.WriteString(stripped)
			}
		}
		// Truncation is degradation, never completed work. A truncated
		// call is discarded whole (repairing its JSON would execute
		// partial arguments); truncated prose continues in-run; the
		// score folds context on repetition. Fold, never reset.
		if finishReason == "length" && ctx.Err() == nil {
			if len(calls) > 0 {
				degradation.note("truncated-tool-call", 2)
				if degradation.foldDue() {
					r.foldForDegradation(ctx, sess, degradation, "truncated tool calls")
				}
				if degradation.exhausted() {
					forceFinalResponse = true
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Your tool calls keep getting cut off because they are too long. Stop here and tell the user where things stand and what is left, in plain text."})
				} else {
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "That tool call was too long and got cut off, so nothing ran. Send a smaller one, splitting any large write or edit into pieces."})
				}
				step++
				continue
			}
			if strings.TrimSpace(content.String()) != "" && truncationContinuations < 2 {
				truncationContinuations++
				degradation.note("truncated-prose", 2)
				partial := stripPseudoNoise(content.String())
				if collapsed, ok := collapseRepeatedProse(partial); ok {
					partial = collapsed
				}
				sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleAssistant, Content: partial, Usage: usage})
				if saveErr := r.store.Save(sess); saveErr != nil {
					return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, saveErr)
				}
				if degradation.foldDue() {
					r.foldForDegradation(ctx, sess, degradation, "repeated truncation")
				}
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "That reply got cut off. Carry on from where it stopped without repeating what is already there, then finish the answer or make the next call."})
				step++
				continue
			}
			if strings.TrimSpace(content.String()) == "" && truncationContinuations < 2 {
				truncationContinuations++
				degradation.note("truncated-reasoning", 2)
				if degradation.foldDue() {
					r.foldForDegradation(ctx, sess, degradation, "truncated reasoning")
				}
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "That reply used up its space without reaching an answer or a tool call. Send one short tool call, or just the answer."})
				step++
				continue
			}
		}
		if len(calls) > 0 {
			// Structured calls do not erase degradation evidence: only
			// successful dispatched work decays the score. Resetting
			// here let alternating pseudo and structured turns loop
			// forever without reaching the fold.
			// The live malformity's commonest shape: one structured call
			// plus a screenful of pseudo-call text beside it. Healing
			// only ran with zero structured calls, so the pseudo text
			// persisted verbatim and poisoned every later turn. Strip
			// it from the live turn before first persist (cache-safe),
			// keep the structured calls, and tell the model once.
			if containsPseudoCall(content.String()) {
				stripped := stripPseudoNoise(content.String())
				content.Reset()
				content.WriteString(stripped)
				logger.Warn(fmt.Sprintf("run %s discarded pseudo-call text beside structured calls", r.cfg.SessionID))
				if degradation.note("pseudo-beside-structured", 2) {
					pendingDegradationFold = true
					pendingDegradationReason = "pseudo-call text beside structured calls"
				}
				if !budgetYielded {
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Some of those calls came through as plain text, so they did not run. If you still need any of them, send them again as proper tool calls."})
				}
			}
		}
		if len(calls) == 0 && !forceFinalResponse && containsPseudoCall(content.String()) {
			healed := false
			reissue := ""
			if rb, ok := parseRawBatchArray(content.String()); ok {
				// Raw run_batch array: validate every call, strip the
				// text cache-safe, and force one structured reissue.
				// Salvaged calls never execute directly, mutating or not.
				strippedBatch := stripPseudoNoise(stripRawBatch(content.String(), rb))
				content.Reset()
				content.WriteString(strippedBatch)
				if validated, invalid := r.validateRawBatch(rb); invalid == "" {
					reissue = rawBatchReissue(validated)
				} else {
					reissue = "Those calls came through as plain text, so none of them ran. Call " + invalid + " also needs fixing. Send the corrected calls again as one run_batch tool call."
				}
			} else if textCall, ok := llm.ParseTextToolCall(content.String()); ok {
				calls = []llm.StreamedToolCall{textCall}
				healed = true
			} else if s := salvagePseudoCall(content.String()); s.found {
				if !s.ambiguous {
					if validated, ok := r.validateSalvage(s); ok {
						calls = []llm.StreamedToolCall{validated.call}
						healed = true
					}
				}
				if !healed {
					// Several distinct calls, or one uncertain mutating
					// call: never execute from salvage, but do not lose
					// the work either. Validate every deduped call and
					// hand the payload back for one structured
					// run_batch reissue, like the raw-array path. A
					// generic re-ask here is what made the model repeat
					// the same screenful bigger.
					payloadBytes := 0
					for _, c := range s.calls {
						payloadBytes += len(c.Arguments)
					}
					if payloadBytes <= 96<<10 {
						if validated, invalid := r.validateRawBatch(rawBatch{calls: s.calls}); invalid == "" {
							reissue = rawBatchReissue(validated)
						} else {
							reissue = "Those calls came through as plain text, so none of them ran. Call " + invalid + " also needs fixing. Send one corrected tool call."
						}
					}
				}
			}
			// Strip pseudo noise from the live turn before its first
			// persist; cached history is never rewritten retroactively
			// (cache prefix), old noise leaves only at a fold epoch.
			stripped := stripPseudoNoise(content.String())
			content.Reset()
			content.WriteString(stripped)
			if healed {
				// A healed salvage is still malformity evidence; only
				// successful dispatched work decays it, and only a
				// successful fold clears the failure count.
				if degradation.note("pseudo-call-healed", 1) {
					pendingDegradationFold = true
					pendingDegradationReason = "repeated pseudo-call text"
				}
				content.Reset()
			} else {
				autoHealFailures++
				degradation.note("pseudo-call-unhealed", 2)
				if degradation.foldDue() && r.foldForDegradation(ctx, sess, degradation, "repeated pseudo-call text") {
					autoHealFailures = 0
				}
				if degradation.exhausted() || (r.cfg.Compactor == nil && autoHealFailures >= 3) {
					forceFinalResponse = true
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Your tool calls keep coming through as plain text instead of proper calls. Stop here and tell the user where things stand and what is left, in plain text."})
				} else if reissue != "" {
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: reissue})
				} else {
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "That call came through as plain text, so it did not run. Send it again as one short, proper tool call."})
				}
				step++
				continue
			}
		}
		// Unsigned reasoning gets the same live-turn cleanup as content:
		// pseudo calls and repetition persisted in reasoning poison
		// later turns exactly like content noise. Signed reasoning
		// details are provider state and stay byte-exact.
		if len(reasoningDetails) == 0 && reasoning.Len() > 0 {
			cleaned := reasoning.String()
			if containsPseudoCall(cleaned) {
				cleaned = stripPseudoNoise(cleaned)
				degradation.note("reasoning-pseudo-call", 2)
			}
			if collapsed, ok := collapseRepeatedProse(cleaned); ok {
				cleaned = collapsed
				degradation.note("reasoning-repetition", 2)
			}
			if cleaned != reasoning.String() {
				reasoning.Reset()
				reasoning.WriteString(cleaned)
			}
		}
		proseDegraded := false
		if collapsed, ok := collapseRepeatedProse(content.String()); ok {
			content.Reset()
			content.WriteString(collapsed)
			proseDegraded = true
			degradation.note("repeated-prose", 2)
			logger.Warn(fmt.Sprintf("run %s collapsed repeated prose lines before persist", r.cfg.SessionID))
		}
		if degradation.noteProse(content.String()) {
			proseDegraded = true
		}
		if proseDegraded && degradation.foldDue() {
			if len(calls) > 0 {
				pendingDegradationFold = true
				pendingDegradationReason = "repeated prose"
			} else if !forceFinalResponse && r.foldForDegradation(ctx, sess, degradation, "repeated prose") {
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "That reply started repeating itself, so the conversation has been summarised to make room. Pick the task back up from the summary and the recent messages, and give the next step or the answer once."})
				step++
				continue
			}
		}
		calls = dedupeCalls(calls)
		// This step is continuing work rather than answering, so anything it put on
		// the content channel was reasoning. Told before the calls are dispatched so
		// a consumer can correct its own state while the step is still in hand.
		//
		// Only when there ARE calls. Firing this unconditionally was firing it on the
		// final step too, where the content channel was carrying the answer and not
		// reasoning: the renderer folded the answer into a thought and released the
		// message the answer was streaming in, so the final publish had nothing to
		// edit and sent the same text as a second message. It only reproduced when the
		// last step also carried tool calls, which is why it looked intermittent.
		if len(calls) > 0 && r.cb.OnStepReasoningOnly != nil {
			r.cb.OnStepReasoningOnly()
		}
		calls = llm.EnsureToolCallIDs(calls, fmt.Sprintf("%s_%d", runID, step))
		calls = r.uniqueToolCallIDs(calls, sess)
		for i := range calls {
			if repaired, changed := llm.RepairToolArgumentsJSON(calls[i].Arguments); changed {
				calls[i].Arguments = repaired
			}
		}
		if len(calls) == 0 {
			answer := content.String()
			rescued := false
			if strings.TrimSpace(answer) == "" && finalContentRetryUsed && forceFinalResponse {
				if extracted, ok := llm.ExtractSingleArgValue(reasoning.String()); ok {
					answer = extracted
					rescued = true
				}
			}
			if strings.TrimSpace(answer) == "" {
				if !finalContentRetryUsed {
					// In a goal run an empty final is a dropped step, not an
					// answer: purely retry with tools still live so the goal
					// keeps moving, instead of forcing a text-only report that
					// ends the run and stalls the goal. Bounded so a model that
					// keeps emitting nothing still lands somewhere.
					if goalEmptyRetries < 3 && r.activeGoalRunning() {
						goalEmptyRetries++
						step++
						continue
					}
					finalContentRetryUsed = true
					forceFinalResponse = true
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "That last turn did not include an answer for the user. Give the answer now, in plain text, without tool calls."})
					step++
					continue
				}
				answer = r.emptyFinalFallback(sess, runID)
			}
			forcedFinal := forceFinalResponse
			forceFinalResponse = false
			if !forcedFinal {
				correctiveSignature, correctiveStreak = "", 0
			}
			messageReasoning := reasoning.String()
			if rescued {
				messageReasoning = ""
			}
			messageReasoningDetails := llm.MergeReasoningDetails(reasoningDetails)

			// The goal continuation decision is made before the answer is saved,
			// because the pause case has to travel with the answer the owner reads.
			//
			// Refusals sit ahead of continuation where continuing would spend without
			// progress or override a stop the harness itself enforced:
			//
			//   - forcedFinal / budgetYielded, where tool calls were disabled after
			//     repeated corrective failures, empty-content recovery, or budget yield;
			//     repeated corrective failures or budget yield; a goal-run empty
			//     final now purely retries with tools live before ever arming
			//     forcedFinal, so only the bounded leftover reaches here.
			//     Re-arming continuation after forbidding update_goal trapped
			//     failed tool calls in an autonomous loop;
			//   - plan mode, which touches no files by definition, so every
			//     continuation can only produce more plan text;
			//   - a question still holding its channel open, where the run is
			//     waiting on a human and continuing would answer with the model's
			//     own guess, the fabrication the question exists to prevent.
			//
			// The only ceiling is the continuation count. A token budget used to
			// sit here and paused goals at a fixed spend, which cut long coding
			// objectives mid-flight; a goal is a long-haul task and the owner
			// decides when it is done, not a counter.
			continueGoal := false
			continuationSummary := ""
			if !r.cfg.StopWhenIdle && !forcedFinal && !budgetYielded && goalContinuations < 100 {
				if goalStore, goalErr := goal.New(r.cfg.GoalDir); goalErr == nil {
					// The goal is the owner's one goal; this run continues it
					// wherever it was created, so no session id enters the key.
					if current, exists, loadErr := goalStore.Load(goal.SessionKey(r.cfg.SessionID)); loadErr == nil && exists && current.Status == goal.StatusActive && strings.TrimSpace(current.Objective) != "" {
						current.Iterations++
						switch {
						case r.cfg.PlanMode:
							// Producing a plan is not progress the loop can continue.
						case len(question.Default.Pending(r.cfg.SessionID)) > 0:
							// An open question means the run is waiting on the human.
						case goal.PacingVerdict(current) != "":
							// The goal's own pacing is spent: its deadline or its run
							// budget is gone. The model has reported for now, and the
							// facts the goal carries say stop, so the run ends on the
							// answer instead of grinding past them. The 100-count cap
							// below stays as the backstop for goals that carry no
							// pacing facts at all.
							logger.Warn(fmt.Sprintf("goal continuation stopped for %s: %s", r.cfg.SessionID, goal.PacingVerdict(current)))
						default:
							if _, saveErr := goalStore.Save(goal.SessionKey(r.cfg.SessionID), current); saveErr == nil {
								continueGoal = true
								continuationSummary = liveGoalSummary(current)
							}
						}
					}
				}
			}
			sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleAssistant, Content: answer, Reasoning: messageReasoning, ReasoningDetails: messageReasoningDetails, Usage: usage})
			if err := r.store.Save(sess); err != nil {
				return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
			}
			if continueGoal {
				goalContinuations++
				// State plus one instruction, and a marker: the turn is the harness
				// talking, not the operator, and the transcript should say so.
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: goalContinuationPrompt(continuationSummary)})
				step++
				continue
			}
			// A surface with no idle wake holds the turn open for the
			// background reports it spawned, then lets the model read
			// them and finish properly. Forced finals and budget yields
			// are exempt: the run was told to stop, and waiting would
			// spend past the stop.
			if r.cfg.WaitForBackgroundTasks && !forcedFinal && !budgetYielded {
				if taskTool := r.taskTool(); taskTool != nil && taskTool.InflightCount() > 0 {
					if err := r.waitForTaskReports(ctx, sess); err != nil {
						return Result{Final: answer, Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunCanceled, err)
					}
					step++
					continue
				}
			}
			if r.cb.OnDone != nil {
				r.cb.OnDone(answer)
			}
			return Result{Final: answer, Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunCompleted, nil)
		}

		assistant := sessionstore.Message{Role: llm.RoleAssistant, Content: content.String(), Reasoning: reasoning.String(), ReasoningDetails: llm.MergeReasoningDetails(reasoningDetails), Usage: usage, ToolCalls: make([]sessionstore.ToolCallRef, 0, len(calls))}
		for _, call := range calls {
			// Retained tool-call arguments pass the redaction table: a One
			// run's body is sent once and never stored (tool.RedactPersistedArgs).
			assistant.ToolCalls = append(assistant.ToolCalls, sessionstore.ToolCallRef{ID: call.ID, Name: call.Name, Args: tool.RedactToolCallArgsJSON(call.Name, call.Arguments), ThoughtSignature: call.ThoughtSignature})
		}
		sess.Messages = append(sess.Messages, assistant)
		// From here the assistant has declared its tool calls, so every exit has to
		// leave an answer for each one. Both failures below used to return with the
		// calls unanswered, and a request carrying a tool_call with no matching tool
		// result is rejected outright, so one lost turn made the session unusable
		// from the next one onward.
		if err := r.store.Save(sess); err != nil {
			r.recoverUnanswered(sess, runID, calls)
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
		}

		prepared, results, corrective, err := r.prepareTools(ctx, sess, runID, calls)
		if err != nil {
			r.recoverUnanswered(sess, runID, calls)
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
		}
		// Progress is any call dispatched this turn, including later
		// dependency waves. The corrective guard is evaluated after the
		// waves below, not here.
		dispatchedAny := len(prepared) > 0
		// Prepare-stage results are corrective, never execution failures:
		// rejected summaries, schema errors, unknown tools, plan-mode and
		// permission refusals all land here without the tool running. They
		// must not feed the thrash tracker, or two rejected bash summaries
		// on an expensive turn trip the two-strike breaker and roll back
		// real edits the run already made. Only dispatched operation
		// results below count toward same-error rollback, alongside the
		// six-unverified-edits path.
		// Dependency waves: dependents of a run_batch script prepare only
		// after their bound inputs land, so each wave waits, then the next
		// ready wave is prepared and dispatched in the same model turn.
		for {
			pending := make(map[string]struct{}, len(prepared))
			// The tool name is only known here, while the call is still in hand, and
			// the result arrives as a bare operation id. Without this the tally could
			// only count failures, never the denominator they are rates against.
			toolByCall := make(map[string]string, len(prepared))
			callByID := make(map[string]llm.StreamedToolCall, len(prepared))
			for _, item := range prepared {
				pending[item.call.ID] = struct{}{}
				toolByCall[item.call.ID] = item.tool.Name()
				callByID[item.call.ID] = llm.StreamedToolCall{Name: item.tool.Name(), Arguments: item.rawArgs}
			}
			timeout := time.NewTimer(toolTurnWait(prepared))
		waitResults:
			for len(pending) > 0 {
				select {
				case result := <-r.opMgr.Results():
					if _, ok := pending[result.OpID]; !ok {
						continue
					}
					delete(pending, result.OpID)
					// Every tool outcome reaches this point, so it is the one place the
					// tally can be complete: a call counted whatever happened to it, and
					// a failure filed under a class that separates a missing target from
					// a harness bug.
					if name := toolByCall[result.OpID]; name != "" {
						recordToolCall(name)
						// Read-only discovery and a failed call do not advance
						// the goal reminder; see goalSetupAfter. Everything still
						// counts for the tally and the thrash detector.
						if result.Error == "" && !tool.ReadOnly(name) {
							toolCalls++
						}
						if result.Error != "" {
							recordToolError(name, result.Error)
						}
					}
					// Annotated only on the model-facing path. persistResult keeps the
					// bare result in the session file, because that record is what the
					// tool actually returned and a later reader should not have to know
					// which memories happened to be in the store at the time, or which
					// of the project's own rules had fired by then.
					//
					// The order of the two note calls is fixed and not cosmetic:
					// This line runs BEFORE persistResult, on purpose. The note is
					// rendered from the result that just arrived, not from the session
					// record, and rendering after the persist would read an operation
					// row whose Status and Error had already been rewritten from this
					// same event - two answers to "did this fail" taken a few lines
					// apart. The goal close rides the same sum for the same reason.
					//
					// The goal reminder is keyed to the run's tool-call count rather
					// than to the result itself: it is the count crossing the line
					// that makes the task multi-step, and this is the result the
					// model reads next.
					// The skill recommendation rides the same sum as the other
					// notes: create_goal arms the matcher (a fresh slot per goal,
					// latest wins) and pays no latency for it, and the next tool
					// result - any tool but create_goal itself - carries the
					// match, once, as a tail append on the model-facing text.
					skillNote := ""
					if toolByCall[result.OpID] == "goal" {
						if result.Error == "" {
							if objective := goalObjective(sess, result.OpID); objective != "" {
								slot := newSkillRecSlot()
								slot.spawn(objective)
								skillRec = slot
							}
						}
					} else if skillRec != nil {
						skillNote = skillRec.take()
					}
					// The failure signature the stall detector compares is the
					// command plus the error: the bare error is "exit status 1",
					// which collapsed unrelated failures onto one streak.
					thrashErr := result.Error
					if thrashErr != "" && strings.EqualFold(toolByCall[result.OpID], "bash") {
						if cmd := bashCommand(sess, result.OpID); cmd != "" {
							thrashErr = cmd + "\n" + thrashErr
						}
					}
					// Credential redaction is a warning, never a rollback:
					// the filter scrubbing a value out of the result (or
					// out of the call that made the edit) must not put
					// edits back. The note tells the model to notify the
					// user the credentials were redacted.
					credentialRedacted := result.Redacted || redact.HasMarker(result.Output) || redact.HasMarker(result.Error)
					if !credentialRedacted {
						if call, ok := callByID[result.OpID]; ok && redact.SecretsInText(call.Arguments) != call.Arguments {
							credentialRedacted = true
						}
					}
					if credentialRedacted {
						logger.Warn("credentials redacted in tool result; edits preserved, no rollback")
					}
					observeNote, tripped := thrash.observe(toolByCall[result.OpID], thrashErr, r.editedPaths(sess, result.OpID, result.Status), expensiveTurn(sess), credentialRedacted)
					if tripped && !credentialRedacted {
						observeNote = appendThrashRollback(r.cfg.SessionID, observeNote)
						if degradation.note("thrash-trip", 2) {
							pendingDegradationFold = true
							pendingDegradationReason = "repeated tool failure"
						}
					}
					pacingNote := ""
					if result.Error == "" {
						degradation.progress()
						if call, ok := callByID[result.OpID]; ok {
							note, due := degradation.noteSuccessfulCall(call)
							pacingNote = note
							if due {
								pendingDegradationFold = true
								pendingDegradationReason = "identical successful call repeated"
							}
						}
					}
					baseResult := r.resultText(sess, runID, result)
					results[result.OpID] = baseResult + r.instructionNote(sess, result) + r.goalCloseNote(sess, result, step) + r.goalSetupNote(sess, result, toolCalls) + observeNote + skillNote + pacingNote
					if err := r.persistResult(sess, runID, result, baseResult); err != nil {
						return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
					}
					r.recordGoalNotes(sess, result)
					r.noteFileMutation(sess, result)
					if result.Error == "" && toolByCall[result.OpID] == "read" {
						r.recordNoteOpen(sess, result.OpID)
					}
					r.notifyToolDone(sess, result)
				case <-ctx.Done():
					r.opMgr.CancelAll()
					var unknownIDs []string
					for id := range pending {
						results[id] = "Error: that was cancelled before it finished, so nothing was recorded."
						marked, err := r.markUnknown(sess, id, ctx.Err())
						if err != nil {
							return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
						}
						if marked {
							unknownIDs = append(unknownIDs, id)
						}
					}
					if len(unknownIDs) > 0 {
						if err := r.store.Save(sess); err != nil {
							return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
						}
						for _, id := range unknownIDs {
							r.reportUnknown(sess, runID, id, ctx.Err())
						}
					}
					r.aggregateBatches(sess, prepared, results)
					r.appendResults(sess, calls, results)
					if saveErr := r.store.Save(sess); saveErr != nil {
						return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, saveErr)
					}
					return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunCanceled, ctx.Err())
				case <-timeout.C:
					// A timeout is not the end of the run. The calls are marked
					// unknown, the batch ends, and the results the model reads on
					// the next request carry the timeout error, so it decides
					// whether to retry or move on. Ending the run here used to
					// drop the conversation mid-task instead of notifying it.
					r.opMgr.CancelAll()
					var unknownIDs []string
					for id := range pending {
						results[id] = "Error: that timed out, so it is unclear whether it took effect. Check before trying again."
						marked, err := r.markUnknown(sess, id, fmt.Errorf("operation timeout"))
						if err != nil {
							return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
						}
						if marked {
							unknownIDs = append(unknownIDs, id)
						}
					}
					if len(unknownIDs) > 0 {
						if err := r.store.Save(sess); err != nil {
							return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
						}
						for _, id := range unknownIDs {
							r.reportUnknown(sess, runID, id, fmt.Errorf("operation timeout"))
						}
					}
					break waitResults
				}
			}
			if !timeout.Stop() {
				select {
				case <-timeout.C:
				default:
				}
			}
			next, waveCorrective, err := r.prepareDeferredBatches(ctx, sess, runID, results)
			if err != nil {
				r.recoverUnanswered(sess, runID, calls)
				return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
			}
			corrective = mergeCorrectiveSignatures(corrective, waveCorrective)
			if len(next) > 0 {
				dispatchedAny = true
			}
			if len(next) == 0 {
				break
			}
			prepared = next
		}
		// A corrective prepare error repairs inside the run and scores
		// cumulatively: alternating errors used to route around the
		// exact-same-error guard forever. Successful dispatched work
		// decays the score. At the threshold the context folds first;
		// a forced final only follows bounded fold attempts spent.
		if corrective == "" || dispatchedAny {
			correctiveSignature, correctiveStreak = "", 0
		} else {
			if corrective == correctiveSignature {
				correctiveStreak++
			} else {
				correctiveSignature, correctiveStreak = corrective, 1
			}
			if degradation.note("corrective", 1) || correctiveStreak >= 2 {
				// Same zero-progress error twice also tries the fold
				// first, before any forced final.
				pendingDegradationFold = true
				pendingDegradationReason = "repeated corrective errors"
			}
		}
		r.aggregateBatches(sess, prepared, results)
		r.appendResults(sess, calls, results)
		if err := r.store.Save(sess); err != nil {
			return Result{Usage: runUsage, Cost: runCost, PricingStatus: pricingStatus}, finish(sessionstore.RunFailed, err)
		}
		if pendingDegradationFold {
			pendingDegradationFold = false
			reason := pendingDegradationReason
			pendingDegradationReason = ""
			if r.foldForDegradation(ctx, sess, degradation, reason) {
				autoHealFailures = 0
				correctiveSignature, correctiveStreak = "", 0
				if !budgetYielded {
					r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "The conversation has been summarised to make room because the recent replies were going in circles. Pick the task back up from the summary and the recent messages, and do not redo work that is already recorded."})
				}
			} else if degradation.exhausted() || correctiveStreak >= 2 || (r.cfg.Compactor == nil && correctiveStreak >= 4) {
				forceFinalResponse = true
				r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "The replies kept going wrong even after summarising to make room. Stop here and tell the user where things stand, what is done, and what is left, in plain text."})
			}
		}
		step++
	}
}

// backgroundStateWords turns a task state into plain words for the note
// the model reads.
func backgroundStateWords(state string) string {
	switch state {
	case "completed", "done", "finished":
		return "finished"
	case "failed", "error":
		return "failed"
	case "cancelled", "canceled", "stopped":
		return "was stopped"
	default:
		return state
	}
}

// handleInbox drains every event waiting in the run's inbox.
//
// A steer event is the user talking into a live run: the text becomes a real
// user message appended after the tool results this step just saved, so the
// next request carries it and the model folds it into what it does next. That
// is the boundary the surfaces inject at - after a result, before the next
// call - and not a queue the run finishes before it reads. Every pending
// event is taken, so a burst of steers lands as separate turns in one pass.
// handleInbox returns how many background task reports it appended, so a
// run waiting on children can tell delivery from silence.
func (r *Runner) handleInbox(ctx context.Context, sess *sessionstore.Session) (int, error) {
	reports := 0
	if r.cfg.Inbox == nil {
		return 0, nil
	}
	// A burst drains into one save: task reports and steers append
	// their messages first, the session persists once, and the
	// callbacks fire after the save in arrival order, so a callback
	// never announces a message a crash would lose.
	var callbacks []func()
	dirty := false
	flush := func() error {
		if !dirty {
			return nil
		}
		dirty = false
		if err := r.store.Save(sess); err != nil {
			return err
		}
		for _, cb := range callbacks {
			cb()
		}
		callbacks = nil
		return nil
	}
	for {
		select {
		case sub, ok := <-r.cfg.Inbox.Output():
			if !ok {
				// out is closed (the inbox context is done): nothing more
				// will ever arrive, and a one-value receive here would spin
				// on zero submissions forever.
				if err := flush(); err != nil {
					return reports, err
				}
				return reports, nil
			}
			if sub.Kind == inbox.KindTaskResult {
				var payload inbox.TaskReport
				_ = json.Unmarshal(sub.Payload, &payload)
				report := strings.TrimSpace(payload.Final)
				if report == "" {
					continue
				}
				// Prefixed as a synthetic turn: this is the harness relaying a
				// child's report, not the person speaking, and compaction's
				// user-message handling must not pin it as instructions.
				note := fmt.Sprintf("[system note] Background work you started (%s) %s. Its report:\n%s", payload.Kind, backgroundStateWords(string(payload.State)), report)
				sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: note})
				dirty = true
				reports++
				if r.cb.OnTaskResult != nil {
					taskID, kind, state := payload.TaskID, payload.Kind, payload.State
					callbacks = append(callbacks, func() { r.cb.OnTaskResult(taskID, kind, state) })
				}
				continue
			}
			if sub.Kind == inbox.KindSteer {
				var payload struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(sub.Payload, &payload)
				text := strings.TrimSpace(payload.Text)
				if text == "" {
					continue
				}
				sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: text})
				dirty = true
				if r.cb.OnSteerPrompt != nil {
					callbacks = append(callbacks, func() { r.cb.OnSteerPrompt(text) })
				}
				continue
			}
			if err := handleInboxEvent(sub, nil, nil, &r.cfg, r.cb); err != nil {
				if flushErr := flush(); flushErr != nil {
					return reports, flushErr
				}
				return reports, err
			}
		default:
			if err := flush(); err != nil {
				return reports, err
			}
			return reports, nil
		}
	}
}

// toolDefs returns the declarations this request sends.
//
// Inside a window it serves the frozen snapshot, not the live registry: the
// tools array is part of the cached prefix, so a registry change mid-window
// would otherwise be paid for on every subsequent request. A session with no
// window yet (or one written by an older build) gets the live set, which is
// also what the first run of a window records.
func (r *Runner) toolDefs(sess *sessionstore.Session) []llm.ToolDef {
	if r.reg == nil {
		return nil
	}
	// Frozen window first: building the live catalogue (registry sort,
	// fresh schema maps, a deep copy per schema) only to discard it for
	// the frozen snapshot was per-step work with no reader.
	var declarations []sessionstore.ToolDeclaration
	if sess != nil && sess.ToolWindow != nil && sess.ToolWindow.Epoch == sess.PrefixRewrites &&
		sess.ToolWindow.Generation == r.cfg.ToolWindowGeneration {
		declarations = sess.ToolWindow.Declarations
		healSummaryAliasDeclarations(declarations)
	} else {
		declarations = currentToolDeclarations(r.reg, r.cfg.ToolSummaries)
	}
	definitions := make([]llm.ToolDef, 0, len(declarations)+1)
	for _, d := range declarations {
		definitions = append(definitions, llm.ToolDef{Name: d.Name, Description: d.Description, Parameters: d.Parameters})
	}
	// The batch envelope is part of the catalogue the model reads, so
	// new windows freeze it with the registry declarations. A legacy
	// window written before that has no run_batch declaration; append
	// the live envelope until the next fold freezes it.
	hasBatch := false
	for _, d := range definitions {
		if d.Name == "run_batch" {
			hasBatch = true
			break
		}
	}
	if !hasBatch {
		definitions = append(definitions, runBatchDefinitionFor(r.cfg.ToolSummaries))
	}
	return definitions
}

// currentToolDeclarations reads the registry once, in its offered order.
//
// Offered, not All: a tool kept registered so old history can still execute it
// must not appear in the catalogue, because showing the model both shapes
// teaches it the one that caused the problem.
func currentToolDeclarations(reg *tool.Registry, summaries bool) []sessionstore.ToolDeclaration {
	if reg == nil {
		return nil
	}
	items := reg.Offered()
	declarations := make([]sessionstore.ToolDeclaration, 0, len(items))
	for _, item := range items {
		params := item.Schema()
		if summaries {
			params = injectSummaryProperty(item.Name(), params)
		}
		declarations = append(declarations, sessionstore.ToolDeclaration{Name: item.Name(), Description: item.Description(), Parameters: params})
	}
	batch := runBatchDefinitionFor(summaries)
	declarations = append(declarations, sessionstore.ToolDeclaration{Name: batch.Name, Description: batch.Description, Parameters: batch.Parameters})
	return declarations
}

// Summary exemption is declared per tool in the classification table
// (tool.SummaryRequired): silent tools render nothing, and question/goal
// keep their bespoke chat lines.

const summaryPropertyDescription = "Short plain-English label for the user, under 90 characters: what this step is for. No commands, paths, or code."

// schemaDeclaresSummary reports whether a tool's own schema already owns a
// summary property (an MCP server tool can). Injection skips those and the
// strip must not eat their real argument.
func schemaDeclaresSummary(schema map[string]any) bool {
	props, _ := schema["properties"].(map[string]any)
	_, ok := props["summary"]
	return ok
}

// schemaDeclaresProperty reports whether a tool's own schema owns a
// property of this name, so alias handling never eats a real argument.
func schemaDeclaresProperty(schema map[string]any, name string) bool {
	props, _ := schema["properties"].(map[string]any)
	_, ok := props[name]
	return ok
}

// healSummaryAliasDeclaration repairs a frozen declaration whose injected
// summary property was renamed to "memory" by the storage key migration:
// the exposed schema showed memory while the gate required summary, so a
// model following the schema could never satisfy it. Only the injected
// shape is healed (no summary property, a memory property carrying the
// summary description or a required list still naming summary); a tool
// that genuinely declares memory keeps it.
func healSummaryAliasDeclaration(params map[string]any) {
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		return
	}
	if _, ok := props["summary"]; ok {
		return
	}
	memory, ok := props["memory"]
	if !ok {
		return
	}
	injected := false
	if prop, ok := memory.(map[string]any); ok {
		if desc, _ := prop["description"].(string); desc == summaryPropertyDescription || strings.HasPrefix(desc, "Required first") {
			injected = true
		}
	}
	switch required := params["required"].(type) {
	case []any:
		for _, r := range required {
			if r == "summary" {
				injected = true
			}
		}
	case []string:
		for _, r := range required {
			if r == "summary" {
				injected = true
			}
		}
	}
	if !injected {
		return
	}
	props["summary"] = memory
	delete(props, "memory")
	switch required := params["required"].(type) {
	case []any:
		for i, r := range required {
			if r == "memory" {
				required[i] = "summary"
			}
		}
	case []string:
		for i, r := range required {
			if r == "memory" {
				required[i] = "summary"
			}
		}
	}
}

// healSummaryAliasDeclarations heals every declaration in a frozen window
// in place, so the repaired schema is what gets exposed and persisted.
func healSummaryAliasDeclarations(declarations []sessionstore.ToolDeclaration) {
	for _, d := range declarations {
		healSummaryAliasDeclaration(d.Parameters)
	}
}

func deepCopySchema(schema map[string]any) map[string]any {
	raw, err := json.Marshal(schema)
	if err != nil {
		return schema
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return schema
	}
	return out
}

// injectSummaryProperty adds the required summary field to a deep copy of
// the schema. No maxLength: Gemini rejects unsupported keywords, so the
// 90-rune cap is enforced harness-side at extraction.
func injectSummaryProperty(name string, schema map[string]any) map[string]any {
	if !tool.SummaryRequired(name) || schemaDeclaresSummary(schema) {
		return schema
	}
	out := deepCopySchema(schema)
	props, _ := out["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		out["properties"] = props
	}
	props["summary"] = map[string]any{"type": "string", "description": summaryPropertyDescription}
	// Summary is required and first in required: the model-written label is
	// the product surface, and GPT-family models comply best when it leads
	// the schema instead of trailing it. Missing summary gets one repair
	// retry before any server-derived fallback.
	required := []any{"summary"}
	switch raw := out["required"].(type) {
	case []string:
		for _, r := range raw {
			if r != "summary" {
				required = append(required, r)
			}
		}
	case []any:
		for _, r := range raw {
			if r != "summary" {
				required = append(required, r)
			}
		}
	}
	out["required"] = required
	return out
}

// stripSummaryProperty removes the injected field for deviation comparison,
// so a summary-only delta never announces every tool as changed.
func stripSummaryProperty(schema map[string]any) map[string]any {
	out := deepCopySchema(schema)
	if props, ok := out["properties"].(map[string]any); ok {
		delete(props, "summary")
		// run_batch carries its summary inside calls[].items.
		if calls, ok := props["calls"].(map[string]any); ok {
			if items, ok := calls["items"].(map[string]any); ok {
				if itemProps, ok := items["properties"].(map[string]any); ok {
					delete(itemProps, "summary")
				}
				if required, ok := items["required"].([]any); ok {
					kept := required[:0]
					for _, r := range required {
						if r != "summary" {
							kept = append(kept, r)
						}
					}
					items["required"] = kept
				}
			}
		}
	}
	switch raw := out["required"].(type) {
	case []string:
		kept := raw[:0]
		for _, r := range raw {
			if r != "summary" {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(out, "required")
		} else {
			out["required"] = kept
		}
	case []any:
		kept := raw[:0]
		for _, r := range raw {
			if r != "summary" {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(out, "required")
		} else {
			out["required"] = kept
		}
	}
	return out
}

var summaryOmissions atomic.Int64

var genericSummaries = map[string]bool{
	"running tool": true, "run tool": true, "doing a task": true,
	"working": true, "processing": true, "executing": true,
	"running command": true, "using tool": true, "tool call": true,
}

// normalizeToolSummary collapses a model-written summary to one line.
func normalizeToolSummary(raw any) string {
	text, _ := raw.(string)
	text = strings.Join(strings.Fields(text), " ")
	return strings.Trim(text, "\"'")
}

// naturalSlashToken reports whether a slash joins words in ordinary
// prose rather than naming a path: I/O, input/output, read/write,
// TCP/IP. A path has more structure than one slash between plain
// words or short acronyms, and the filename check below still
// catches the runner.go tail of a path-shaped summary.
func naturalSlashToken(tok string) bool {
	parts := strings.Split(tok, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	switch strings.ToLower(tok) {
	case "i/o", "input/output", "read/write", "load/store",
		"client/server", "request/response", "yes/no", "and/or",
		"true/false", "before/after", "old/new", "push/pull",
		"send/receive", "open/close", "start/stop",
		"success/failure", "pass/fail":
		return true
	}
	// Short acronym pairs are prose too: TCP/IP, HTTP/HTTPS, CPU/GPU.
	for _, part := range parts {
		if len(part) > 5 {
			return false
		}
		for _, r := range part {
			if (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
				return false
			}
		}
	}
	return true
}

// summaryProblem reports why a summary is not plain natural language, or
// "" when it is usable. GPT-family models kept copying the call itself
// into the field ("running export XDG_CONFIG_HOME=/path; ...",
// "editing /path/main.rs"), which reads as raw machinery, not a label
// for the user. Commands, paths, code, flags, assignments and tool
// names are rejected so the repair retry can ask for a rewrite.
func summaryProblem(toolName, text string) string {
	if len([]rune(text)) < 3 {
		return "the label is missing or too short"
	}
	lower := strings.ToLower(text)
	if genericSummaries[lower] || strings.EqualFold(text, toolName) ||
		strings.EqualFold(text, strings.ReplaceAll(toolName, "_", " ")) {
		return "the label is too general, or it is just the tool name"
	}
	fields := strings.Fields(text)
	first := strings.ToLower(strings.Trim(fields[0], ".,:;"))
	rawStarters := map[string]bool{
		"bash": true, "edit_line": true, "batch_edit_file": true, "webfetch": true,
		"websearch": true, "subagent": true, "mcp_use": true,
		"export": true, "cd": true, "ls": true, "cat": true, "grep": true,
		"rg": true, "git": true, "go": true, "cargo": true, "npm": true,
		"curl": true, "sudo": true, "env": true, "mkdir": true, "rm": true,
		"cp": true, "mv": true, "python": true, "python3": true, "node": true,
	}
	if rawStarters[first] {
		return "the label starts like a command or tool name"
	}
	// Running, editing, reading and the like are ordinary words when what
	// follows is plain ("Running the tests", "Editing the config"). They
	// only read as machinery when the next word is a command or tool name
	// ("Running bash", "Editing main.rs" is caught by the file-name check).
	if (first == "running" || first == "editing" || first == "executing" || first == "using" ||
		first == "read" || first == "write" || first == "edit") && len(fields) > 1 {
		second := strings.ToLower(strings.Trim(fields[1], ".,:;"))
		if rawStarters[second] || second == "command" || second == "tool" {
			return "the label starts like a command or tool name"
		}
	}
	if strings.ContainsAny(text, ";|<>`$\\{}[]()") ||
		strings.Contains(text, "&&") || strings.Contains(text, "||") ||
		strings.Contains(text, "=>") || strings.Contains(text, "::") ||
		strings.Contains(text, "://") {
		return "the label contains shell syntax or code"
	}
	for _, token := range fields {
		tok := strings.Trim(token, ".,:;!?\"'")
		if (strings.Contains(tok, "/") && !naturalSlashToken(tok)) || strings.HasPrefix(tok, "~") {
			return "the label contains a file path"
		}
		if strings.Contains(tok, "_") || strings.Contains(tok, "=") {
			return "the label contains a code identifier or assignment"
		}
		if len(tok) > 1 && strings.HasPrefix(tok, "-") {
			return "the label contains a command flag"
		}
		if i := strings.LastIndex(tok, "."); i > 0 && i < len(tok)-1 {
			ext := tok[i+1:]
			if len(ext) <= 5 && strings.Trim(ext, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == "" &&
				strings.Trim(tok[:i], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") == "" {
				return "the label contains a file name or code"
			}
		}
		for i := 1; i < len(tok); i++ {
			if tok[i-1] >= 'a' && tok[i-1] <= 'z' && tok[i] >= 'A' && tok[i] <= 'Z' {
				return "the label contains a code identifier"
			}
		}
	}
	return ""
}

// extractToolSummary pulls the model-written summary out of args and deletes
// it, so validation, Translate, permission prompts and MCP forwarding never
// see it. A tool whose own schema declares summary keeps its real argument.
// Anything missing or not natural language returns the natural
// server-derived label; a cosmetic field never costs an error turn.
func extractToolSummary(toolName string, schema map[string]any, args map[string]any) string {
	if schemaDeclaresSummary(schema) {
		return ""
	}
	raw, present := summaryArg(schema, args)
	delete(args, "summary")
	if !schemaDeclaresProperty(schema, "memory") {
		// The stale alias a corrupted frozen schema exposed: consumed
		// here so validation and forwarding never see it.
		delete(args, "memory")
	}
	text := normalizeToolSummary(raw)
	if !present || summaryProblem(toolName, text) != "" {
		if tool.SummaryRequired(toolName) {
			n := summaryOmissions.Add(1)
			logger.Info(fmt.Sprintf("tool summary omitted or not natural language for %s after repair retries, server-derived label used (total %d)", toolName, n))
			return deriveToolSummary(toolName, args)
		}
		return ""
	}
	if runes := []rune(text); len(runes) > 90 {
		text = strings.TrimSpace(string(runes[:90]))
	}
	return redact.SecretsInText(text)
}

// summaryArg reads the model-written summary, accepting the stale
// "memory" alias a corrupted frozen declaration exposed, unless the
// tool's own schema declares memory as a real argument. The canonical
// field wins when both arrive.
func summaryArg(schema map[string]any, args map[string]any) (any, bool) {
	if raw, present := args["summary"]; present {
		return raw, true
	}
	if schemaDeclaresProperty(schema, "memory") {
		return nil, false
	}
	raw, present := args["memory"]
	return raw, present
}

// toolSummaryProblem reports why args carry no usable natural-language
// summary, mirroring extractToolSummary's rules without consuming it.
func toolSummaryProblem(toolName string, schema map[string]any, args map[string]any) string {
	raw, _ := summaryArg(schema, args)
	return summaryProblem(toolName, normalizeToolSummary(raw))
}

func validToolSummary(toolName string, schema map[string]any, args map[string]any) bool {
	return toolSummaryProblem(toolName, schema, args) == ""
}

// summaryFileWords turns a path into plain words for a derived label:
// the stem only, never the path or extension ("main.rs" becomes
// "the main file", "runner.go" becomes "the runner file").
func summaryFileWords(path string) string {
	base := filepath.Base(strings.TrimSpace(path))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	stem = strings.NewReplacer("-", " ", "_", " ").Replace(stem)
	var words []string
	for _, w := range strings.Fields(stem) {
		w = strings.Trim(w, "0123456789")
		if w != "" {
			words = append(words, strings.ToLower(w))
		}
		if len(words) == 3 {
			break
		}
	}
	if len(words) == 0 {
		return "the file"
	}
	if words[0] == "readme" {
		return "the project guide"
	}
	return "the " + strings.Join(words, " ") + " file"
}

// deriveToolSummary builds the user-facing label server-side when the
// model summary is missing or not natural language. Plain words only:
// never the raw command, path, query payload, or tool name. The old
// verb-plus-argument shape produced exactly the raw lines users saw
// ("Running export XDG_CONFIG_HOME=...", "Editing /path/main.rs").
func deriveToolSummary(toolName string, args map[string]any) string {
	str := func(key string) string {
		value, _ := args[key].(string)
		return strings.Join(strings.Fields(value), " ")
	}
	// A safe argument makes the fallback specific instead of filler. It is
	// only borrowed when it already reads as plain words, so a query or
	// caption carrying a path, code, or a secret-shaped token never rides
	// into the label.
	safe := func(text string) string {
		text = strings.Join(strings.Fields(text), " ")
		if text == "" || len([]rune(text)) > 64 || summaryProblem(toolName, text) != "" {
			return ""
		}
		return redact.SecretsInText(text)
	}
	switch toolName {
	case "bash":
		cmd := strings.ToLower(str("command"))
		switch {
		case strings.Contains(cmd, "go test"), strings.Contains(cmd, "cargo test"),
			strings.Contains(cmd, "pytest"), strings.Contains(cmd, "npm test"),
			strings.Contains(cmd, "bun test"):
			return "Seeing whether the change works"
		case strings.Contains(cmd, "go build"), strings.Contains(cmd, "cargo build"),
			strings.Contains(cmd, "npm run build"), strings.Contains(cmd, "make "):
			return "Building the project"
		case strings.HasPrefix(cmd, "git status"), strings.HasPrefix(cmd, "git diff"),
			strings.HasPrefix(cmd, "git log"), strings.HasPrefix(cmd, "git show"):
			return "Checking where the repository stands"
		case strings.HasPrefix(cmd, "git commit"):
			return "Saving this work"
		case strings.HasPrefix(cmd, "git push"):
			return "Publishing the latest work"
		case strings.HasPrefix(cmd, "cd "), strings.HasPrefix(cmd, "export "),
			strings.Contains(cmd, "xdg_config_home"), strings.HasPrefix(cmd, "env "):
			return "Getting the workspace ready"
		case strings.HasPrefix(cmd, "ls"), strings.HasPrefix(cmd, "find "),
			strings.HasPrefix(cmd, "rg "), strings.HasPrefix(cmd, "grep "),
			strings.HasPrefix(cmd, "cat "), strings.HasPrefix(cmd, "head "),
			strings.HasPrefix(cmd, "tail "):
			return "Looking through the files"
		case strings.HasPrefix(cmd, "curl "), strings.HasPrefix(cmd, "wget "):
			return "Checking the remote service"
		case strings.HasPrefix(cmd, "mkdir"), strings.HasPrefix(cmd, "cp "),
			strings.HasPrefix(cmd, "mv "), strings.HasPrefix(cmd, "rm "):
			return "Organizing the files"
		default:
			return "Working on it"
		}
	case "read":
		if path := str("path"); path != "" {
			return "Reading " + summaryFileWords(path)
		}
		if path := str("file_path"); path != "" {
			return "Reading " + summaryFileWords(path)
		}
		return "Reading the file"
	case "write":
		if path := str("path"); path != "" {
			return "Writing " + summaryFileWords(path)
		}
		return "Writing the file"
	case "edit", "edit_line", "batch_edit_file":
		if path := str("path"); path != "" {
			return "Updating " + summaryFileWords(path)
		}
		if path := str("file_path"); path != "" {
			return "Updating " + summaryFileWords(path)
		}
		return "Updating the file"
	case "webfetch":
		return "Reading a web page"
	case "websearch":
		if query := safe(str("query")); query != "" {
			return "Searching the web for " + query
		}
		return "Searching the web"
	case "recall":
		return "Looking that up in memory"
	case "forget":
		return "Forgetting that, as asked"
	case "subagent":
		if label := safe(str("description")); label != "" {
			return "Handing off: " + label
		}
		return "Handing work off in the background"
	case "research":
		return "Researching the question"
	case "send_media":
		if caption := safe(str("caption")); caption != "" {
			return "Sending: " + caption
		}
		return "Sending the file"
	case "mcp_use":
		return "Using a connected tool"
	case "one":
		return "Using a connected app"
	case "question":
		return "Asking a question"
	case "goal":
		return "Updating the goal"
	case "schedule":
		return "Setting up the follow-up"
	case "list_secrets":
		return "Checking stored secret names"
	case "run_batch":
		return "Running a few steps together"
	case "tg_react":
		return "Reacting"
	default:
		return "Working on it"
	}
}

// syncToolWindow freezes the declarations for this epoch and reports the
// deviation the model has not been told about yet.
//
// Called once per run, after the session is loaded. A missing snapshot (first
// run, or the first after a fold, which bumps PrefixRewrites) is the baseline
// and is built silently. Within the window the registry may drift; the request
// keeps declaring the snapshot and the drift is appended as one note.
func (r *Runner) syncToolWindow(sess *sessionstore.Session) string {
	if r.reg == nil || sess == nil {
		return ""
	}
	current := currentToolDeclarations(r.reg, r.cfg.ToolSummaries)
	if sess.ToolWindow == nil || sess.ToolWindow.Epoch != sess.PrefixRewrites ||
		sess.ToolWindow.Generation != r.cfg.ToolWindowGeneration {
		// A generation mismatch means Dev Mode flipped since this window
		// froze: rebuild silently once so the summary field matches the
		// new mode, then freeze again. Nothing else unfreezes a window.
		sess.ToolWindow = &sessionstore.ToolWindow{
			Epoch: sess.PrefixRewrites, Generation: r.cfg.ToolWindowGeneration,
			Declarations: current,
		}
		return ""
	}
	healSummaryAliasDeclarations(sess.ToolWindow.Declarations)
	notice := toolWindowDeviation(sess.ToolWindow.Declarations, current)
	if notice == "" {
		sess.ToolWindow.Notice = ""
		return ""
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(notice)))
	if sess.ToolWindow.Notice == digest {
		return ""
	}
	sess.ToolWindow.Notice = digest
	return notice
}

// toolWindowDeviation states the whole difference between the frozen and live
// declarations in one line, or "" when they agree.
func toolWindowDeviation(frozen, current []sessionstore.ToolDeclaration) string {
	frozenByName := make(map[string]sessionstore.ToolDeclaration, len(frozen))
	for _, d := range frozen {
		frozenByName[d.Name] = d
	}
	currentByName := make(map[string]sessionstore.ToolDeclaration, len(current))
	for _, d := range current {
		currentByName[d.Name] = d
	}
	var added, removed, changed []string
	for _, d := range current {
		old, ok := frozenByName[d.Name]
		switch {
		case !ok:
			added = append(added, d.Name)
		case !sameDeclaration(old, d):
			changed = append(changed, d.Name)
		}
	}
	for _, d := range frozen {
		if _, ok := currentByName[d.Name]; !ok {
			removed = append(removed, d.Name)
		}
	}
	if len(added) == 0 && len(removed) == 0 && len(changed) == 0 {
		return ""
	}
	parts := make([]string, 0, 3)
	if len(added) > 0 {
		parts = append(parts, "new tools you can now call: "+strings.Join(added, ", "))
	}
	if len(removed) > 0 {
		parts = append(parts, "tools that are no longer available: "+strings.Join(removed, ", "))
	}
	if len(changed) > 0 {
		parts = append(parts, "tools that changed, so check what they take before calling them: "+strings.Join(changed, ", "))
	}
	return "The tools available to you have changed. " + strings.Join(parts, "; ") + "."
}

// declaredInWindow reports whether a frozen declaration still names the tool,
// which is what tells a removed tool apart from one that never existed.
func (r *Runner) declaredInWindow(sess *sessionstore.Session, name string) bool {
	if sess == nil || sess.ToolWindow == nil {
		return false
	}
	for _, d := range sess.ToolWindow.Declarations {
		if d.Name == name {
			return true
		}
	}
	return false
}

func sameDeclaration(a, b sessionstore.ToolDeclaration) bool {
	if a.Description != b.Description {
		return false
	}
	ab, _ := json.Marshal(stripSummaryProperty(a.Parameters))
	bb, _ := json.Marshal(stripSummaryProperty(b.Parameters))
	return string(ab) == string(bb)
}

func (r *Runner) uniqueToolCallIDs(calls []llm.StreamedToolCall, sess *sessionstore.Session) []llm.StreamedToolCall {
	// Running set: ids from messages already scanned stay known, and
	// only appended messages are folded in. A fold (PrefixRewrites
	// moves), a different session, or a transcript that shrank
	// rebuilds from scratch.
	if r.usedCallIDs == nil || r.usedCallSess != sess.ID || r.usedCallEpoch != sess.PrefixRewrites || r.usedCallCount > len(sess.Messages) {
		r.usedCallIDs = make(map[string]struct{})
		r.usedCallCount = 0
		r.usedCallEpoch = sess.PrefixRewrites
		r.usedCallSess = sess.ID
	}
	used := r.usedCallIDs
	for _, message := range sess.Messages[r.usedCallCount:] {
		for _, call := range message.AllToolCalls() {
			used[call.ID] = struct{}{}
		}
		if message.Role == llm.RoleTool {
			used[message.ToolCallID] = struct{}{}
		}
	}
	r.usedCallCount = len(sess.Messages)
	for i := range calls {
		base := calls[i].ID
		if base == "" {
			base = fmt.Sprintf("call_%d", i)
		}
		candidate := base
		for suffix := 1; ; suffix++ {
			if _, exists := used[candidate]; !exists {
				break
			}
			candidate = fmt.Sprintf("%s_%d", base, suffix)
		}
		calls[i].ID = candidate
		used[candidate] = struct{}{}
	}
	return calls
}

func (r *Runner) messages(sess *sessionstore.Session, tools []llm.ToolDef) []llm.Item {
	r.freezeSessionImages(sess)
	history := *sess
	if len(history.Messages) > 0 && history.Messages[0].Role == llm.RoleSystem && history.Messages[0].Compaction == nil {
		history.Messages = history.Messages[1:]
	}
	budget := r.effectiveContextLimit()
	// Assembly trims at the budget minus the output reserve. It is not a
	// tuning margin that can be spent: the provider counts the request AND
	// the reply against one window, so the output reserve comes off the top
	// before history is budgeted against what is left. On a 200k window with
	// the default 8,192 output cap this lands at 191,808, about 96%.
	//
	// Collapsing it to a bare `budget` would move the trim threshold to 100%
	// of the window and leave the provider no room for the reply.
	// TestAssemblyTrimThresholdHoldsFivePercentBack pins the ratio so the
	// simplification cannot pass quietly.
	//
	// The tool catalogue and the run's own per-request suffix (goal block,
	// run nudges) are not estimated locally, so near a
	// full window they can push the finished request past the trim point;
	// the provider's next report is what the following trim reads.
	limit := budget - r.cfg.MaxOutputTokens
	if limit <= 0 {
		// The model window is smaller than our own reserve. Budget whatever is
		// left rather than a remembered constant that may be larger still.
		limit = budget / 2
	}
	request := contextbuilder.New(&history, r.systemPrompt(sess)).BuildWithLimit(limit)
	request.Messages = normalizeDispatcherMessages(request.Messages)
	// The body cap: a tool result over the request-text ceiling is stubbed for
	// this request only. The record keeps the full output for compaction and
	// recall; the request stays inside the provider's body limit. Inline media
	// is budgeted the same way, inside each transport's encoder.
	request.Messages = llm.CapOversizedOutputs(request.Messages)
	// The media pre-check: a model with a learned refusal on file is never
	// offered images, at attach time rather than at send time. Dropping them
	// here keeps the transports' gate a no-op in the normal path, and the note
	// lands on the newest image-carrying turn, so a mid-session switch to a
	// text-only model never rewrites the turns the history already served.
	mediaModel := r.resolvedCacheModel().Model
	if ok, _ := llm.ModelSupportsMedia(mediaModel); !ok {
		request.Messages = llm.StripImageItems(request.Messages, llm.ImageOmittedNote(mediaModel))
	}
	// The once-per-run memory tail: the newest log state rides at the very end of
	// the request, as its own user turn.
	//
	// It used to be appended to the text of the newest existing user message
	// instead, which was suffix-local for exactly one run. A new user message
	// makes the previous one stop being the newest, and the tail was not
	// written into the session, so on the next run that message lost its suffix
	// and got shorter. The change sat in the middle of the history, the
	// provider's cached prefix died from there to the end, and the audit
	// correctly named the position on every run boundary: item369 of 379, then
	// item378 of 387, then item159 of 226. Same 140 tokens survived each time.
	//
	// Appending a separate turn puts the volatile content at the end where a
	// change costs nothing: the request is the previous one plus a suffix, which
	// is a cache hit by construction, and every earlier message stays
	// byte-identical forever.

	return request.Messages
}

// LiveRequest returns the request the running agent would send for this session
// right now: the same system prompt, the same pinned context, the same history
// and the same tool catalogue.
//
// It is what an in-band compaction appends its instruction to, so the summary
// comes from the agent that did the work, over the cache prefix the turn just
// paid to open. The fields a run needs but a summary does not - the reasoning
// level, the output cap - are deliberately left out here and set by the
// compactor.
func (r *Runner) LiveRequest(sess *sessionstore.Session) llm.StreamRequest {
	tools := r.toolDefs(sess)
	messages := append(r.messages(sess, tools), r.dateTailItem(sess))
	// The date is the one ephemeral tail item: it changes daily, so it
	// rides after the newest history message instead of inside the
	// system prompt, where a rollover would rewrite bytes ahead of the
	// whole cached history. The compactor increments the count when it
	// appends its own instruction after it.
	return llm.StreamRequest{
		Messages:           messages,
		Tools:              tools,
		PromptCacheKey:     sessionPromptCacheKey(r.resolvedCacheModel(), r.cfg.SessionID),
		SystemCacheSeam:    r.systemCacheSeam(sess),
		SessionID:          r.cfg.SessionID,
		EphemeralTailCount: 1,
	}
}

// LiveRequestFor builds the request a runner with this config would send,
// without a runner.
//
// It exists for callers that only ever compact: the Mini App's button has no
// run in flight, and without this it is stuck on the cold summariser. The
// store is accepted because request assembly may one day need it; nil is fine
// today.
func LiveRequestFor(cfg RunnerConfig, reg *tool.Registry, store *sessionstore.Store) func(context.Context, *sessionstore.Session) llm.StreamRequest {
	runner := New(cfg, store, reg)
	return func(_ context.Context, sess *sessionstore.Session) llm.StreamRequest {
		return runner.LiveRequest(sess)
	}
}

// attachLiveRequest gives the compactor the runner's own request assembly, so a
// compaction triggered from inside a run produces the same bytes the run sends.
//
// It is done here rather than at construction because the compactor is built
// before the runner is - the config carries it in, and the runner is what turns
// that config into requests. A caller that already installed a builder keeps
// it, which is what lets a caller wrap or replace the default.
func (r *Runner) attachLiveRequest() {
	if r.cfg.Compactor == nil {
		return
	}
	if r.cfg.Compactor.WorkDir == "" && r.cfg.WorkDir != "" {
		r.cfg.Compactor.WorkDir = filepath.Base(r.cfg.WorkDir)
	}
	if r.cfg.Compactor.LiveRequest != nil {
		return
	}
	r.cfg.Compactor.LiveRequest = func(_ context.Context, sess *sessionstore.Session) llm.StreamRequest {
		return r.LiveRequest(sess)
	}
}

// hasConversationTurn reports whether a request carries something the provider
// can answer. A request of only system messages is not a conversation: gateways
// forward it as an empty messages array and the provider refuses it with
// "messages must not be empty (2013)". Trimming produced exactly that once, so
// the runner checks rather than trusting the assembly.
func hasConversationTurn(items []llm.Item) bool {
	for _, item := range items {
		switch item.Kind {
		case "tool_call", "tool_calls":
			return true
		case "text":
			if item.Role != llm.RoleSystem && strings.TrimSpace(item.Text) != "" {
				return true
			}
		}
	}
	return false
}

func normalizeDispatcherMessages(items []llm.Item) []llm.Item {
	callNames := make(map[string]string)
	for i := range items {
		switch items[i].Kind {
		case "tool_call":
			items[i] = normalizeLegacyRunToolCall(items[i])
			if items[i].Name != "" {
				callNames[items[i].CallID] = items[i].Name
			}
		case "tool_calls":
			for j := range items[i].ToolCalls {
				items[i].ToolCalls[j] = normalizeLegacyRunToolCallRef(items[i].ToolCalls[j])
				if items[i].ToolCalls[j].Name != "" {
					callNames[items[i].ToolCalls[j].ID] = items[i].ToolCalls[j].Name
				}
			}
		}
	}
	for i := range items {
		if items[i].Kind == "text" && items[i].Role == llm.RoleTool {
			if name := callNames[items[i].CallID]; name != "" {
				items[i].Name = name
			}
		}
	}
	return items
}

func normalizeLegacyRunToolCall(item llm.Item) llm.Item {
	if item.Name != "run" {
		return item
	}
	var envelope struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(item.Args), &envelope); err != nil || envelope.Tool == "" || len(envelope.Arguments) == 0 {
		return item
	}
	item.Name = envelope.Tool
	item.Args = string(envelope.Arguments)
	return item
}

func normalizeLegacyRunToolCallRef(call llm.ToolCall) llm.ToolCall {
	if call.Name != "run" {
		return call
	}
	var envelope struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(call.Args), &envelope); err != nil || envelope.Tool == "" || len(envelope.Arguments) == 0 {
		return call
	}
	call.Name = envelope.Tool
	call.Args = string(envelope.Arguments)
	return call
}

// todayContext tells the model the current date.
//
// It was a literal "This is year 2026" in the prompt file, which is correct
// exactly until 1 January and silently wrong after that. The model also needs
// more than a year: "is that certificate expiring" is unanswerable without a
// month and day.
func todayContext(timezone string) string {
	now := time.Now()
	zone := sanitizeTimezone(timezone)
	if zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			return fmt.Sprintf("<current-date>\nToday is %s, in %s.\n</current-date>",
				now.In(loc).Format("Monday, 2 January 2006"), zone)
		}
	}
	return fmt.Sprintf("<current-date>\nToday is %s.\n</current-date>",
		now.Format("Monday, 2 January 2006"))
}

// dateTailItem is the volatile date as an ephemeral tail turn. It is
// never persisted and never enters the stable prefix. The date is
// taken in the person's timezone when one is known, so "today" and
// "tonight" mean their day, not the server's.
func (r *Runner) dateTailItem(sess *sessionstore.Session) llm.Item {
	timezone := r.cfg.UserTimezone
	if sess != nil && sess.UserTimezone != "" {
		timezone = sess.UserTimezone
	}
	return llm.Item{Kind: "text", Role: llm.RoleUser, Text: todayContext(timezone)}
}

// workspaceContext tells the model where its commands actually run.
//
// Every filesystem tool resolves a relative path against this directory, and the
// model is not told that anywhere: the convention is documented for us in
// AGENTS.md and appears in no prompt the model reads. So it guesses, and a
// plausible guess looks authoritative until the tool answers "no such file or
// directory". Observed: asked to review a project, MiniMax reached for
// /home/assistant/auxlo-neo/… because that is a home directory that exists,
// while the project was at /workspace/auxlo-neo.
//
// The directory is whatever this session was given — each chat may select its own
// project — so nothing here is pinned to a particular repository. Naming it alone
// is also not enough, because the model has a strong prior that files live under
// $HOME, which is what produced the observed failure.
func (r *Runner) workspaceContext() string {
	workdir := strings.TrimSpace(r.cfg.WorkDir)
	if workdir == "" {
		return ""
	}
	return fmt.Sprintf(`<workspace>
You are working in %s. Relative paths start there, and relative paths are preferred. Do not guess absolute paths, and do not assume files live under your home directory. Reading a folder shows the folders, files, and recent documents directly inside it, so start there when looking for something instead of searching with bash find or ls.
</workspace>`, workdir)
}

// userSnapshot pins the <user> block per prefix epoch, empty included.
// Alternating group senders overwrite the session profile every message;
// unpinned, each flip rewrote the stable prefix and re-billed history.
func (r *Runner) userSnapshot(sess *sessionstore.Session) string {
	if sess == nil {
		return r.userBlock(nil)
	}
	if sess.UserSnapshotEpoch == sess.PrefixRewrites && (sess.UserSnapshotPinned || sess.UserSnapshot != "") {
		sess.UserSnapshotPinned = true
		return sess.UserSnapshot
	}
	block := r.userBlock(sess)
	sess.UserSnapshot = block
	sess.UserSnapshotEpoch = sess.PrefixRewrites
	sess.UserSnapshotPinned = true
	return block
}

// workspaceSnapshot pins the <workspace> block per prefix epoch, empty
// included, on the same contract.
func (r *Runner) workspaceSnapshot(sess *sessionstore.Session) string {
	if sess == nil {
		return r.workspaceContext()
	}
	if sess.WorkspaceSnapshotEpoch == sess.PrefixRewrites && (sess.WorkspaceSnapshotPinned || sess.WorkspaceSnapshot != "") {
		sess.WorkspaceSnapshotPinned = true
		return sess.WorkspaceSnapshot
	}
	block := r.workspaceContext()
	sess.WorkspaceSnapshot = block
	sess.WorkspaceSnapshotEpoch = sess.PrefixRewrites
	sess.WorkspaceSnapshotPinned = true
	return block
}

func (r *Runner) systemPrompt(sess *sessionstore.Session) string {
	parts, _ := r.systemPromptParts(sess)
	return strings.Join(parts, "\n\n")
}

// systemPromptParts returns the ordered prompt sections and how many of them are
// stable.
//
// The count is returned rather than inferred from an index because the leading
// identity block is optional: with it absent the date moves from index 2 to index
// 1, and an index-based rule then caches the date and re-reads the entire prefix
// every time the day changes.
func (r *Runner) systemPromptParts(sess *sessionstore.Session) ([]string, int) {
	// Order is by volatility, least volatile first, all of it ahead of
	// the seam so it caches: static prompt, user profile, workspace,
	// environment, model identity, bond. Identity used to lead, which meant a
	// model switch invalidated the entire prefix including the static
	// prompt; late in the stable region it invalidates only itself
	// and the bond tail. Bond is last stable because background
	// consolidation rewrites it: pinned per session epoch below, and
	// even unpinned it would only cost its own tail.
	parts := []string{r.cfg.SystemPrompt}
	stableCount := 1
	if user := r.userSnapshot(sess); user != "" {
		parts = append(parts, user)
		stableCount++
	}
	if workspace := r.workspaceSnapshot(sess); workspace != "" {
		parts = append(parts, workspace)
		stableCount++
	}
	// Environment specs (machine, effective cgroup limits, disk,
	// shell, runtimes, data dir, companions), owner scope only: host
	// details are the operator's, never a group's. Pinned per prefix
	// epoch like bond, so the model stops spending turns checking
	// its own machine without the block churning the cache.
	if r.resolveScope(sess) == config.PrivacyOwner {
		if env := r.envSnapshot(sess); env != "" {
			parts = append(parts, env)
			stableCount++
		}
	}
	if identity := strings.TrimSpace(r.modelIdentity()); identity != "" {
		parts = append(parts, identity)
		stableCount++
	}
	// bond.md standing core, owner scope only. Render is read-only:
	// consolidation runs in the background idle sweep, never during
	// prompt assembly, so assembly cannot mutate the prefix it is
	// about to cache. Group and unresolved scopes never see bond.
	if r.resolveScope(sess) == config.PrivacyOwner {
		if bond := r.bondSnapshot(sess); bond != "" {
			parts = append(parts, bond)
			stableCount++
		}
	}
	// No date here. It changes daily and the system prompt sits ahead
	// of all history, so even past the explicit cache seam it would
	// change bytes before the history and break implicit prefix reuse
	// for the whole conversation. dateTailItem carries it after the
	// newest message instead.
	return parts, stableCount
}

// envSnapshot renders the environment block once per session
// prefix epoch, then pins it on the session. A companion landing, a
// disk filling, or a cgroup limit changing therefore applies to new
// sessions and after a fold, never mid-epoch where it would
// invalidate the cached history. A nil session detects fresh, which
// only seam checks and other stateless callers do.
func (r *Runner) envSnapshot(sess *sessionstore.Session) string {
	if sess != nil && sess.EnvSnapshotEpoch == sess.PrefixRewrites &&
		(sess.EnvSnapshotPinned || sess.EnvSnapshot != "") {
		sess.EnvSnapshotPinned = true
		return sess.EnvSnapshot
	}
	render := r.envBlock
	if render == nil {
		render = envspec.Block
	}
	block := render()
	if sess != nil {
		sess.EnvSnapshot = block
		sess.EnvSnapshotEpoch = sess.PrefixRewrites
		sess.EnvSnapshotPinned = true
	}
	return block
}

// bondSnapshot renders bond once per session prefix epoch and tier,
// then pins it on the session. A background consolidation rewrite
// therefore applies to new sessions and after a fold, never
// mid-epoch where it would invalidate the cached history.
func (r *Runner) bondSnapshot(sess *sessionstore.Session) string {
	limit, _ := r.ContextLimit()
	tier := config.TierForModel(r.cfg.Model.Model, limit)
	budget := config.BudgetsForTier(tier).BondChars
	if sess == nil {
		return r.memrieBond(config.RenderBond(config.BondFile(), budget), budget)
	}
	// Epoch only: a tier flip from context recalibration must not
	// re-render the bond and reset the hot-delta watermark mid-epoch.
	if sess.BondSnapshotEpoch == sess.PrefixRewrites &&
		(sess.BondSnapshotPinned || sess.BondSnapshot != "") {
		sess.BondSnapshotPinned = true
		return sess.BondSnapshot
	}
	bond := r.memrieBond(config.RenderBond(config.BondFile(), budget), budget)
	sess.BondSnapshot = bond
	sess.BondSnapshotEpoch = sess.PrefixRewrites
	sess.BondSnapshotTier = string(tier)
	sess.BondSnapshotPinned = true
	// Reconciliation point: the fresh core absorbs every hot-delta
	// claim up to now, so the overlay watermark moves and its shown
	// set clears. Cold cache, fold, new session, and tier change all
	// land here, which is exactly when rebuilding the core is free.
	now := time.Now().UTC()
	sess.BondSnapshotAt = &now
	sess.HotDeltaShown = nil
	return bond
}

// hotDeltaBlock renders rule and correction claims that landed after
// the bond snapshot froze. It rides the user message tail, past the
// cache seam, never the stable prefix: freshness without prefix
// churn. Each claim is injected once per epoch and replays from the
// persisted message after that. Scope-bound like all memory: a group
// run sees only its own and shared hard claims, never the owner's.
func (r *Runner) hotDeltaBlock(sess *sessionstore.Session, scope string) string {
	if sess == nil || scope == "" || sess.IsSubagent() {
		return ""
	}
	if scope == config.PrivacyOwner {
		// Establish the snapshot baseline before measuring against it.
		_ = r.bondSnapshot(sess)
	}
	if sess.BondSnapshotAt == nil {
		// First turn or legacy session: baseline is now, so history
		// does not flood the tail. The core already carries it.
		now := time.Now().UTC()
		sess.BondSnapshotAt = &now
		return ""
	}
	limit, _ := r.ContextLimit()
	tier := config.TierForModel(r.cfg.Model.Model, limit)
	capChars, maxItems := config.HotDeltaCap(tier)
	shown := make(map[string]bool, len(sess.HotDeltaShown))
	for _, id := range sess.HotDeltaShown {
		shown[id] = true
	}
	block, ids := config.HotDeltaBlock(config.ClaimsFile(), scope, *sess.BondSnapshotAt, shown, capChars, maxItems)
	if engineBlock, engineIDs := r.memrieHotDelta(block, ids, scope, *sess.BondSnapshotAt, shown); engineIDs != nil {
		block, ids = engineBlock, engineIDs
	}
	if block == "" {
		return ""
	}
	sess.HotDeltaShown = append(sess.HotDeltaShown, ids...)
	return block
}

// systemCacheSeam is the byte offset in the system prompt where stable text ends
// and volatile text begins.
//
// The runner is the only place that knows the seam, because only it knows which
// parts change: identity and the vendored prompt do not, while the date does.
// Getting this wrong in either direction is expensive
// rather than merely wrong, since the system prompt is under a thousand tokens and
// a breakpoint on a volatile block re-reads the whole prefix after every edit.
func (r *Runner) systemCacheSeam(sess *sessionstore.Session) int {
	parts, stableCount := r.systemPromptParts(sess)
	stable := 0
	for i := 0; i < stableCount && i < len(parts); i++ {
		stable += len(parts[i])
		if i < len(parts)-1 {
			stable += 2 // the join separator in systemPrompt
		}
	}
	return stable
}

// promptFingerprints identifies the prompt a request sends, so a cache miss
// can be attributed instead of guessed. historyHash covers the tool catalogue
// and every message; prefixHash covers only the first prevCount messages,
// which is the prefix the previous request also sent. When prefixHash equals
// that request's HistoryHash the shared prefix was preserved byte for byte,
// and a miss on a preserved prefix is the provider's, not ours. A changed
// historyHash with a preserved prefix means the change came after the prefix
// (an appended turn); a changed prefixHash means the prefix itself was
// rewritten (a fold or a re-render).
//
// The hash is a chain: the catalogue hash seeds it and each message
// folds in over the previous link, so the prefix hash is simply an
// earlier link. promptFingerprinter keeps the chain across steps and
// rehashes only from the first changed message, instead of
// marshalling tools plus the whole history twice per step for an
// 8-byte diagnostic. Hash values changed with the chain scheme; they
// are only ever compared within a run, against the previous request.
func promptFingerprints(tools []llm.ToolDef, messages []llm.Item, prevCount int) (historyHash, prefixHash string) {
	return newPromptFingerprinter().fingerprints(tools, messages, prevCount)
}

type promptFingerprinter struct {
	toolsHash  [32]byte
	toolHashes map[toolHashKey][32]byte
	items      []llm.Item
	chain      [][32]byte
}

type toolHashKey struct {
	name   string
	desc   string
	params uintptr
}

func newPromptFingerprinter() *promptFingerprinter {
	return &promptFingerprinter{toolHashes: map[toolHashKey][32]byte{}}
}

func (f *promptFingerprinter) fingerprints(tools []llm.ToolDef, messages []llm.Item, prevCount int) (historyHash, prefixHash string) {
	toolsHash := f.hashTools(tools)
	diff := 0
	if toolsHash == f.toolsHash {
		diff = len(messages)
		if len(f.items) < diff {
			diff = len(f.items)
		}
		for i := 0; i < diff; i++ {
			if !promptItemEqual(&f.items[i], &messages[i]) {
				diff = i
				break
			}
		}
	}
	f.toolsHash = toolsHash
	f.chain = f.chain[:diff]
	prev := toolsHash
	if diff > 0 {
		prev = f.chain[diff-1]
	}
	for i := diff; i < len(messages); i++ {
		prev = hashPromptItem(prev, &messages[i])
		f.chain = append(f.chain, prev)
	}
	f.items = append(f.items[:0], messages...)
	if len(messages) == 0 {
		historyHash = hex.EncodeToString(toolsHash[:8])
	} else {
		historyHash = hex.EncodeToString(f.chain[len(messages)-1][:8])
	}
	if prevCount <= 0 {
		return historyHash, ""
	}
	if prevCount > len(messages) {
		prevCount = len(messages)
	}
	if prevCount == 0 {
		return historyHash, hex.EncodeToString(toolsHash[:8])
	}
	return historyHash, hex.EncodeToString(f.chain[prevCount-1][:8])
}

// hashTools chains the catalogue from canonical schema bytes. It does
// not cache by schema map identity: an in-place schema mutation kept
// the old hash and hid a real catalogue change from the audit.
func (f *promptFingerprinter) hashTools(tools []llm.ToolDef) [32]byte {
	h := sha256.New()
	for _, tool := range tools {
		writeHashField(h, tool.Name)
		writeHashField(h, tool.Description)
		writeHashBytes(h, llm.OrderedParameters(tool.Parameters))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func hashPromptItem(prev [32]byte, item *llm.Item) [32]byte {
	h := sha256.New()
	h.Write(prev[:])
	writeHashField(h, item.Kind)
	writeHashField(h, string(item.Role))
	writeHashField(h, item.Text)
	writeHashField(h, item.CallID)
	writeHashField(h, item.Name)
	writeHashField(h, item.Args)
	writeHashField(h, item.ThoughtSignature)
	for _, image := range item.Images {
		writeHashField(h, image)
	}
	writeHashField(h, item.Output)
	writeHashField(h, item.Reason)
	writeHashBytes(h, item.ReasoningDetails)
	for _, call := range item.ToolCalls {
		writeHashField(h, call.ID)
		writeHashField(h, call.Name)
		writeHashField(h, call.Args)
		writeHashField(h, call.ThoughtSignature)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// writeHashField length-prefixes a field so field boundaries can
// never be smuggled across: "ab"+"c" and "a"+"bc" hash differently.
func writeHashField(h interface{ Write([]byte) (int, error) }, value string) {
	var lenBuf [8]byte
	n := len(value)
	for i := 7; i >= 0; i-- {
		lenBuf[i] = byte(n)
		n >>= 8
	}
	h.Write(lenBuf[:])
	h.Write([]byte(value))
}

func writeHashBytes(h interface{ Write([]byte) (int, error) }, value []byte) {
	var lenBuf [8]byte
	n := len(value)
	for i := 7; i >= 0; i-- {
		lenBuf[i] = byte(n)
		n >>= 8
	}
	h.Write(lenBuf[:])
	h.Write(value)
}

func promptItemEqual(a, b *llm.Item) bool {
	if a.Kind != b.Kind || a.Role != b.Role || a.Text != b.Text ||
		a.CallID != b.CallID || a.Name != b.Name || a.Args != b.Args ||
		a.ThoughtSignature != b.ThoughtSignature || a.Output != b.Output ||
		a.Reason != b.Reason || string(a.ReasoningDetails) != string(b.ReasoningDetails) {
		return false
	}
	if !slices.Equal(a.Images, b.Images) || len(a.ToolCalls) != len(b.ToolCalls) {
		return false
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i] != b.ToolCalls[i] {
			return false
		}
	}
	return true
}

// resolvedCacheModel is the provider config the request path keys on: the
// resolver consulted when the config carries one, the static config on
// error or when there is none. A run resolves per attempt and refuses to
// start on failure; a side channel (a keepalive replay, an in-band summary,
// the Mini App's compaction button) cannot refuse, so it falls back to the
// static config the same way modelIdentity does. What matters is that every
// request for a session hashes the same endpoint and model the run hashed:
// a key built from the static config puts the side channel's request in a
// different provider-side bucket, and it re-reads the whole prefix.
func (r *Runner) resolvedCacheModel() llm.ProviderConfig {
	if r.stepModel != nil {
		return *r.stepModel
	}
	if r.cfg.ResolveModel != nil {
		if resolved, err := r.cfg.ResolveModel(context.Background()); err == nil {
			return resolved
		}
	}
	return r.cfg.Model
}

// promptCacheKey is the per-run accessor used by tests and diagnostics. It
// includes the session, because the request path does; a diagnostic that
// disagreed with the wire would be worse than none.
func (r *Runner) promptCacheKey() string {
	return sessionPromptCacheKey(r.resolvedCacheModel(), r.cfg.SessionID)
}

// modelIdentity names the model and provider serving this run, resolved once and
// then held.
//
// ResolveModel is consulted rather than the static Model config because the
// provider is resolved per run: a session that switches provider mid-flight would
// otherwise be told it is the model it started on.
//
// It is memoised rather than recomputed per step for two reasons. ResolveModel can
// read the credential store, so a long run paid a store read on every step. More
// importantly, the error fallback silently renders the static config's host
// instead of the resolved one, so a transient resolution failure would rewrite the
// first token of the system prompt mid-run and invalidate the provider's cached
// prefix from byte zero. Pinning makes the block provably constant within a run.
//
// The block stays at the front of the prompt on purpose. Moving it later would
// not help the cache at all: a provider or model change invalidates the cache
// regardless, because the model is in the request body.
func (r *Runner) modelIdentity() string {
	r.identityOnce.Do(func() { r.identity = r.resolveModelIdentity() })
	return r.identity
}

func (r *Runner) resolveModelIdentity() string {
	model := r.cfg.Model.Model
	provider := r.cfg.Model.BaseURL
	codex := r.cfg.Model.CodexNative
	// Resolved once: ResolveModel can read the credential store, so calling it
	// twice per run does real work twice. The step's own resolution is
	// reused when identity is first rendered inside a step.
	if r.stepModel != nil {
		resolved := *r.stepModel
		if strings.TrimSpace(resolved.Model) != "" {
			model = resolved.Model
		}
		if strings.TrimSpace(resolved.BaseURL) != "" {
			provider = resolved.BaseURL
		}
		codex = resolved.CodexNative
	} else if r.cfg.ResolveModel != nil {
		if resolved, err := r.cfg.ResolveModel(context.Background()); err == nil {
			if strings.TrimSpace(resolved.Model) != "" {
				model = resolved.Model
			}
			if strings.TrimSpace(resolved.BaseURL) != "" {
				provider = resolved.BaseURL
			}
			codex = resolved.CodexNative
		}
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	var out strings.Builder
	out.WriteString("<model-identity>\n")
	out.WriteString("You are Ceraa. For this session the model is `" + model + "`")
	if codex {
		out.WriteString(", on the ChatGPT Codex subscription")
	} else if host := providerHost(provider); host != "" {
		out.WriteString(", provided through " + host)
	}
	out.WriteString(".\n")
	// The closing sentence exists because a repeat of the same question was
	// answered from the model's own earlier replies instead of this block. The
	// config had been switched, this prompt already carried the new id, and the
	// agent still reported the old one and then told the user the config was
	// wrong. "Trust this line" cannot fix that once the model has decided what
	// the line said, so it is pointed back at the block itself: the current
	// prompt is the thing to read, and an earlier answer may predate a switch.
	out.WriteString("If asked which model or provider is running, answer from this. Earlier answers may predate a switch, so check here again. If a tool result says something different, mention the mismatch.\n")
	out.WriteString("</model-identity>")
	return out.String()
}

// maxUserFirstNameRunes bounds the rendered first name. Telegram allows long
// display names, and the block is context overhead on every request.
const maxUserFirstNameRunes = 80

// maxUserTimezoneRunes bounds the rendered zone name; the longest IANA names
// fit well under this.
const maxUserTimezoneRunes = 64

// userBlock names the person in the chat from the profile captured on the
// session. It sits in the stable prefix beside the model identity: the same
// bytes for the whole session, so it costs nothing after the first render.
//
// First name is free-form text the user controls, so it is stripped of tag
// syntax rather than trusted: a name containing "</user>" or a newline could
// otherwise close the block early and read as instructions. The block is
// omitted entirely when both fields are empty, as on a Mini App web session.
func (r *Runner) userBlock(sess *sessionstore.Session) string {
	if sess == nil {
		return ""
	}
	name := sanitizeProfileText(sess.UserFirstName)
	username := sanitizeUsername(sess.UserUsername)
	timezone := sanitizeTimezone(sess.UserTimezone)
	if timezone == "" {
		timezone = sanitizeTimezone(r.cfg.UserTimezone)
	}
	if name == "" && username == "" && timezone == "" {
		return ""
	}
	var out strings.Builder
	out.WriteString("<user>\n")
	switch {
	case name != "" && username != "":
		out.WriteString("You are talking with " + name + " (@" + username + ").\n")
	case name != "":
		out.WriteString("You are talking with " + name + ".\n")
	case username != "":
		out.WriteString("You are talking with @" + username + ".\n")
	}
	if timezone != "" {
		out.WriteString("Their timezone is " + timezone + ", so use it for dates and times unless they say otherwise.\n")
	}
	if name != "" {
		out.WriteString("Use their name naturally, not in every reply.\n")
	}
	out.WriteString("</user>")
	return out.String()
}

// sanitizeTimezone keeps only the characters an IANA zone name can contain,
// so a reported value cannot close the block or add a line.
func sanitizeTimezone(raw string) string {
	var out strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '/', r == '_', r == '+', r == '-':
			out.WriteRune(r)
		}
	}
	name := out.String()
	if runes := []rune(name); len(runes) > maxUserTimezoneRunes {
		name = string(runes[:maxUserTimezoneRunes])
	}
	return name
}

// sanitizeProfileText makes free-form profile text safe for one prompt line:
// angle brackets removed so it cannot open or close a block, whitespace
// collapsed so it cannot add lines, and capped in runes.
func sanitizeProfileText(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch r {
		case '<', '>':
			return -1
		case '\n', '\r', '\t':
			return ' '
		}
		return r
	}, raw)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if runes := []rune(cleaned); len(runes) > maxUserFirstNameRunes {
		cleaned = string(runes[:maxUserFirstNameRunes])
	}
	return cleaned
}

// sanitizeUsername keeps a Telegram username only when it is exactly what
// Telegram's own rules allow, and drops it otherwise rather than guessing.
func sanitizeUsername(raw string) string {
	name := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if len(name) < 5 || len(name) > 32 {
		return ""
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return ""
		}
	}
	return name
}

// providerHost reduces a base URL to a host for display.
func providerHost(baseURL string) string {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return ""
	}
	rest := trimmed
	if index := strings.Index(rest, "://"); index >= 0 {
		rest = rest[index+3:]
	}
	if index := strings.IndexAny(rest, "/?#"); index >= 0 {
		rest = rest[:index]
	}
	return rest
}

func toolCatalogArguments(schema map[string]any) string {
	properties, _ := schema["properties"].(map[string]any)
	required := make(map[string]bool)
	switch values := schema["required"].(type) {
	case []string:
		for _, key := range values {
			required[key] = true
		}
	case []any:
		for _, value := range values {
			if key, ok := value.(string); ok {
				required[key] = true
			}
		}
	}
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	arguments := make([]string, 0, len(keys))
	for _, key := range keys {
		argumentType := "value"
		if property, ok := properties[key].(map[string]any); ok {
			if name, ok := property["type"].(string); ok && name != "" {
				argumentType = name
			}
		}
		if !required[key] {
			argumentType += "?"
		}
		arguments = append(arguments, key+": "+argumentType)
	}
	base := "{" + strings.Join(arguments, ", ") + "}"
	if shapes := schemaOneOfShapes(schema); len(shapes) > 0 {
		return base + " (one of: " + strings.Join(shapes, " or ") + ")"
	}
	return base
}

// schemaOneOfShapes renders each oneOf branch's required keys as a shape, so a
// tool with mutually exclusive call forms tells the model which combinations
// are valid instead of listing every property as if they were interchangeable.
func schemaOneOfShapes(schema map[string]any) []string {
	branches, _ := schema["oneOf"].([]any)
	shapes := make([]string, 0, len(branches))
	for _, raw := range branches {
		branch, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		var keys []string
		switch required := branch["required"].(type) {
		case []string:
			keys = append(keys, required...)
		case []any:
			for _, value := range required {
				if key, ok := value.(string); ok {
					keys = append(keys, key)
				}
			}
		}
		if len(keys) > 0 {
			shapes = append(shapes, "{"+strings.Join(keys, ", ")+"}")
		}
	}
	return shapes
}

type preparedTool struct {
	call    llm.StreamedToolCall
	spec    operation.Spec
	tool    tool.Tool
	args    map[string]any
	rawArgs string
	// summary is the model-written line for the renderer, already
	// stripped out of args.
	summary string
	// batchParent and batchIndex mark a sub-call expanded from one
	// run_batch envelope: the parent's single result is assembled from
	// them, in index order.
	batchParent string
	batchIndex  int
}

// toolTurnGrace lets a result that lands at the operation's own deadline still be
// collected and persisted before the step gives up on it.
const toolTurnGrace = 30 * time.Second

// toolTurnWait is how long a step waits for the tool calls it dispatched.
//
// Sized from the operations rather than a constant. The manager ends each
// operation at operation.SpecTimeout, and a waiter with a shorter deadline
// cancels work that was about to finish and reports it as an unknown outcome.
// The fixed 180s this replaced was shorter than the shell default of 15 minutes,
// so an ordinary long command was cut off at three minutes and read as a failed
// operation.
func toolTurnWait(prepared []preparedTool) time.Duration {
	wait := time.Duration(0)
	for _, item := range prepared {
		if d := operation.SpecTimeout(item.spec); d > wait {
			wait = d
		}
	}
	if wait <= 0 {
		wait = operation.SpecTimeout(operation.Spec{Type: "shell"})
	}
	return wait + toolTurnGrace
}

var canonicalToolAliases = map[string]string{
	"cat":             "read",
	"read_file":       "read",
	"fs_read":         "read",
	"workspace_read":  "read",
	"shell":           "bash",
	"exec":            "bash",
	"file_write":      "write",
	"file_edit":       "edit",
	"edit_line":       "edit",
	"batch_edit_file": "edit",
	"apply_patch":     "edit",
	"web_fetch":       "webfetch",
	// The recon tools that were merged into one. A session recorded before
	// the merge called the old names, and that history has to stay
	// executable: the merge changed the name, not the capability.
	"auth_login":    "auth",
	"auth_replay":   "auth",
	"auth_sessions": "auth",
	"discover":      "sweep",
	"fuzz":          "sweep",
	"verify":        "finding",
	"coverage":      "ledger",
	"history":       "ledger",
	"create_goal":   "goal", "update_goal": "goal", "get_goal": "goal",
}

var canonicalToolArgumentAliases = map[string]map[string]string{
	"read":  {"file": "path", "filename": "path", "file_path": "path"},
	"write": {"file": "path", "filename": "path", "file_path": "path"},
	// edit_line's schema says old_text/new_text, but models carry the
	// old_string/new_string spelling over from sibling tools: 13/13
	// edit_line calls in one session failed validation on $.old_text
	// before these aliases existed. editTextAliases mirrors the text
	// pairs here for batch_edit_file's nested records; keep in sync.
	"edit": map[string]string{
		"file": "path", "filename": "path", "file_path": "path",
		"old_string": "old_text", "new_string": "new_text",
		"old": "old_text", "new": "new_text",
		"search": "old_text", "replace": "new_text",
	},
	"bash":     {"cmd": "command", "script": "command", "shell_command": "command"},
	"webfetch": {"uri": "url", "link": "url"},
}

// Sanitize the name every tool call carries before the registry lookup, here
// and nowhere else.
//
// This function is the single funnel every tool call on every transport passes
// through before lookup: direct calls, envelope calls, retries, replays. A
// model that fuses two calls into one name, leaks <tool_call:...> framing tags
// into it, or echoes the display spelling with spaces reaches the registry as
// garbage, and garbage here means every tool fails the same way. Sanitizing at
// this one point covers all current tools and every tool registered in future:
// a new tool needs a Register call and nothing else, and its garbled names
// resolve the day it exists. Do NOT add per-tool or per-transport name handling
// at call sites; it drifts, it duplicates, and the last copy someone added for
// one model is the one that breaks the next. Future sessions take note: if a
// new failure shape appears, extend SanitizeToolCallNameCandidates in
// harness/llm/model.go and extend the test next to it, not a branch here.
func canonicalToolName(reg *tool.Registry, requested string) string {
	requested = strings.TrimSpace(requested)
	if _, ok := reg.Get(requested); ok {
		return requested
	}
	if canonical, ok := canonicalToolAliases[requested]; ok {
		if _, active := reg.Get(canonical); active {
			return canonical
		}
	}
	// The name the model sent matches nothing: it may be fused, tagged, or
	// spaced. Each candidate is tried as a name and as an alias, first
	// registered hit wins, so get_goal</tool_call:6124c78e>...bash resolves
	// to get_goal while a genuinely unknown name still falls through to the
	// unknown-tool error below.
	for _, candidate := range llm.SanitizeToolCallNameCandidates(requested) {
		if _, ok := reg.Get(candidate); ok {
			return candidate
		}
		if canonical, ok := canonicalToolAliases[candidate]; ok {
			if _, active := reg.Get(canonical); active {
				return canonical
			}
		}
	}
	return requested
}

// editTextAliases normalizes the old/new spellings models pick up from
// sibling tools to the schema's old_text/new_text. Used flat on edit_line
// (whose table entry mirrors it, keep in sync) and nested inside
// batch_edit_file's edit records.
var editTextAliases = map[string]string{
	"old_string": "old_text",
	"new_string": "new_text",
	"old":        "old_text",
	"new":        "new_text",
	"search":     "old_text",
	"replace":    "new_text",
}

func repairToolArguments(toolName string, args map[string]any) bool {
	if toolName == "edit" {
		if _, hasPath := args["path"]; !hasPath {
			if _, hasFiles := args["files"]; hasFiles {
				args["path"] = "."
			}
		}
	}
	aliases, ok := canonicalToolArgumentAliases[toolName]
	if !ok {
		return false
	}
	changed := applyArgumentAliases(args, aliases)
	// batch_edit_file nests the same edit records one and two levels down:
	// edits[], and files[].edits[]. A model that picked up old_string/
	// new_string from a sibling tool sends the alias inside the batch, and
	// ValidateArguments rejects it a level deeper than the flat pass
	// reaches. The file entries themselves carry a path, so they get the
	// path aliases too.
	if toolName != "edit" {
		return changed
	}
	if raw, exists := args["edits"]; exists {
		for _, entry := range objectArrayEntries(raw) {
			if applyArgumentAliases(entry, editTextAliases) {
				changed = true
			}
		}
	}
	if raw, exists := args["files"]; exists {
		for _, file := range objectArrayEntries(raw) {
			if applyArgumentAliases(file, aliases) {
				changed = true
			}
			if rawEdits, exists := file["edits"]; exists {
				for _, entry := range objectArrayEntries(rawEdits) {
					if applyArgumentAliases(entry, editTextAliases) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// applyArgumentAliases copies each alias key's value onto its canonical
// name (never overwriting a canonical the call already carries) and drops
// the alias. Deterministic order so repair is idempotent across retries.
func applyArgumentAliases(args map[string]any, aliases map[string]string) bool {
	changed := false
	keys := make([]string, 0, len(aliases))
	for alias := range aliases {
		keys = append(keys, alias)
	}
	sort.Strings(keys)
	for _, alias := range keys {
		value, exists := args[alias]
		if !exists {
			continue
		}
		canonical := aliases[alias]
		if _, exists := args[canonical]; !exists {
			args[canonical] = value
		}
		delete(args, alias)
		changed = true
	}
	return changed
}

// objectArrayEntries returns the map objects of a decoded JSON array,
// skipping anything that is not an object.
func objectArrayEntries(raw any) []map[string]any {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func activeToolNames(reg *tool.Registry) string {
	items := reg.Offered()
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name())
	}
	return strings.Join(names, ", ")
}

// emptyFinalFallback reports what a run actually did when the model ends
// silent: no text, retry exhausted. Tool calls that completed are progress,
// and telling the user nothing happened when the transcript proves otherwise
// reads as the agent dying mid-task. The fallback names the completed calls
// and carries the latest result excerpt; a run with no completed calls keeps
// the honest nothing-happened line.
// activeGoalRunning reports whether this session carries a live goal the run
// should keep working autonomously, so an empty final reads as a dropped step
// rather than an answer. Interactive runs and plan mode never count: the user
// is waiting in the first, and plan-mode continuations only produce more plan
// text in the second.
func (r *Runner) activeGoalRunning() bool {
	if r.cfg.StopWhenIdle || r.cfg.PlanMode {
		return false
	}
	goalStore, err := goal.New(r.cfg.GoalDir)
	if err != nil {
		return false
	}
	current, exists, loadErr := goalStore.Load(goal.SessionKey(r.cfg.SessionID))
	return loadErr == nil && exists && current.Status == goal.StatusActive && strings.TrimSpace(current.Objective) != ""
}

func (r *Runner) emptyFinalFallback(sess *sessionstore.Session, runID string) string {
	latest := ""
	ran := false
	for _, op := range sess.Operations {
		if op.RunID != runID || op.Status != sessionstore.StatusCompleted {
			continue
		}
		ran = true
		if strings.TrimSpace(op.Output) != "" {
			latest = op.Output
		}
	}
	if !ran {
		return "I did not manage to write up an answer." + r.deterministicStateSuffix(sess)
	}
	answer := "I did the work but did not manage to write it up."
	if excerpt := strings.TrimSpace(latest); excerpt != "" {
		if len(excerpt) > 400 {
			excerpt = excerpt[:400] + "..."
		}
		answer += " Here is the latest result: " + excerpt
	}
	return answer + r.deterministicStateSuffix(sess)
}

// deterministicStateSuffix grounds an empty final in recorded state
// (goal, git, files, last check, recent errors, running work) so the
// user never has to say continue to learn where things stand. Owner
// scope only, matching the state tail.
func (r *Runner) deterministicStateSuffix(sess *sessionstore.Session) string {
	if sess == nil || privacyScopeOrNone(r.resolveScope(sess)) != "owner" {
		return ""
	}
	var parts []string
	if store, err := goal.New(r.cfg.GoalDir); err == nil {
		if current, exists, loadErr := store.Load(goal.SessionKey(r.cfg.SessionID)); loadErr == nil && exists && strings.TrimSpace(current.Objective) != "" {
			parts = append(parts, "Still open: "+liveGoalSummary(current))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "\n\n" + strings.Join(parts, "\n")
}

const (
	// runBatchToolName is the envelope that carries several tool calls in one
	// model turn. It is the harness's own tool, not a registry entry: the runner
	// expands it so every sub-call keeps the normal validation, permission and
	// result-shaping path.
	runBatchToolName = "run_batch"
	// maxBatchCalls bounds one envelope. It matches the default operation
	// concurrency, so a full batch can be in flight at once.
	maxBatchCalls = 20
)

var runBatchDefinition = llm.ToolDef{
	Name:        runBatchToolName,
	Description: "Run several tool calls together, with the same checks and permissions as direct calls; results come back in order. Name a call with as to use its result later as ${name}; calls run in dependency order and cycles are refused. Set return to a template using ${name} or ${1}, or to \"last\", and only that text comes back. Errors always come back.",
	Parameters: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"calls": map[string]any{
				"type":        "array",
				"maxItems":    maxBatchCalls,
				"description": "Calls to run.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"tool":      map[string]any{"type": "string"},
						"arguments": map[string]any{"type": "object"},
						"as":        map[string]any{"type": "string", "description": "Name this result for later calls."},
					},
					"required": []string{"tool", "arguments"},
				},
			},
			"return": map[string]any{"type": "string", "description": "Text to return, using ${name} or ${1}, or \"last\". Other results stay out."},
		},
		"required": []string{"calls"},
	},
}

// runBatchDefinitionFor returns the batch envelope, with the summary field
// on each sub-call when summaries are on. The envelope itself is not a
// registry tool, so central injection never reaches it.
func runBatchDefinitionFor(summaries bool) llm.ToolDef {
	if !summaries {
		return runBatchDefinition
	}
	def := runBatchDefinition
	def.Parameters = deepCopySchema(runBatchDefinition.Parameters)
	props := def.Parameters["properties"].(map[string]any)
	calls := props["calls"].(map[string]any)
	items := calls["items"].(map[string]any)
	itemProps := items["properties"].(map[string]any)
	itemProps["summary"] = map[string]any{"type": "string", "description": summaryPropertyDescription}
	items["required"] = []any{"summary", "tool", "arguments"}
	return def
}

// batchPosition records where a prepared sub-call came from, so its result can
// be folded back into the parent's one answer.
type batchPosition struct {
	parent string
	index  int
}

// batchScript is one run_batch envelope's shape: every sub-call's tool and
// optional binding name, plus the script return template. Empty ret is the
// classic batch: all results return together.
type batchScript struct {
	tools []string
	names []string
	ret   string
	// deps[i] lists sub-call indices whose bound results call i's
	// arguments reference; units holds the unsubstituted sub-calls and
	// started marks waves already dispatched, so dependents prepare only
	// after their inputs exist (validation and permissions then see the
	// real arguments, never a placeholder).
	deps    [][]int
	units   []llm.StreamedToolCall
	started []bool
}

// expandRunBatch turns one run_batch call into its sub-calls, or returns the
// corrective message that replaces the batch.
func expandRunBatch(call llm.StreamedToolCall) ([]llm.StreamedToolCall, string) {
	units, _, errMsg := expandRunBatchScript(call)
	return units, errMsg
}

// expandRunBatchScript also returns the envelope spec. Script mode is the
// clean-room analogue of code-execution batching: sub-calls run through the
// same validation, permission and summary path as direct calls, but only
// the return template's substituted text enters context. Unreferenced
// intermediate results are withheld; errors always surface.
func expandRunBatchScript(call llm.StreamedToolCall) ([]llm.StreamedToolCall, batchScript, string) {
	var envelope struct {
		Calls []struct {
			Tool      string         `json:"tool"`
			Arguments map[string]any `json:"arguments"`
			Summary   string         `json:"summary"`
			As        string         `json:"as"`
		} `json:"calls"`
		Return string `json:"return"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &envelope); err != nil {
		return nil, batchScript{}, `That batch did not go through. It needs {"calls":[{"tool":"...","arguments":{...}}]}: ` + err.Error() + ". Fix it and send it again; do not mention this error to the user."
	}
	if len(envelope.Calls) == 0 {
		return nil, batchScript{}, "That batch did not go through: it needs at least one call. Fix it and send it again; do not mention this error to the user."
	}
	if len(envelope.Calls) > maxBatchCalls {
		return nil, batchScript{}, fmt.Sprintf("That batch did not go through: it can hold at most %d calls, and this one had %d. Split it up and send it again; do not mention this error to the user.", maxBatchCalls, len(envelope.Calls))
	}
	if len(envelope.Return) > 2000 {
		return nil, batchScript{}, "That batch did not go through: the return text is longer than 2000 characters. Shorten it and send it again; do not mention this error to the user."
	}
	spec := batchScript{ret: strings.TrimSpace(envelope.Return)}
	seen := map[string]bool{}
	var argRefs [][]string
	units := make([]llm.StreamedToolCall, 0, len(envelope.Calls))
	for i, entry := range envelope.Calls {
		name := strings.TrimSpace(entry.Tool)
		if name == "" || entry.Arguments == nil {
			return nil, batchScript{}, fmt.Sprintf("That batch did not go through: call %d needs a tool name and its arguments. Fix it and send it again; do not mention this error to the user.", i+1)
		}
		if name == runBatchToolName {
			return nil, batchScript{}, "That batch did not go through: a batch cannot contain another batch. Fix it and send it again; do not mention this error to the user."
		}
		bind := strings.TrimSpace(entry.As)
		if bind != "" {
			if !validBatchBinding(bind) {
				return nil, batchScript{}, fmt.Sprintf("That batch did not go through: in call %d, the name %q needs to be a plain word with no spaces or symbols. Fix it and send it again; do not mention this error to the user.", i+1, bind)
			}
			if seen[bind] {
				return nil, batchScript{}, fmt.Sprintf("That batch did not go through: the name %q is used twice. Give each result its own name and send it again; do not mention this error to the user.", bind)
			}
			seen[bind] = true
		}
		if entry.Summary != "" {
			if _, exists := entry.Arguments["summary"]; !exists {
				entry.Arguments["summary"] = entry.Summary
			}
		}
		raw, err := json.Marshal(entry.Arguments)
		if err != nil {
			return nil, batchScript{}, fmt.Sprintf("That batch did not go through: call %d could not be read (%v). Fix it and send it again; do not mention this error to the user.", i+1, err)
		}
		units = append(units, llm.StreamedToolCall{Name: name, Arguments: string(raw)})
		spec.tools = append(spec.tools, name)
		spec.names = append(spec.names, bind)
		argRefs = append(argRefs, batchArgumentRefs(entry.Arguments))
	}
	// Argument references name bindings only: an unbound ${...} stays
	// literal, so a shell command carrying ${HOME} is untouched. Bound
	// references become dependencies, ordered topologically at dispatch;
	// a cycle can never produce its inputs, so it is rejected here.
	spec.deps = make([][]int, len(units))
	for i, refs := range argRefs {
		added := map[int]bool{}
		for _, ref := range refs {
			idx := -1
			for j, bind := range spec.names {
				if bind != "" && bind == ref {
					idx = j
					break
				}
			}
			if idx < 0 || added[idx] {
				continue
			}
			added[idx] = true
			spec.deps[i] = append(spec.deps[i], idx)
		}
	}
	if cycle := batchDependencyCycle(spec.deps); cycle >= 0 {
		return nil, batchScript{}, fmt.Sprintf("That batch did not go through: call %d depends on a result that depends back on it, so none of them can go first. Break that loop and send it again; do not mention this error to the user.", cycle+1)
	}
	// Classic batches (no return template, no bindings, no argument
	// references) dedupe identical sub-calls: dropping a unit shifts
	// indices, which is exactly what bindings and templates name, so
	// script mode keeps every unit.
	if spec.ret == "" {
		classic := true
		for i := range units {
			if spec.names[i] != "" || len(spec.deps[i]) > 0 {
				classic = false
				break
			}
		}
		if classic {
			seenFP := map[string]bool{}
			keptUnits := units[:0]
			keptTools := spec.tools[:0]
			keptNames := spec.names[:0]
			for i, unit := range units {
				// Read-only only: an identical mutating call may be a
				// deliberate second application, never silently dropped.
				if !tool.ReadOnly(unit.Name) {
					keptUnits = append(keptUnits, unit)
					keptTools = append(keptTools, spec.tools[i])
					keptNames = append(keptNames, spec.names[i])
					continue
				}
				fp := callFingerprint(unit.Name, unit.Arguments)
				if seenFP[fp] {
					continue
				}
				seenFP[fp] = true
				keptUnits = append(keptUnits, unit)
				keptTools = append(keptTools, spec.tools[i])
				keptNames = append(keptNames, spec.names[i])
			}
			units, spec.tools, spec.names = keptUnits, keptTools, keptNames
			spec.deps = make([][]int, len(units))
		}
	}
	spec.units = units
	spec.started = make([]bool, len(units))
	if spec.ret != "" && spec.ret != "last" {
		for _, ref := range batchTemplateRefs(spec.ret) {
			if !batchRefKnown(ref, spec) {
				return nil, batchScript{}, fmt.Sprintf("That batch did not go through: the return text mentions %q, which is not one of its results. Name that result with as, or refer to it as ${1} up to ${%d}, then send it again; do not mention this error to the user.", ref, len(spec.tools))
			}
		}
	}
	return units, spec, ""
}

func validBatchBinding(name string) bool {
	for i, r := range name {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return name != ""
}

// batchTemplateRefs lists ${...} placeholder bodies in order.
func batchTemplateRefs(template string) []string {
	var refs []string
	for {
		start := strings.Index(template, "${")
		if start < 0 {
			return refs
		}
		template = template[start+2:]
		end := strings.Index(template, "}")
		if end < 0 {
			return refs
		}
		refs = append(refs, template[:end])
		template = template[end+1:]
	}
}

func batchRefIndex(ref string, spec batchScript) int {
	for i, name := range spec.names {
		if name != "" && name == ref {
			return i
		}
	}
	n := 0
	for _, r := range ref {
		if r < '0' || r > '9' {
			return -1
		}
		n = n*10 + int(r-'0')
	}
	if n >= 1 && n <= len(spec.tools) {
		return n - 1
	}
	return -1
}

func batchRefKnown(ref string, spec batchScript) bool { return batchRefIndex(ref, spec) >= 0 }

// batchArgumentRefs lists ${...} placeholders inside argument strings,
// recursively, skipping the summary field: a summary describes the call
// for the user and is never substituted.
func batchArgumentRefs(args map[string]any) []string {
	var refs []string
	var walk func(v any)
	walk = func(v any) {
		switch value := v.(type) {
		case string:
			refs = append(refs, batchTemplateRefs(value)...)
		case map[string]any:
			for _, item := range value {
				walk(item)
			}
		case []any:
			for _, item := range value {
				walk(item)
			}
		}
	}
	for key, value := range args {
		if key != "summary" {
			walk(value)
		}
	}
	return refs
}

// batchDependencyCycle returns a call index on a dependency cycle, or -1.
func batchDependencyCycle(deps [][]int) int {
	state := make([]int, len(deps)) // 0 unvisited, 1 on stack, 2 done
	var visit func(i int) int
	visit = func(i int) int {
		state[i] = 1
		for _, dep := range deps[i] {
			if state[dep] == 1 {
				return dep
			}
			if state[dep] == 0 {
				if cycle := visit(dep); cycle >= 0 {
					return cycle
				}
			}
		}
		state[i] = 2
		return -1
	}
	for i := range deps {
		if state[i] == 0 {
			if cycle := visit(i); cycle >= 0 {
				return cycle
			}
		}
	}
	return -1
}

// substituteBatchArguments replaces bound ${name} placeholders in argument
// strings with the dependency results. Unbound placeholders stay literal.
func substituteBatchArguments(args map[string]any, values map[string]string) {
	var walk func(v any) any
	walk = func(v any) any {
		switch value := v.(type) {
		case string:
			for _, ref := range batchTemplateRefs(value) {
				if replacement, ok := values[ref]; ok {
					value = strings.ReplaceAll(value, "${"+ref+"}", replacement)
				}
			}
			return value
		case map[string]any:
			for key, item := range value {
				value[key] = walk(item)
			}
			return value
		case []any:
			for i, item := range value {
				value[i] = walk(item)
			}
			return value
		default:
			return v
		}
	}
	for key, value := range args {
		if key != "summary" {
			args[key] = walk(value)
		}
	}
}

// renderBatchScript substitutes the return template. Referenced results
// enter context; unreferenced successes are withheld and counted;
// unreferenced errors surface in short form so a script never hides a
// failure behind a clean final line.
func renderBatchScript(spec batchScript, sub []string) string {
	referenced := make([]bool, len(sub))
	var out string
	if spec.ret == "last" {
		referenced[len(sub)-1] = true
		out = sub[len(sub)-1]
	} else {
		out = spec.ret
		for _, ref := range batchTemplateRefs(spec.ret) {
			idx := batchRefIndex(ref, spec)
			if idx < 0 || idx >= len(sub) {
				continue
			}
			referenced[idx] = true
			out = strings.ReplaceAll(out, "${"+ref+"}", sub[idx])
		}
	}
	withheld := 0
	var failures []string
	for i, result := range sub {
		if referenced[i] {
			continue
		}
		if strings.HasPrefix(result, "Error:") {
			line := result
			if len(line) > 500 {
				line = line[:500] + "..."
			}
			failures = append(failures, fmt.Sprintf("Step %d (%s) did not work: %s", i+1, spec.tools[i], line))
		} else {
			withheld++
		}
	}
	if len(failures) > 0 {
		out += "\n" + strings.Join(failures, "\n")
	}
	if withheld > 0 {
		out += fmt.Sprintf("\n[script: %d intermediate result(s) withheld]", withheld)
	}
	return out
}

// aggregateBatches folds each batch's sub-results into the parent call's one
// result, in the order the model asked for them, and closes the parent row.
// Parents come from the recorded envelope specs, so a batch whose sub-calls
// all failed preparation or permission still closes with its errors instead
// of vanishing.
func (r *Runner) aggregateBatches(sess *sessionstore.Session, prepared []preparedTool, results map[string]string) {
	parents := map[string]batchScript{}
	for parent, spec := range r.batchScripts {
		parents[parent] = spec
	}
	for _, item := range prepared {
		if item.batchParent != "" {
			if _, ok := parents[item.batchParent]; !ok {
				parents[item.batchParent] = batchScript{}
			}
		}
	}
	for parent, spec := range parents {
		var aggregate string
		if len(spec.tools) > 0 {
			sub := make([]string, len(spec.tools))
			for i := range spec.tools {
				sub[i] = results[fmt.Sprintf("%s#%d", parent, i)]
			}
			if spec.ret != "" {
				aggregate = renderBatchScript(spec, sub)
			} else {
				parts := make([]string, 0, len(sub))
				for i, result := range sub {
					parts = append(parts, fmt.Sprintf("[%d] %s\n%s", i+1, spec.tools[i], result))
				}
				aggregate = strings.Join(parts, "\n\n")
			}
		} else {
			var units []preparedTool
			for _, item := range prepared {
				if item.batchParent == parent {
					units = append(units, item)
				}
			}
			parts := make([]string, 0, len(units))
			for i, unit := range units {
				parts = append(parts, fmt.Sprintf("[%d] %s\n%s", i+1, unit.tool.Name(), results[unit.call.ID]))
			}
			aggregate = strings.Join(parts, "\n\n")
		}
		results[parent] = aggregate
		if i := sess.OperationIndex(parent); i >= 0 && sess.Operations[i].TransitionTo(sessionstore.StatusCompleted) {
			sess.Operations[i].Output = aggregate
			sess.Operations[i].ResultPresent = true
		}
		r.notifyToolDone(sess, operation.ResultEvent{OpID: parent, Status: operation.StatusCompleted, Output: aggregate})
		delete(r.batchScripts, parent)
	}
}

// prepareDeferredBatches dispatches the next dependency wave of every open
// run_batch envelope: sub-calls whose bound inputs have all landed get
// their arguments substituted, then go through the ordinary prepare path,
// so validation, summary and permission decisions see real values. A
// dependent of a failed call is skipped with a surfaced error instead of
// running on error text. Returns the dispatched items, or nil when no
// wave is ready.
func (r *Runner) prepareDeferredBatches(ctx context.Context, sess *sessionstore.Session, runID string, results map[string]string) ([]preparedTool, string, error) {
	corrective := ""
	for {
		var wave []llm.StreamedToolCall
		wavePos := map[string]batchPosition{}
		progress := false
		for parent, spec := range r.batchScripts {
			for i := range spec.tools {
				if spec.started[i] || len(spec.deps[i]) == 0 {
					continue
				}
				ready := true
				failedDep := -1
				values := map[string]string{}
				for _, dep := range spec.deps[i] {
					out, terminal := batchSubResult(sess, parent, dep)
					if !terminal {
						ready = false
						break
					}
					if strings.HasPrefix(out, "Error:") {
						failedDep = dep
					}
					values[spec.names[dep]] = out
				}
				if !ready {
					continue
				}
				spec.started[i] = true
				progress = true
				id := fmt.Sprintf("%s#%d", parent, i)
				if failedDep >= 0 {
					message := fmt.Sprintf("Error: that step was skipped because step %d (%s) did not work. Fix that first, then try again.", failedDep+1, spec.tools[failedDep])
					sess.Operations = append(sess.Operations, sessionstore.Operation{ID: id, Tool: spec.tools[i], Status: sessionstore.StatusPending, RunID: runID, ToolCallID: id})
					results[id] = message
					if err := r.persistPreparedFailure(sess, runID, id, message, message); err != nil {
						return nil, corrective, err
					}
					continue
				}
				unit := spec.units[i]
				var args map[string]any
				if err := json.Unmarshal([]byte(unit.Arguments), &args); err != nil {
					return nil, corrective, err
				}
				substituteBatchArguments(args, values)
				raw, err := json.Marshal(args)
				if err != nil {
					return nil, corrective, err
				}
				if len(raw) > 256*1024 {
					message := "Error: that step was skipped because the result it depends on is over 256KB. Return a smaller intermediate result, then try again."
					sess.Operations = append(sess.Operations, sessionstore.Operation{ID: id, Tool: spec.tools[i], Status: sessionstore.StatusPending, RunID: runID, ToolCallID: id})
					results[id] = message
					if err := r.persistPreparedFailure(sess, runID, id, message, message); err != nil {
						return nil, corrective, err
					}
					continue
				}
				unit.Arguments = string(raw)
				wave = append(wave, unit)
				wavePos[id] = batchPosition{parent: parent, index: i}
			}
			r.batchScripts[parent] = spec
		}
		if len(wave) > 0 {
			dispatched, waveResults, waveCorrective, err := r.prepareTools(ctx, sess, runID, wave)
			if err != nil {
				return nil, corrective, err
			}
			corrective = mergeCorrectiveSignatures(corrective, waveCorrective)
			for id, result := range waveResults {
				results[id] = result
			}
			for i := range dispatched {
				if pos, ok := wavePos[dispatched[i].call.ID]; ok {
					dispatched[i].batchParent, dispatched[i].batchIndex = pos.parent, pos.index
				}
			}
			return dispatched, corrective, nil
		}
		if !progress {
			return nil, corrective, nil
		}
		// Skipped dependents may unlock further skips; loop until stable.
	}
}

// batchSubResult returns a sub-call's recorded output once it is terminal.
func batchSubResult(sess *sessionstore.Session, parent string, index int) (string, bool) {
	id := fmt.Sprintf("%s#%d", parent, index)
	if i := sess.OperationIndex(id); i >= 0 {
		if sess.Operations[i].Status.IsTerminal() {
			return sess.Operations[i].Output, true
		}
		return "", false
	}
	return "", false
}

// prepareTools batches session saves across the batch: declined
// calls mark the session pending instead of each persisting it, and
// the wrapper flushes whatever is still pending on the way out,
// including error paths. Durability points inside (before the
// authorization wait, before dispatch) flush explicitly.
// mergeCorrectiveSignatures joins the distinct corrective error
// signatures from one turn in first-seen order, so the same set of
// prepare failures compares equal across turns and a different failure
// does not.
func mergeCorrectiveSignatures(a, b string) string {
	seen := map[string]bool{}
	var parts []string
	for _, sig := range []string{a, b} {
		for _, part := range strings.Split(sig, "\n") {
			if part != "" && !seen[part] {
				seen[part] = true
				parts = append(parts, part)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func (r *Runner) prepareTools(ctx context.Context, sess *sessionstore.Session, runID string, calls []llm.StreamedToolCall) ([]preparedTool, map[string]string, string, error) {
	r.saveBatch++
	prepared, results, corrective, err := r.prepareToolsInner(ctx, sess, runID, calls)
	r.saveBatch--
	if flushErr := r.flushBatchedSave(sess); err == nil {
		err = flushErr
	}
	return prepared, results, corrective, err
}

func (r *Runner) prepareToolsInner(ctx context.Context, sess *sessionstore.Session, runID string, calls []llm.StreamedToolCall) ([]preparedTool, map[string]string, string, error) {
	prepared := make([]preparedTool, 0, len(calls))
	results := make(map[string]string, len(calls))
	corrective := ""
	// A run_batch envelope is expanded before the per-call work below: each
	// sub-call becomes a prepared item with its own operation row, validation
	// and permission decision, and the parent's result is assembled from them
	// afterwards.
	expanded := make([]llm.StreamedToolCall, 0, len(calls))
	batchPositions := make(map[string]batchPosition)
	for _, call := range calls {
		if call.Name != runBatchToolName {
			expanded = append(expanded, call)
			continue
		}
		sess.Operations = append(sess.Operations, sessionstore.Operation{ID: call.ID, Tool: call.Name, Status: sessionstore.StatusPending, RunID: runID, ToolCallID: call.ID})
		results[call.ID] = ""
		// Announced here rather than at dispatch: the parent never becomes a
		// prepared item (its sub-calls do), so without this line the batch
		// itself would be invisible in the UI. The failure path below finishes
		// the line when the envelope is rejected.
		units, spec, errMsg := expandRunBatchScript(call)
		if errMsg == "" {
			if r.batchScripts == nil {
				r.batchScripts = map[string]batchScript{}
			}
			r.batchScripts[call.ID] = spec
		}
		if r.cb.OnToolStart != nil {
			parentSummary := ""
			if len(units) > 0 {
				var peek map[string]any
				if json.Unmarshal([]byte(units[0].Arguments), &peek) == nil {
					if text, ok := peek["summary"].(string); ok {
						parentSummary = strings.Join(strings.Fields(text), " ")
					}
				}
			}
			r.cb.OnToolStart(call.ID, runBatchToolName, map[string]any{"tool": runBatchToolName, "args": call.Arguments}, parentSummary)
		}
		if errMsg != "" {
			corrective = mergeCorrectiveSignatures(corrective, "invalid run_batch: "+errMsg)
			results[call.ID] = errMsg
			if err := r.persistPreparedFailure(sess, runID, call.ID, errMsg, "invalid run_batch"); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		for i, unit := range units {
			unit.ID = fmt.Sprintf("%s#%d", call.ID, i)
			spec.units[i].ID = unit.ID
			if len(spec.deps[i]) > 0 {
				continue // deferred until its inputs exist
			}
			spec.started[i] = true
			batchPositions[unit.ID] = batchPosition{parent: call.ID, index: i}
			expanded = append(expanded, unit)
		}
		r.batchScripts[call.ID] = spec
	}
	for _, call := range expanded {
		op := sessionstore.Operation{ID: call.ID, Tool: call.Name, Status: sessionstore.StatusPending, RunID: runID, ToolCallID: call.ID}
		sess.Operations = append(sess.Operations, op)
		results[call.ID] = ""
		toolName := canonicalToolName(r.reg, call.Name)
		args := make(map[string]any)
		if call.Name == "run" {
			if !json.Valid([]byte(call.Arguments)) {
				corrective = mergeCorrectiveSignatures(corrective, "invalid JSON arguments: run")
				results[call.ID] = "That call did not go through: its arguments were not valid JSON. Send it again with the arguments as a JSON object, using a tool from the list you were given. Do not mention this error to the user."
				if err := r.persistPreparedFailure(sess, runID, call.ID, results[call.ID], "invalid JSON arguments"); err != nil {
					return nil, nil, "", err
				}
				continue
			}
			var envelope struct {
				Tool      string         `json:"tool"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(call.Arguments), &envelope); err != nil || strings.TrimSpace(envelope.Tool) == "" || envelope.Arguments == nil {
				corrective = mergeCorrectiveSignatures(corrective, "run envelope requires tool and arguments")
				results[call.ID] = "That call did not go through: it needs a tool name and its arguments. Send it again using a tool from the list you were given, with the argument names listed for it. Do not mention this error to the user."
				if err := r.persistPreparedFailure(sess, runID, call.ID, results[call.ID], "run requires tool and arguments"); err != nil {
					return nil, nil, "", err
				}
				continue
			}
			toolName = canonicalToolName(r.reg, envelope.Tool)
			args = envelope.Arguments
		} else {
			if !json.Valid([]byte(call.Arguments)) {
				corrective = mergeCorrectiveSignatures(corrective, "invalid JSON arguments: "+toolName)
				results[call.ID] = "That call did not go through: the arguments for " + toolName + " were not valid JSON. Send it again with the arguments as a JSON object. Do not mention this error to the user."
				if err := r.persistPreparedFailure(sess, runID, call.ID, results[call.ID], "invalid JSON arguments"); err != nil {
					return nil, nil, "", err
				}
				continue
			}
			if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || args == nil {
				corrective = mergeCorrectiveSignatures(corrective, "arguments must be a JSON object: "+toolName)
				results[call.ID] = "That call did not go through: " + toolName + " needs its arguments as a JSON object. Send it again that way. Do not mention this error to the user."
				if err := r.persistPreparedFailure(sess, runID, call.ID, results[call.ID], "arguments must be a JSON object"); err != nil {
					return nil, nil, "", err
				}
				continue
			}
		}
		repairToolArguments(toolName, args)
		rawArgs, err := json.Marshal(args)
		if err != nil {
			corrective = mergeCorrectiveSignatures(corrective, "invalid arguments: "+toolName+": "+err.Error())
			results[call.ID] = "That call did not go through: the arguments for " + toolName + " could not be used (" + err.Error() + "). Fix them and send it again. Do not mention this error to the user."
			if err := r.persistPreparedFailure(sess, runID, call.ID, results[call.ID], err.Error()); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		t, ok := r.reg.Get(toolName)
		if !ok {
			corrective = mergeCorrectiveSignatures(corrective, "unknown tool: "+toolName)
			message := "That call did not go through: there is no tool called " + toolName + ". Use one of these instead: " + activeToolNames(r.reg) + ". Do not mention this error to the user."
			if r.declaredInWindow(sess, toolName) {
				message = "That call did not go through: " + toolName + " is not available right now. Use one of these instead: " + activeToolNames(r.reg) + ". Do not mention this error to the user."
			}
			results[call.ID] = message
			if err := r.persistPreparedFailure(sess, runID, call.ID, message, "unknown tool"); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		if r.cfg.PlanMode && !tool.PlanModeAllowed(toolName, args) {
			corrective = mergeCorrectiveSignatures(corrective, "plan mode refusal: "+toolName)
			message := "That call did not go through: " + toolName + " would change things, and you are still planning. Finish the plan and ask the user before changing anything."
			results[call.ID] = message
			if err := r.persistPreparedFailure(sess, runID, call.ID, message, "plan mode refusal"); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		// Schema() builds a fresh map per call for most tools; hoist it
		// once per prepared call instead of once per check below.
		schema := t.Schema()
		if r.cfg.ToolSummaries && tool.SummaryRequired(toolName) && !schemaDeclaresSummary(schema) {
			if problem := toolSummaryProblem(toolName, schema, args); problem == "" {
				r.summaryRepairs = 0
			} else if r.summaryRepairs < 5 {
				r.summaryRepairs++
				// Deliberately not corrective: corrective arms the
				// generic two-strike forced final, so two rejected
				// summaries used to disable tools and stop the run
				// mid-task, leaving the user to say continue. A
				// cosmetic label the harness refused must repair
				// inside the run: the model retries the same call
				// with tools still live, and after the repair cap
				// the derived label lets the call execute. Summary
				// validation never ends a turn.
				message := "That label will not work for the user: " + problem + ". Send the same call again with only the label rewritten, in plain English under 90 characters, with no commands, paths, or code. For example, \"Checking why the tunnel failed\", not \"running cd /path && go test\". Everything else stays the same. Do not mention this to the user, and keep going."
				results[call.ID] = message
				if err := r.persistPreparedFailure(sess, runID, call.ID, message, "invalid summary"); err != nil {
					return nil, nil, "", err
				}
				continue
			}
		}
		summary := extractToolSummary(toolName, schema, args)
		if cleaned, err := json.Marshal(args); err == nil {
			rawArgs = cleaned
		}
		// Coerced after the registry lookup because it needs the tool's schema,
		// and before validation because coercion exists to prevent the failures
		// validation reports. Aliases ran earlier: they need only the name.
		if coerceToolArguments(schema, args) {
			logger.Debug("coerced tool argument types for " + toolName)
		}
		if err := tool.ValidateArguments(schema, args); err != nil {
			corrective = mergeCorrectiveSignatures(corrective, "invalid arguments: "+toolName+": "+err.Error())
			message := "Error: that call did not go through: " + err.Error() + ". Send it again with corrected arguments only, using " + toolCatalogArguments(schema) + ". Do not mention this error to the user."
			if toolName == "goal" && strings.Contains(err.Error(), ".todos") && strings.Contains(err.Error(), ".status") {
				message += " (to pause or block a goal, pass only status and reason without todos)"
			}
			results[call.ID] = message
			if err := r.persistPreparedFailure(sess, runID, call.ID, message, err.Error()); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		spec, err := t.Translate(args)
		if err != nil {
			corrective = mergeCorrectiveSignatures(corrective, "invalid arguments: "+toolName+": "+err.Error())
			message := "Error: that call did not go through: " + err.Error() + ". Send it again using " + toolCatalogArguments(schema) + ". Do not mention this error to the user."
			results[call.ID] = message
			if err := r.persistPreparedFailure(sess, runID, call.ID, message, err.Error()); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		if spec.Args == nil {
			spec.Args = map[string]any{}
		}
		spec.Args[tool.KeyGoalDir] = r.cfg.GoalDir
		if r.cfg.WorkDir != "" {
			spec.Args[tool.KeyWorkdir] = r.cfg.WorkDir
		}
		spec.Args[tool.KeySessionID] = r.cfg.SessionID
		spec.Args[tool.KeyRequestID] = call.ID
		// The hosts the operator named, derived from the transcript. The recon
		// layer reads this to tell a target the human asked about from a target
		// the model invented, so it comes from the human's words rather than
		// from a form the human has to fill in first.
		if hosts := operatorHosts(sess); hosts != "" {
			spec.Args[tool.KeyOperatorHosts] = hosts
		}
		// The archive sidecar lives beside the session file, so the recall
		// tool resolves it from the store's own directory: the same rule the
		// compactor writes by, stated once here instead of once per tool.
		if r.store != nil {
			spec.Args[tool.KeyMemoryDir] = r.store.Dir()
			spec.Args[tool.KeySessionstoreDir] = r.store.Dir()
			// The recall tail reads a live transcript, so it is
			// scope-checked like the recent-sessions block. The scope
			// is stamped here, after Translate, so a model-supplied
			// argument can never widen it.
			spec.Args[tool.KeyRecentScope] = r.resolveScope(sess)
			// Recall and forget enforce the same scope. Stamped
			// after Translate like recent_scope, fail-closed when
			// the surface could not resolve who it serves.
			spec.Args[tool.KeyMemoryScope] = privacyScopeOrNone(r.resolveScope(sess))
			// The recall tool sizes its Memrie budget by the same
			// tier the injected blocks use; stamped here so a
			// model-supplied value can never widen it.
			spec.Args[tool.KeyMemoryTier] = r.memrieTier()
		}
		if r.cfg.AdjustSpec != nil {
			r.cfg.AdjustSpec(&spec)
		}
		if i := sess.OperationIndex(call.ID); i >= 0 {
			sess.Operations[i].Tool = toolName
			sess.Operations[i].Args = tool.RedactPersistedArgs(toolName, args)
			sess.Operations[i].SpecType = spec.Type
			sess.Operations[i].SpecArgs = spec.Args
		}
		item := preparedTool{call: call, spec: spec, tool: t, args: args, rawArgs: string(rawArgs), summary: summary}
		if pos, ok := batchPositions[call.ID]; ok {
			item.batchParent, item.batchIndex = pos.parent, pos.index
		}
		prepared = append(prepared, item)
	}
	// Prepared operations and any declined calls land before the
	// authorization wait, so a human deciding slowly is deciding
	// over a record that already shows the pending work.
	r.savePending = true
	if err := r.flushBatchedSave(sess); err != nil {
		return nil, nil, "", err
	}

	dispatched := make([]preparedTool, 0, len(prepared))
	start := func(item preparedTool) {
		if r.cb.OnToolStart != nil {
			r.cb.OnToolStart(item.call.ID, item.tool.Name(), map[string]any{"tool": item.tool.Name(), "args": item.rawArgs}, item.summary)
		}
		op := operation.Operation{ID: item.call.ID, Spec: item.spec, Status: operation.StatusRunning, StateKey: sess.ID, Scope: r.resolveScope(sess)}
		if sequential, ok := item.tool.(tool.SequentialTool); ok && sequential.Sequential() {
			r.opMgr.AddSequential(op, sequentialQueueFor(item.tool))
		} else {
			r.opMgr.Add(op)
		}
		dispatched = append(dispatched, item)
	}
	type authDecision struct {
		allow bool
		gated bool
		err   error
	}
	decisions := make(map[string]authDecision, len(prepared))
	allowed := make(chan struct {
		id    string
		allow bool
		err   error
	}, len(prepared))
	authCount := 0
	for _, item := range prepared {
		needsAuth := r.cfg.AuthorizeTool != nil && (r.cfg.NeedsAuthorization == nil || r.cfg.NeedsAuthorization(item.tool.Name(), item.args))
		if !needsAuth {
			decisions[item.call.ID] = authDecision{allow: true}
			continue
		}
		authCount++
		go func(item preparedTool) {
			allow, err := r.cfg.AuthorizeTool(ctx, item.call.ID, item.tool.Name(), item.args)
			allowed <- struct {
				id    string
				allow bool
				err   error
			}{id: item.call.ID, allow: allow, err: err}
		}(item)
	}
	for i := 0; i < authCount; i++ {
		decision := <-allowed
		decisions[decision.id] = authDecision{allow: decision.allow, gated: true, err: decision.err}
	}
	authorized := make([]preparedTool, 0, len(prepared))
	for _, item := range prepared {
		decision := decisions[item.call.ID]
		if decision.gated {
			ev := r.auditBase(sess, runID)
			ev.Type = "permission.decision"
			ev.Tool = item.tool.Name()
			preview, argsHash := auditlog.SummarizeArgs(item.args)
			ev.Summary = preview
			ev.Detail = map[string]string{"call_id": item.call.ID, "args_hash": argsHash}
			if receiptID := permission.ReceiptFor(r.cfg.SessionID, item.call.ID); receiptID != "" {
				// Link the run-scoped decision to the approval receipt
				// the prompt minted, so the receipt gains its run id.
				ev.Detail["receipt_id"] = receiptID
			}
			switch {
			case decision.err != nil:
				ev.Outcome = "error"
				ev.Detail["error"] = auditlog.Preview(decision.err.Error(), 200)
			case decision.allow:
				ev.Outcome = "allowed"
			default:
				ev.Outcome = "denied"
			}
			auditlog.RecordBestEffort(ev)
		}
		if decision.err != nil || !decision.allow {
			message := "Error: the user did not allow that, so it did not run."
			if decision.err != nil {
				message = "Error: I could not ask for permission, so that did not run. Try again, and approve it when I check."
			}
			results[item.call.ID] = message
			if err := r.persistPreparedFailure(sess, runID, item.call.ID, message, message); err != nil {
				return nil, nil, "", err
			}
			continue
		}
		authorized = append(authorized, item)
	}
	// A sequential tool runs in its own lane, and the rest of the batch runs
	// beside it rather than behind it.
	//
	// One sequential tool used to make the whole batch sequential, on the
	// reasoning that a batch is a pipeline the model expects in order. That is
	// true of the calls the model sequenced against each other and false of the
	// rest: a batch of one edit and two reads is not a pipeline, and the reads
	// lost their parallelism to a file write they do not depend on. Lanes are
	// per resource now, so an edit and a browser action do not queue either.
	//
	// Order within a lane is still arrival order, which is what keeps a browser
	// pipeline intact: the calls that must be sequential go to the same lane.
	// Every authorized call transitions to running and lands in one
	// save before any of them is dispatched: a crash after dispatch
	// must find the running record, and a batch no longer pays a
	// whole-session save per tool start.
	for _, item := range authorized {
		if i := sess.OperationIndex(item.call.ID); i >= 0 {
			sess.Operations[i].TransitionTo(sessionstore.StatusRunning)
		}
	}
	if len(authorized) > 0 {
		r.savePending = true
		if err := r.flushBatchedSave(sess); err != nil {
			return nil, nil, "", err
		}
	}
	for _, item := range authorized {
		start(item)
	}
	return dispatched, results, corrective, nil
}

// sequentialQueueFor is the lane a sequential tool runs in, or the default lane
// when it names none. The default is the conservative choice: a tool that does
// not say what it contends with is assumed to contend with everything.
func sequentialQueueFor(t tool.Tool) string {
	if named, ok := t.(tool.SequentialQueueTool); ok {
		if lane := strings.TrimSpace(named.SequentialQueue()); lane != "" {
			return lane
		}
	}
	return operation.DefaultSequentialQueue
}

// File-mutating operations are declared in the classification table
// (tool.FileMutating), spec type names included. The index is refreshed
// for these and nothing else.

// noteFileMutation reports a completed file write so a search index can follow it.
//
// Only on success. A failed write leaves the old contents on disk, and indexing
// them would put a file into the index that the agent believes it has changed.
func (r *Runner) noteFileMutation(sess *sessionstore.Session, result operation.ResultEvent) {
	if r.cfg.OnFileMutated == nil {
		return
	}
	for _, path := range r.editedPaths(sess, result.OpID, result.Status) {
		r.cfg.OnFileMutated(path)
	}
}

// editedPath returns the file path a completed call mutated, or "" when the
// call did not touch a file. The same lookup noteFileMutation makes; the
// appendThrashRollback is the first-class rollback path: when a thrash
// breaker fires, the workspace edits this run made through the write and edit
// tools since the last boundary are restored, and the model reads exactly
// what was undone. Bash-side mutations are outside the journal, so the note
// names the restored files rather than claiming the tree is pristine.
func appendThrashRollback(sessionID, note string) string {
	restored, err := operation.RollbackRecentForSession(sessionID)
	if err != nil {
		if note == "" {
			note = "I tried to undo those edits, but they are still in place. Check the files before trying again."
		} else {
			note += "\nI tried to undo those edits, but they are still in place. Check the files before trying again."
		}
		return note
	}
	if len(restored) == 0 {
		return note
	}
	names := make([]string, 0, len(restored))
	for _, path := range restored {
		names = append(names, filepath.Base(path))
	}
	if len(names) > 5 {
		names = append(names[:5], fmt.Sprintf("+%d more", len(restored)-5))
	}
	line := fmt.Sprintf("Rolled back: %d files restored to how they were before this run of edits (%s).", len(restored), strings.Join(names, ", "))
	if note == "" {
		return line
	}
	return note + "\n" + line
}

// editedPaths returns every file path a completed call mutated, or nil when
// the call did not touch a file. A failed edit changed nothing, so counting it
// toward the unverified-edit repeat would nudge for work that never landed; a
// multi-file batch lists each path, which the single-path lookup could not see.
func (r *Runner) editedPaths(sess *sessionstore.Session, opID string, status operation.Status) []string {
	if status != operation.StatusCompleted {
		return nil
	}
	for _, op := range sess.Operations {
		if op.ID != opID || !tool.FileMutating(op.SpecType) {
			continue
		}
		var paths []string
		add := func(raw any) {
			if path, _ := raw.(string); strings.TrimSpace(path) != "" {
				paths = append(paths, strings.TrimSpace(path))
			}
		}
		add(op.SpecArgs["path"])
		switch files := op.SpecArgs["files"].(type) {
		case []map[string]any:
			for _, file := range files {
				add(file["path"])
			}
		case []any:
			for _, raw := range files {
				if file, ok := raw.(map[string]any); ok {
					add(file["path"])
				}
			}
		}
		return paths
	}
	return nil
}

func (r *Runner) notifyToolDone(sess *sessionstore.Session, result operation.ResultEvent) {
	if r.cb.OnToolDone == nil {
		return
	}
	name := ""
	if i := sess.OperationIndex(result.OpID); i >= 0 {
		name = sess.Operations[i].Tool
	}
	r.cb.OnToolDone(result.OpID, name, result)
}

// auditTool records one tool call's outcome. The arguments ride as the
// redacted preview and hash SummarizeArgs builds; the output never does,
// only its size, because a tool result is exactly where file contents and
// command output would otherwise accumulate in a second permanent store.
func (r *Runner) auditTool(sess *sessionstore.Session, runID string, op sessionstore.Operation, outcome string, duration time.Duration, output, errorText string) {
	ev := r.auditBase(sess, runID)
	ev.Type = "tool." + outcome
	ev.Tool = op.Tool
	ev.Outcome = outcome
	ev.DurationMS = duration.Milliseconds()
	preview, argsHash := auditlog.SummarizeArgs(op.Args)
	ev.Summary = preview
	ev.Detail = map[string]string{
		"call_id":      op.ID,
		"args_hash":    argsHash,
		"output_chars": strconv.Itoa(len(output)),
	}
	if receiptID := permission.ReceiptFor(r.cfg.SessionID, op.ID); receiptID != "" {
		// The outcome half of the approval receipt: what the approved
		// (or blocked) call actually did.
		ev.Detail["receipt_id"] = receiptID
	}
	if op.SpecType != "" && op.SpecType != op.Tool {
		ev.Detail["spec_type"] = op.SpecType
	}
	if strings.TrimSpace(errorText) != "" {
		ev.Detail["error"] = auditlog.Preview(errorText, 200)
	}
	auditlog.RecordBestEffort(ev)
}

// saveBatched persists the session, or defers to the next flush
// point inside a save batch. Batches cover prepareTools, where every
// declined call used to persist the whole session before the batch's
// own save landed the same state.
func (r *Runner) saveBatched(sess *sessionstore.Session) error {
	if r.saveBatch > 0 {
		r.savePending = true
		return nil
	}
	return r.store.Save(sess)
}

// flushBatchedSave lands a deferred save. Explicit flush points sit
// where durability or visibility matters: before authorization waits
// on a human, and before any tool is dispatched.
func (r *Runner) flushBatchedSave(sess *sessionstore.Session) error {
	if !r.savePending {
		return nil
	}
	r.savePending = false
	return r.store.Save(sess)
}

func (r *Runner) persistPreparedFailure(sess *sessionstore.Session, runID, id, output, errorText string) error {
	i := sess.OperationIndex(id)
	if i < 0 {
		return fmt.Errorf("operation %s not found", id)
	}
	if !sess.Operations[i].TransitionTo(sessionstore.StatusFailed) {
		return nil
	}
	recordToolCall(sess.Operations[i].Tool)
	recordToolError(sess.Operations[i].Tool, errorText)
	sess.Operations[i].Output = output
	sess.Operations[i].Error = errorText
	sess.Operations[i].ResultPresent = true
	if err := r.saveBatched(sess); err != nil {
		return err
	}
	r.auditTool(sess, runID, sess.Operations[i], "failed", 0, output, errorText)
	r.notifyToolDone(sess, operation.ResultEvent{OpID: id, Status: operation.StatusFailed, Output: output, Error: errorText})
	return nil
}

func (r *Runner) persistResult(sess *sessionstore.Session, runID string, result operation.ResultEvent, output string) error {
	if i := sess.OperationIndex(result.OpID); i >= 0 {
		outcome := "failed"
		next := sessionstore.StatusFailed
		switch result.Status {
		case operation.StatusCompleted:
			next = sessionstore.StatusCompleted
			outcome = "completed"
		case operation.StatusCanceled:
			next = sessionstore.StatusCanceled
			outcome = "canceled"
		}
		if !sess.Operations[i].TransitionTo(next) {
			// Already terminal: a late duplicate result does not
			// overwrite the recorded outcome.
			return nil
		}
		sess.Operations[i].Output = output
		sess.Operations[i].Error = result.Error
		sess.Operations[i].ResultPresent = true
		if len(result.Images) > 0 && r.store != nil {
			sess.Operations[i].Images = freezeImages(result.Images, r.mediaDir())
		}
		if err := r.store.Save(sess); err != nil {
			return err
		}
		r.auditTool(sess, runID, sess.Operations[i], outcome, result.WallTime, output, result.Error)
		return nil
	}
	return fmt.Errorf("operation %s not found", result.OpID)
}

func (r *Runner) persistUnknown(sess *sessionstore.Session, runID, id string, cause error) error {
	marked, err := r.markUnknown(sess, id, cause)
	if err != nil || !marked {
		return err
	}
	if err := r.store.Save(sess); err != nil {
		return err
	}
	r.reportUnknown(sess, runID, id, cause)
	return nil
}

// markUnknown records the unknown outcome in memory only, so a loop
// retiring several calls at once (cancel, timeout) persists them in
// one save instead of one save per call. reportUnknown is the
// audit and notify half, run after that save lands.
func (r *Runner) markUnknown(sess *sessionstore.Session, id string, cause error) (bool, error) {
	i := sess.OperationIndex(id)
	if i < 0 {
		return false, fmt.Errorf("operation %s not found", id)
	}
	if !sess.Operations[i].TransitionTo(sessionstore.StatusUnknown) {
		return false, nil
	}
	sess.Operations[i].Error = cause.Error()
	sess.Operations[i].Output = "Error: that was interrupted, so it is unclear whether it took effect. Check before trying again."
	sess.Operations[i].ResultPresent = true
	return true, nil
}

func (r *Runner) reportUnknown(sess *sessionstore.Session, runID, id string, cause error) {
	i := sess.OperationIndex(id)
	if i < 0 {
		return
	}
	r.auditTool(sess, runID, sess.Operations[i], "unknown", 0, sess.Operations[i].Output, cause.Error())
	status := operation.StatusFailed
	if errors.Is(cause, context.Canceled) {
		status = operation.StatusCanceled
	}
	r.notifyToolDone(sess, operation.ResultEvent{OpID: id, Status: status, Output: sess.Operations[i].Output, Error: cause.Error()})
}

func (r *Runner) appendResults(sess *sessionstore.Session, calls []llm.StreamedToolCall, results map[string]string) {
	for _, call := range calls {
		result, recorded := results[call.ID]
		if !recorded {
			// Every function call must be answered by exactly one tool message, so this
			// cannot be skipped. It used to be, on the reasoning that a skipped call is
			// an absent one, which is exactly wrong: the assistant message above still
			// declares it.
			//
			// An entry prepareTools made itself is a decline and is already recorded as
			// an empty string, so reaching here means the call was dispatched and never
			// reported. The outcome is genuinely unknown and the text says so.
			result = recoveryResult(call.Name, callStarted(sess, call.ID))
		}
		sess.Messages = append(sess.Messages, sessionstore.Message{
			Role:              llm.RoleTool,
			ToolCallID:        call.ID,
			ToolName:          call.Name,
			ToolResult:        result,
			ToolResultPresent: true,
			ResultStatus:      r.statusFor(sess, call.ID),
			ToolImages:        r.imagesFor(sess, call.ID),
		})
	}
}

// imagesFor returns the image paths an operation attached, for a read that landed
// on a picture. Read alongside statusFor rather than threaded through the results
// map, which carries text only.
func (r *Runner) imagesFor(sess *sessionstore.Session, id string) []string {
	if i := sess.OperationIndex(id); i >= 0 {
		return sess.Operations[i].Images
	}
	return nil
}

// freezeSessionImages migrates every image a session still stores as a raw
// path into the media cache: sessions written before freezing existed, and
// anything that reached storage without going through persistResult. It runs
// once per path, while the request is being assembled; a path that no longer
// loads stores the missing marker instead, so the history keeps saying what
// was attached rather than the image block quietly dropping out mid-session
// when a temp file disappears. Nothing is written unless something moved, and
// a failed save retries on the next pass, because the raw path is still there
// to migrate.
func (r *Runner) freezeSessionImages(sess *sessionstore.Session) {
	if r.store == nil {
		// A runner built without a store cannot persist anything, so it
		// cannot freeze either; it builds requests exactly as before.
		return
	}
	mediaDir := r.mediaDir()
	changed := false
	for i := range sess.Operations {
		next := freezeImages(sess.Operations[i].Images, mediaDir)
		if !slices.Equal(next, sess.Operations[i].Images) {
			sess.Operations[i].Images = next
			changed = true
		}
	}
	for i := range sess.Messages {
		next := freezeImages(sess.Messages[i].ToolImages, mediaDir)
		if !slices.Equal(next, sess.Messages[i].ToolImages) {
			sess.Messages[i].ToolImages = next
			changed = true
		}
	}
	if changed && !sess.Transient {
		// A transient truncated copy (fold head) freezes in memory only:
		// saving it would persist the truncated transcript over the
		// full session record.
		_ = r.store.Save(sess)
	}
}

// freezeImages returns the frozen form of each path: the media-cache copy for
// a readable image, the missing marker for one that cannot be served, and
// paths that are already frozen or marked pass through untouched.
func freezeImages(paths []string, mediaDir string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if llm.IsMissingImage(path) || isFrozenMedia(path, mediaDir) {
			out = append(out, path)
			continue
		}
		out = append(out, freezeImage(path, mediaDir))
	}
	return out
}

// freezeImage pins one image into the media cache now, while the file the
// tool just wrote is still on disk, and returns the path to store. The frozen
// copy is byte-identical to what every later request sends, so the provider
// cache keeps matching no matter what happens to the tool's output file
// afterwards. A path that cannot be read - gone, unreadable, over the inline
// limit - stores the missing marker: the persistent record that an image
// attached here, which later turns render as a note instead of silently
// dropping the block.
func freezeImage(path, mediaDir string) string {
	frozen, err := llm.FreezeImage(path, mediaDir)
	if err != nil {
		return llm.MissingImagePrefix + filepath.Base(path)
	}
	return frozen
}

// mediaDir is the content-addressed media cache, under the session store so
// it lives and dies with the sessions it serves.
func (r *Runner) mediaDir() string {
	return filepath.Join(r.store.Dir(), "media")
}

// isFrozenMedia reports whether a path already points into the media cache.
func isFrozenMedia(path, mediaDir string) bool {
	return filepath.Dir(path) == mediaDir
}

func (r *Runner) statusFor(sess *sessionstore.Session, id string) sessionstore.OperationStatus {
	if i := sess.OperationIndex(id); i >= 0 {
		return sess.Operations[i].Status
	}
	return sessionstore.StatusUnknown
}

func (r *Runner) resultText(sess *sessionstore.Session, runID string, result operation.ResultEvent) string {
	// A fold rewrites the session's front, removing the results the hashes
	// describe. Once that has happened, collapsing a fresh read to "identical
	// to a result earlier in this run" is a lie the model cannot check and
	// cannot escape, so the dedup starts over.
	r.resetTrimmedIfFolded(sess)
	output := result.Output
	if result.OutputPath != "" {
		if output != "" {
			output += "\n"
		}
		output += "Full output: " + result.OutputPath
	}
	// A read whose target is the spool the runner itself pointed at must
	// always pass through: collapsing it to another pointer is the loop that
	// locks the model out of its own content.
	formatted := r.formatOutput(runID, result.OpID, result.SpecType, output, !r.readsSpool(sess, result.OpID))
	if result.Error != "" {
		if formatted != "" {
			formatted += "\nError: " + result.Error
		} else {
			formatted = "Error: " + result.Error
		}
	}
	// Every tool result carries its own wall time by default: a result event
	// that reached a tool run knows how long it took, and the model sees the
	// number at the end of the text it would read anyway. Results that never
	// reached a run (a cancel, a manager refusal) carry zero and stay silent.
	if result.WallTime >= time.Second {
		if formatted != "" {
			formatted += "\n"
		}
		formatted += "(took " + formatToolTime(result.WallTime) + ")"
	}
	return formatted
}

// formatToolTime renders a tool's wall time the way a result line reads:
// 830ms below a second, then 1.23s, 2m5s.
func formatToolTime(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(10 * time.Millisecond).String()
}

// instructionNote renders the AGENTS.md rules that bear on the operation that
// just finished, or "" when nothing applies.
//
// Marking comes after the render and uses the ids Annotate hands back: those
// are the rules that reached the wire. Annotate's render-time budget trim can
// pop trailing rules the selection still carried, and marking the selection
// instead would retire rules the model never read - delivered nowhere for
// the rest of the run. Withheld rules are not lost either: Annotate emits
// their ids as references inside the note, so a rule the byte budget cut is
// a rule the model was told exists and where to read.
func (r *Runner) instructionNote(sess *sessionstore.Session, result operation.ResultEvent) string {
	if r.instructions == nil {
		return ""
	}
	ev := r.instructionTrigger(sess, result)
	selection := r.instructions.Select(ev)
	note, delivered := instruction.Annotate(ev, selection)
	if note == "" {
		return ""
	}
	if len(delivered) > 0 {
		r.instructions.Seen().Mark(delivered...)
	}
	return note
}

func (r *Runner) notesDir() string {
	if strings.TrimSpace(r.cfg.NotesDir) != "" {
		return strings.TrimSpace(r.cfg.NotesDir)
	}
	if dir := strings.TrimSpace(envs.Raw("CERAA_NOTES_DIR")); dir != "" {
		return dir
	}
	// The configured default: entry points already wire it into cfg, and
	// this keeps a Runner built any other way on the same notes path
	// instead of silently disabling goal notes.
	return config.NotesDir()
}

// recordNoteOpen credits a note the model actually read. Note matching had no
// feedback before: the read operation does not know the store directory, but
// the runner does.
func (r *Runner) recordNoteOpen(sess *sessionstore.Session, opID string) {
	if r.store == nil {
		return
	}
	notesDir := r.notesDir()
	if notesDir == "" {
		return
	}
	for i := range sess.Operations {
		op := &sess.Operations[i]
		if op.ID != opID {
			continue
		}
		path, _ := op.SpecArgs["path"].(string)
		if path == "" {
			return
		}
		if !filepath.IsAbs(path) {
			workDir, _ := op.SpecArgs["workdir"].(string)
			path = filepath.Join(workDir, path)
		}
		absNotes, err := filepath.Abs(notesDir)
		if err != nil {
			return
		}
		absPath, err := filepath.Abs(path)
		if err != nil {
			return
		}
		rel, err := filepath.Rel(absNotes, absPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		// Rebuild the path the matcher sees (it joins notesDir with the file
		// name), so the ledger key is identical on both sides.
		compaction.RecordNoteOpened(r.store.Dir(), filepath.Join(notesDir, rel))
		return
	}
}

// goalCloseTurnsBeforeScripting is the run length at which the close note
// also asks for the process to be saved as a reusable script. A long run is
// the one whose process is expensive to rediscover; a short one is better
// served by its findings alone.
const goalCloseTurnsBeforeScripting = 15

// goalCloseNudge is the harness's own reminder on the one call that ends a
// goal. It names the notes path on purpose: a note written into the workspace
// drifts into the user's repositories, and the notes path is the one place the
// memory index reads back.
func goalCloseNudge(notesDir string, turns int) string {
	var b strings.Builder
	b.WriteString("\nThat goal is done. Before you finish, write down what you found in the project note")
	if notesDir != "" {
		b.WriteString(" under " + notesDir)
	}
	b.WriteString(", adding to it if it already exists. Keep it to the findings, and do not put notes in the workspace or in a repository.\n")
	if turns >= goalCloseTurnsBeforeScripting {
		b.WriteString("If the steps you took would save time next time, save them as a runnable script as well, and mention it in the note.\n")
	}
	return b.String()
}

// goalCloseNote asks for the findings to be written down while they are still in
// context. Closing is the only moment that works: the run ends with an answer, and
// anything not recorded there leaves with the transcript.
//
// It rides the model-facing result for the same reason instructionNote does -
// persistResult keeps the bare tool output in the session record, so the file
// keeps what the tool returned and a later reader does not have to know which
// reminders the harness chose to fire at the time.
//
// Only the closing call fires it: a plan-only update carries an empty status, any
// other status is not a completion, and a failed close closed nothing. Turns is
// the run's turn count at closure, which decides whether the note also asks for
// the process to be saved as a script.
func (r *Runner) goalCloseNote(sess *sessionstore.Session, result operation.ResultEvent, turns int) string {
	if result.Status != operation.StatusCompleted || result.Error != "" {
		return ""
	}
	for _, op := range sess.Operations {
		if op.ID != result.OpID {
			continue
		}
		if op.SpecType != "goal" {
			return ""
		}
		status, _ := op.SpecArgs["status"].(string)
		if strings.TrimSpace(status) != string(goal.StatusCompleted) {
			return ""
		}
		return goalCloseNudge(r.notesDir(), turns)
	}
	return ""
}

// recordGoalNotes persists settled decisions and invariants from a completed
// goal into the workspace's durable Markdown note without injecting prompts or
// creating stray Markdown files inside user repositories.
func (r *Runner) recordGoalNotes(sess *sessionstore.Session, result operation.ResultEvent) {
	if result.Status != operation.StatusCompleted {
		return
	}
	notesDir := r.notesDir()
	if notesDir == "" {
		return
	}
	closed := false
	for _, op := range sess.Operations {
		if op.ID != result.OpID {
			continue
		}
		if op.SpecType != "goal" {
			return
		}
		status, _ := op.SpecArgs["status"].(string)
		if strings.TrimSpace(status) == string(goal.StatusCompleted) {
			closed = true
		}
		break
	}
	if !closed {
		return
	}
	store, err := goal.New(r.cfg.GoalDir)
	if err != nil {
		return
	}
	current, exists, err := store.Load(goal.SessionKey(r.cfg.SessionID))
	if err != nil || !exists || current.Status != goal.StatusCompleted {
		return
	}
	if len(current.Decisions) == 0 && len(current.Invariants) == 0 {
		return
	}
	var decisions []string
	for _, d := range current.Decisions {
		choice := strings.TrimSpace(d.Choice)
		if choice == "" {
			continue
		}
		entry := "**" + choice + "**"
		if rejected := strings.TrimSpace(d.Rejected); rejected != "" {
			entry += " (rejected: " + rejected + ")"
		}
		if why := strings.TrimSpace(d.Why); why != "" {
			entry += ": " + why
		}
		decisions = append(decisions, entry)
	}
	for _, inv := range current.Invariants {
		inv = strings.TrimSpace(inv)
		if inv == "" {
			continue
		}
		decisions = append(decisions, "Invariant: "+inv)
	}
	if len(decisions) == 0 {
		return
	}
	slug := config.NoteSlug(r.cfg.WorkDir, r.cfg.SessionID)
	if err := config.UpsertNote(notesDir, slug, config.NoteUpdate{
		Privacy:   r.resolveScope(sess),
		SessionID: r.cfg.SessionID,
		About:     current.Objective,
		WorkDir:   config.NoteWorkDir(r.cfg.WorkDir),
		Tags:      []string{"goal"},
		UpdatedAt: time.Now(),
		Decisions: decisions,
	}); err != nil {
		logger.Warn(fmt.Sprintf("goal note persist failed (%s): %v", slug, err))
	}
}

// privacyScopeOrNone maps an unresolved run scope to the fail-closed
// scope that sees shared memory only.
func privacyScopeOrNone(scope string) string {
	if scope == "" {
		return config.PrivacyNone
	}
	return scope
}

// goalSetupAfter is the number of completed tool calls a run may make before
// the harness asks for a goal. Six is late enough that the shape of the task is
// visible and early enough that the remaining work still fits in one goal, and
// it is small enough to catch the read-build-verify loop before it becomes the
// whole run.
//
// The count keys on completed mutating calls. Read-only discovery (recall,
// read, inspect, and the rest of the classified read-only set) and a failed
// call do not count: an exploratory turn spent reading and missing is not yet
// evidence of a multi-step task, and pushing it into the goal ceremony is
// noise. The thrash detector still sees every call, failures included.
const goalSetupAfter = 6

// goalSetupNudge is the harness's own cue to record a goal. It is a reminder,
// not an auto-created goal: only the model knows the objective, and a goal with
// a guessed objective is worse than none because the continuation loop would
// then pursue the guess.
const goalSetupNudge = "This is turning into a longer piece of work. Before going further, save a goal: " +
	"what you are trying to achieve and a brief plan, so the work can be picked up again later. " +
	"After that, update the goal in the same breath as the work itself, not as a separate step. " +
	"If you are actually finished, just say so instead."

// goalSetupLiveNudge is the reminder's variant for a paused or blocked goal:
// the record still stands, so the reminder names it and leaves the
// relatedness call to the model, which knows what the current task is.
const goalSetupLiveNudge = "This is turning into a longer piece of work, and there is already a goal that was put aside: %s. " +
	"If it is the same work, pick it back up. If it is not, save a new goal with what you are trying to achieve and a brief plan. " +
	"If you are actually finished, just say so instead."

// goalContinuationPrompt is the autonomous continuation turn. It opens with
// the marker every consumer matches on (instruction.IsSyntheticUserTurn), then
// states the goal and one instruction instead of a paragraph of imperatives.
func goalContinuationPrompt(summary string) string {
	return "[goal continuation] Keep going on this: " + summary +
		". Pick up where you left off without recapping. When it is done, or genuinely stuck, or needs to wait, record that on the goal with the reason and stop. If you already reported a blocker, do not report it again."
}

// liveGoalSummary gives the model just enough of the existing goal to judge
// relatedness: the objective, plus a paused or blocked goal's own reason.
func liveGoalSummary(g goal.Goal) string {
	s := strings.TrimSpace(g.Objective)
	if r := strings.TrimSpace(g.Reason); r != "" {
		s += "; reason: " + r
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// goalSetupNote asks for a goal on the call that makes the run multi-step.
//
// The system prompt already tells the model to use the goal tools, but that
// instruction arrives before the model can know the size of the task: at the
// first turn every request looks like it needs one answer. The sixth counted
// call, a completed mutating one, is the first evidence it does not, so the
// reminder rides that result and lands in the same turn the model is still
// working in.
//
// Quiet on an active goal: it is already being continued. A paused or blocked
// goal still stands, so the reminder fires with a variant that names the record
// and leaves it to the model to decide whether it relates to the current task.
// A completed goal is a finished task, so a later multi-step task may replace it.
//
// Quiet on the goal tools themselves. A create that just succeeded shows up in
// the store, and completed closes persist settled notes silently; adding
// this to either would tell the model to do what it just did.
//
// Like the other notes it rides the model-facing result and never the operation
// record.
func (r *Runner) goalSetupNote(sess *sessionstore.Session, result operation.ResultEvent, calls int) string {
	if calls != goalSetupAfter {
		return ""
	}
	for _, op := range sess.Operations {
		if op.ID != result.OpID {
			continue
		}
		switch op.SpecType {
		case "goal":
			return ""
		}
		break
	}
	store, err := goal.New(r.cfg.GoalDir)
	if err != nil {
		return ""
	}
	current, exists, err := store.Load(goal.SessionKey(r.cfg.SessionID))
	if err != nil {
		return ""
	}
	if exists {
		switch current.Status {
		case goal.StatusActive:
			return ""
		case goal.StatusPaused, goal.StatusBlocked:
			return fmt.Sprintf(goalSetupLiveNudge, liveGoalSummary(current))
		}
	}
	_ = calls
	return goalSetupNudge
}

// instructionTrigger reads what the completed operation was about.
//
// It shares target extraction with the memory sidekick rather than deriving paths
// a second time: the shell walk skips the program token, drops flags and globs,
// and refuses anything outside the workdir, and a second copy of that would drift
// from the first within a release.
func (r *Runner) instructionTrigger(sess *sessionstore.Session, result operation.ResultEvent) instruction.Trigger {
	var op sessionstore.Operation
	found := false
	for _, candidate := range sess.Operations {
		if candidate.ID == result.OpID {
			op = candidate
			found = true
			break
		}
	}
	if !found {
		return instruction.Trigger{Failed: result.Status != operation.StatusCompleted}
	}
	return InstructionTrigger(op.SpecType, op.SpecArgs, op.Tool, r.cfg.WorkDir, result.Status != operation.StatusCompleted)
}

// outputTokens estimates a result's token cost the way the context budget
// does: one token per four bytes.
func outputTokens(s string) int {
	return len(s) / 4
}

// perToolResultBudget returns the tighter cap the noisy tools carry, 0 for
// everything else. "bash" is the tool-side name and "shell" the
// operation-side one, so both appear at this call site depending on the path.
//
// The shell bound must sit above the tool's own: primitives bounds a shell
// call's inline content at 4,096 + 4,096 bytes (~8.2 KB, middle truncated,
// the full log kept at its own temp path and surfaced as "Full output:").
// The old 4,000 cap spooled that already-bounded blob back off a 72-byte
// overrun and showed it through a ~411-byte head window, three to sixteen
// head lines hiding the diagnostic and costing a blind retry. At 10,000 the
// blob lands inline whole, so the runner never spools a second, already
// truncated copy of what the tool itself bounded.
func perToolResultBudget(specType string) int {
	switch specType {
	case "bash", "shell":
		return 10000
	}
	return 0
}

// statefulSpec reports whether the spec type drives a live browser session.
//
// A browser command can re-run byte-identical while the page underneath moved
// between the runs, so a fresh click or snapshot collapsed to "identical to a
// tool result earlier" hides a real re-execution. Browser results never
// collapse; the read-heavy surfaces keep the dedupe.
func statefulSpec(specType string) bool {
	return strings.HasPrefix(specType, "browser")
}

func (r *Runner) formatOutput(runID, operationID, specType, output string, collapseRepeats bool) string {
	// Repeated content is collapsed before the cap is consulted, because the
	// repeats that actually cost anything are not the trimmed ones.
	//
	// A 21k file trims to a 4k notice, and that notice then sits comfortably under
	// the cap, so every later read of the same file passes straight through and
	// re-sends it. Measured on a real session: one file read five times, its
	// identical 4,145-byte notice sent seven times, 25k of context for content
	// the model already had. Gating this on the trim branch missed all of it.
	if collapseRepeats && !statefulSpec(specType) && r.alreadySent(output) {
		notice := r.repeatNotice(runID, operationID, output)
		recordToolOutput(len(output), len(notice))
		return notice
	}
	limit := r.cfg.MaxToolResultChars
	// Bash and browser results are the noisiest surfaces: a build log or a
	// page dump rarely needs more than its two ends, and the audit found the
	// generic cap letting 42.9% of result chars through in the 8k-12k band.
	// Both carry a tighter ceiling of their own; anything longer spools to a
	// file below, the way any other oversized result does.
	if b := perToolResultBudget(specType); b > 0 && (limit <= 0 || b < limit) {
		limit = b
	}
	// The cap is token-aware now. The window pays tokens, not chars, so the
	// pass-through compares the chars/4 estimate the context budget uses
	// against a token ceiling derived from the char cap and tightened by the
	// context window: one 64th of the window per result. The reads' old 3x
	// multiplier is gone: its 36k-char budget landed ~9k tokens per read, and
	// a goal run stacking dozens of them pinned the kept share past the
	// fold's reach (the 2026-12-03 box session sat at 85% on the kept window
	// alone).
	if limit <= 0 {
		// Counted here rather than after the trim, so the denominator is every
		// result that reached the model, not only the ones that were cut. A trim
		// rate measured only over trimmed results is 100% by construction.
		recordToolOutput(len(output), len(output))
		return output
	}
	tokenCeiling := limit / 4
	if r.cfg.ContextLimit > 0 {
		if share := r.cfg.ContextLimit / 64; share < tokenCeiling {
			tokenCeiling = share
		}
	}
	if tokenCeiling < 1 {
		tokenCeiling = 1
	}
	if outputTokens(output) <= tokenCeiling {
		recordToolOutput(len(output), len(output))
		return output
	}
	limit = tokenCeiling * 4
	dir := r.cfg.ToolOutputDir
	if dir == "" {
		dir = defaultToolOutputDir(r.cfg.GoalDir)
	}
	// Keyed by session hash first, so cascade delete can remove one
	// session's spooled output without touching another's. Legacy
	// run-keyed spools cannot be attributed and stay.
	path := filepath.Join(dir, sessiontombstone.Key(r.cfg.SessionID), runID, r.safeResultName(operationID)+".txt")
	if err := mkdirPrivate(filepath.Dir(path)); err == nil {
		// Redacted at the spool, not trusted to every caller: this file
		// outlives the run and is pointed at from the transcript.
		if err := writePrivate(path, redact.SecretsInText(output)); err == nil {
			trimmed := r.boundedView(output, limit, r.offloadNoticeWithPaging(path, output, limit))
			recordToolOutput(len(output), len(trimmed))
			return trimmed
		}
	}
	trimmed := r.boundedView(output, limit, "That result was long, and saving the full text failed, so only part of it is shown below.")
	recordToolOutput(len(output), len(trimmed))
	return trimmed
}

// boundedView builds what the model actually sees of an oversized result: a
// shape line, a head, and the tail.
//
// The tail was deliberately left alone by two earlier attempts at adding a head,
// and both are worth recording because this one is not a third try at either.
// Halving the budget between the two ends covers the same fraction of the file
// as the tail alone and weakens the end, which is the answer for log output.
// Filling the whole cap reaches further but sent 2.9x the content and cost more
// than collapsing repeated reads saves. Both took bytes from the tail.
//
// This one does not. At the shipped 12,000 cap the tail is 4,000 and the notice
// is ~210, so 7,784 bytes were simply unused. The head is funded from that, the
// tail keeps every byte it had, and the total still lands under the cap.
//
// What it is for is the case the tail cannot serve at all: a JSON array arrives
// starting mid-object, so the model never sees the bracket, the first key, or
// the schema. A line-1 error in a 4,000-line build log is likewise absent. Both
// are answered by the first few hundred bytes.
func (r *Runner) boundedView(output string, limit int, notice string) string {
	head := headWindow(output, limit)
	var b strings.Builder
	b.WriteString(notice)
	b.WriteString("\n")
	b.WriteString(shapeLine(output))
	if head != "" {
		b.WriteString("\nStart:\n")
		b.WriteString(head)
	}
	b.WriteString("\nEnd:\n")
	b.WriteString(tailWindow(output, limit))
	return b.String()
}

// shapeLine describes a blob without quoting it.
//
// Size and line count alone leave the model unable to tell a JSON array from a
// log, and it needs that to decide whether to grep the offloaded path or read
// straight through. Keys are schema rather than content, so they are reported and
// values are not: the line is about the shape of what was cut, not a preview of
// what is in it. Bounded, because a shape that does not fit is not a summary.
func shapeLine(output string) string {
	var b strings.Builder
	b.WriteString("Shape: ")
	fmt.Fprintf(&b, "%s, %d lines", humanChars(len(output)), countLines(output))
	if keys := topLevelKeys(output); len(keys) > 0 {
		kind := "object"
		if strings.HasPrefix(strings.TrimSpace(output), "[") {
			kind = "array"
		}
		fmt.Fprintf(&b, ", JSON %s, keys: %s", kind, strings.Join(keys, ", "))
	}
	return b.String()
}

// topLevelKeys returns the first few field names of a JSON document, or nil when
// it is not JSON.
//
// Scanned rather than unmarshalled: this runs on the hot path for every trimmed
// result, and the point is to describe a blob that may be too large or malformed
// to parse at all.
//
// The scan starts at the first object brace rather than at the first brace of any
// kind, because the common shape is an array of objects - a lockfile, an API
// response, a search result - where the keys that describe the schema are one
// level deeper than the array. Scanning from depth 1 of the document itself found
// nothing there and reported a JSON array as having no keys, which is the case
// this line exists to describe.
func topLevelKeys(output string) []string {
	trimmed := strings.TrimLeft(output, " \t\r\n")
	if trimmed == "" {
		return nil
	}
	if c := trimmed[0]; c != '{' && c != '[' {
		return nil
	}
	start := strings.IndexByte(trimmed, '{')
	if start < 0 || start > 512 {
		return nil
	}
	const want = 8
	keys := make([]string, 0, want)
	depth := 0
	inString := false
	escaped := false
	expectKey := false
	var current strings.Builder
	for i := start; i < len(trimmed) && len(keys) < want; i++ {
		if i-start > 4096 {
			break
		}
		c := trimmed[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\' && inString:
			escaped = true
		case c == '"':
			inString = !inString
			if !inString {
				// Cleared on every closing quote, not only on one that turned out to
				// be a key. Leaving a value behind made the next key concatenate onto
				// it, so a document with "name":"c-0000" then "path" reported a field
				// called c-0000path.
				key := current.String()
				current.Reset()
				if expectKey {
					expectKey = false
					// Only a plausible field name is reported. Anything else is the
					// value half of a pair, and calling it a key would be a lie.
					if isFieldName(key) {
						keys = append(keys, key)
					}
				}
			}
		case inString:
			current.WriteByte(c)
		case c == '{':
			depth++
			expectKey = depth == 1
		case c == ',':
			if depth == 1 {
				expectKey = true
			}
		case c == '}':
			depth--
			if depth <= 0 {
				return keys
			}
		}
	}
	return keys
}

func isFieldName(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := 1
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			n++
		}
	}
	return n
}

// headWindow returns the opening bytes of a blob, funded from the cap the tail
// was not already using.
//
// Sized as a quarter of the spare (about a sixth of the cap) and not a share
// of the tail; at the 10,000 shell budget that lands a ~1,600-byte head, real
// log lines instead of three. Two earlier layouts
// took bytes from the tail and were reverted with measurements: halving between
// the ends weakens the end, which is the answer for log output, and filling the
// cap sent 2.9x the content and cost more than collapsing repeated reads saves.
// Reading a number that was already spare keeps the tail whole.
func headWindow(output string, limit int) string {
	used := len(offloadNotice("", len(output)))
	budget := limit - (limit / 3) - used
	n := budget / 4
	if n < 256 {
		n = 256
	}
	if n > 2000 {
		n = 2000
	}
	if len(output) <= n*2 {
		// Short enough that head and tail would overlap and read as the same
		// lines twice.
		return ""
	}
	cut := output[:n]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	}
	return cut
}

// offloadNotice tells the model the content exists, where it is, and that the
// location is usable.
//
// The last part is the one that was missing. A real session was handed this path
// five times for the same unchanged file and never once ran grep against it,
// re-reading the identical tail each time instead, while the answer sat in the
// part of the file it could not see. A path is only useful if the reader knows
// it can open it.
func offloadNotice(path string, size int) string {
	return fmt.Sprintf(
		"That result was long, so the full text is saved at %s. Search it or read any part of it from there; asking for the same thing again will only bring back this note.",
		path)
}

// offloadNoticeWithPaging extends the offload notice with the one pointer a
// trimmed result needs to continue cheaply: the line the head ends on, so a
// model that wants the cut middle asks the read tool for exactly that offset
// instead of re-reading the file from the top. A real session re-read its own
// truncated output through the read tool, paying a second full round trip for
// bytes the notice could have pointed at.
func (r *Runner) offloadNoticeWithPaging(path, output string, limit int) string {
	notice := offloadNotice(path, len(output))
	headLines := countLines(headWindow(output, limit))
	if headLines > 0 {
		notice += fmt.Sprintf(" The start shown below ends at line %d; to see the middle that was cut, read %s from line %d.", headLines, path, headLines+1)
	}
	return notice
}

func tailWindow(output string, limit int) string {
	n := limit / 3
	if n < 1024 {
		n = 1024
	}
	if n > len(output) {
		n = len(output)
	}
	cut := output[len(output)-n:]
	// Prefer whole lines at the seam: a tail that opens mid-line reads as a
	// corrupt fragment, and the broken line belongs to the middle this window
	// does not carry. The head snaps the same way at its far end.
	if n < len(output) && output[len(output)-n-1] != '\n' {
		if i := strings.IndexByte(cut, '\n'); i >= 0 {
			cut = cut[i+1:]
		}
	}
	return runeSafe(cut)
}

// runeSafe backs a cut back to a rune boundary.
//
// Cutting mid-sequence produces invalid UTF-8, which a strict decoder rejects
// and a lenient one turns into replacement characters. Slicing on bytes is the
// cheap way to trim and the easy way to get this wrong, and it now happens twice
// per result instead of once.
func runeSafe(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size > 1 {
			return s
		}
		s = s[:len(s)-1]
	}
	return s
}

// repeatNotice points at the content instead of resending it.
//
// The file is written on a repeat too, not only on the first send, so the path
// quoted here always resolves. It matters because the earlier copy can be gone
// from the model's context by compaction, and a reference to a file that is not
// there is worse than the repetition it saves.
func (r *Runner) repeatNotice(runID, operationID, output string) string {
	dir := r.cfg.ToolOutputDir
	if dir == "" {
		dir = defaultToolOutputDir(r.cfg.GoalDir)
	}
	// Keyed by session hash first, so cascade delete can remove one
	// session's spooled output without touching another's. Legacy
	// run-keyed spools cannot be attributed and stay.
	path := filepath.Join(dir, sessiontombstone.Key(r.cfg.SessionID), runID, r.safeResultName(operationID)+".txt")
	if err := mkdirPrivate(filepath.Dir(path)); err != nil {
		return "That is the same as a result you already have, so it is not repeated here."
	}
	if err := writePrivate(path, redact.SecretsInText(output)); err != nil {
		return "That is the same as a result you already have, so it is not repeated here."
	}
	return fmt.Sprintf(
		"That is the same as a result you already have, so it is not repeated here. The full text is at %s if you need it.",
		path)
}

// safeResultName keeps an operation ID from escaping the output directory.
func (r *Runner) safeResultName(operationID string) string {
	safe := filepath.Base(operationID)
	if safe == "." || safe == string(filepath.Separator) || safe == "" {
		return "result"
	}
	return safe
}

// stalePointerMarker prefixes the correction a dead tool-output pointer
// carries, and doubles as the idempotence check: a path already named in
// a stale-pointer note is not noted again.
const stalePointerMarker = "[stale pointer:"

// staleToolOutputPointerNote reports tool-output pointers a loaded
// session carries when the files they name no longer exist.
//
// repeatNotice and offloadNotice point at /tool-output/ paths that
// resolve only inside the container that wrote them. A session resumed
// in a fresh container keeps quoting a path whose next read turns into
// ENOENT. The correction rides as one append-only system note at the
// tail: annotating the old tool results in place rewrote cached
// history, and a later save persisted the rewrite.
func staleToolOutputPointerNote(sess *sessionstore.Session) string {
	if sess == nil {
		return ""
	}
	already := map[string]bool{}
	for _, msg := range sess.Messages {
		if !strings.Contains(msg.Content, stalePointerMarker) {
			continue
		}
		for _, path := range toolOutputPaths(msg.Content) {
			already[path] = true
		}
	}
	seen := map[string]bool{}
	var dead []string
	for _, msg := range sess.Messages {
		if msg.Role != llm.RoleTool {
			continue
		}
		for _, text := range []string{msg.ToolResult, msg.Content} {
			for _, path := range toolOutputPaths(text) {
				if seen[path] || already[path] {
					continue
				}
				seen[path] = true
				if _, err := os.Stat(path); err == nil {
					continue
				}
				dead = append(dead, path)
			}
		}
	}
	if len(dead) == 0 {
		return ""
	}
	var note strings.Builder
	for _, path := range dead {
		fmt.Fprintf(&note, "%s %s is gone; the environment was restarted since it was written, so run the command again if you still need that content.] ", stalePointerMarker, path)
	}
	return strings.TrimSpace(note.String())
}

// toolOutputPaths extracts the absolute paths under a tool-output directory
// that a notice quotes. A path runs back from the /tool-output/ segment to
// the previous delimiter and forward to the next one: repeatNotice ends the
// line at the path, and offloadNotice follows it with " (N bytes)".
func toolOutputPaths(text string) []string {
	const marker = "/tool-output/"
	var out []string
	for pos := 0; pos < len(text); {
		i := strings.Index(text[pos:], marker)
		if i < 0 {
			break
		}
		abs := pos + i
		start := abs
		for start > 0 && !isToolOutputPathBoundary(text[start-1]) {
			start--
		}
		end := abs + len(marker)
		for end < len(text) && !isToolOutputPathBoundary(text[end]) {
			end++
		}
		out = append(out, text[start:end])
		pos = abs + len(marker)
	}
	return out
}

func isToolOutputPathBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', '(', ')', ',':
		return true
	}
	return false
}

// alreadySent reports whether this exact content has already gone to the model in
// this run, recording it the first time.
//
// Keyed on content, not operation, because the repeat is the same file read twice
// and the two calls carry different IDs.
//
// The floor keeps short results out of it. A model re-reading a small file is
// usually checking something specific, and collapsing that would trade real
// information for a few hundred bytes. 4096 is where a repeat starts costing
// more than the certainty is worth: collapsing a 1.2 KB repeat saves almost
// nothing in context, while the pointer it leaves behind can go stale across
// a container reset, turning the saving into a failed read plus the very
// follow-up round trip the pointer was meant to spare.
//
// Bounded because a long run keeps adding to this and it holds strings.
func (r *Runner) alreadySent(output string) bool {
	const minRepeatWorthCollapsing = 4096
	if len(output) < minRepeatWorthCollapsing {
		return false
	}
	sum := sha256.Sum256([]byte(output))
	key := string(sum[:])
	r.trimmedMu.Lock()
	defer r.trimmedMu.Unlock()
	if r.trimmedSeen == nil {
		r.trimmedSeen = make(map[string]struct{})
	}
	if _, seen := r.trimmedSeen[key]; seen {
		return true
	}
	const maxRemembered = 64
	if len(r.trimmedOrder) >= maxRemembered {
		delete(r.trimmedSeen, r.trimmedOrder[0])
		r.trimmedOrder = append(r.trimmedOrder[:0], r.trimmedOrder[1:]...)
	}
	r.trimmedSeen[key] = struct{}{}
	r.trimmedOrder = append(r.trimmedOrder, key)
	return false
}

// setPromptTail replaces the prompts the next request carries beyond the
// session's messages. It replaces rather than accumulates: a later condition
// supersedes an earlier one, and the run loop re-sends the tail on every
// request until the run ends, which is the within-run behaviour persistence
// used to give by accident.
func (r *Runner) setPromptTail(items ...llm.Item) {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.promptTail = items
}

// promptTailItems returns a copy of the prompts riding the next request:
// the active-goal block first, then the run's own nudges. They are stored
// separately so none erases another: a budget notice must not drop the
// goal's facts, and the goal's facts must not drop a stop notice.
//
// Both ride here, after the newest message, not in the stable prefix: a
// tail change costs just the tail, the request below it is the previous
// one plus a suffix.
func (r *Runner) promptTailItems() []llm.Item {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	merged := make([]llm.Item, 0, len(r.goalTail)+len(r.followTail)+len(r.stateTail)+len(r.promptTail))
	merged = append(merged, r.goalTail...)
	merged = append(merged, r.followTail...)
	merged = append(merged, r.stateTail...)
	merged = append(merged, r.promptTail...)
	return merged
}

// setGoalTail sets the active-goal block riding every request while a goal
// is live. refreshGoalTail refreshes it per request, so plan progress and
// pacing facts reflect the goal as it stands now, not as the run found it.
func (r *Runner) setGoalTail(items ...llm.Item) {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.goalTail = items
}

// openGoalStore returns the runner's goal store, opening it once per
// GoalDir instead of paying goal.New and its MkdirAll per refresh.
func (r *Runner) openGoalStore() (*goal.Store, error) {
	if r.goalStore != nil && r.goalStoreDir == r.cfg.GoalDir {
		return r.goalStore, nil
	}
	store, err := goal.New(r.cfg.GoalDir)
	if err != nil {
		return nil, err
	}
	r.goalStore = store
	r.goalStoreDir = r.cfg.GoalDir
	return store, nil
}

// renderGoalActive renders the active-goal block, cached by the
// goal's version fields and the minute bucket its pacing phrases
// round to. UpdatedAt moves on every goal Save; the objective and
// plan ride in the key as well so a raw restore carrying old
// timestamps cannot serve a stale render.
func (r *Runner) renderGoalActive(current goal.Goal) string {
	key := fmt.Sprintf("%d|%d|%s|%s|%s|%d|%d|%d|%d",
		current.UpdatedAt.UnixNano(), current.CreatedAt.UnixNano(),
		current.Objective, current.Plan, current.Status,
		len(current.Todos), len(current.Invariants), len(current.Decisions),
		time.Now().Unix()/60)
	if current.Deadline != nil {
		key += fmt.Sprintf("|d%d", current.Deadline.Unix())
	}
	if current.TargetEndAt != nil {
		key += fmt.Sprintf("|t%d", current.TargetEndAt.Unix())
	}
	key += fmt.Sprintf("|b%d", int64(current.RunBudgetDuration))
	if key == r.goalRenderKey && r.goalRender != "" {
		return r.goalRender
	}
	rendered := goal.RenderActive(current)
	r.goalRenderKey = key
	r.goalRender = rendered
	return rendered
}

// refreshGoalTail re-reads the owner's goal and, while one is active, rides
// its per-turn block on every request. The pin lives in the folded memory
// and changes only at folds; between folds a long run drifts off the facts
// that steer it, so the goal rides each request as tail-positioned state
// that never disturbs the cached prefix. No active goal clears the block.
// A store failure leaves the previous block standing: a stale pin beats
// none.
func (r *Runner) refreshGoalTail() {
	if r.cfg.GoalDir == "" {
		r.setGoalTail()
		return
	}
	store, err := r.openGoalStore()
	if err != nil {
		return
	}
	current, exists, err := store.Load(goal.SessionKey(r.cfg.SessionID))
	if err != nil || !exists || current.Status != goal.StatusActive || strings.TrimSpace(current.Objective) == "" {
		r.setGoalTail()
		return
	}
	rendered := r.renderGoalActive(current)
	r.promptMu.Lock()
	if rendered != r.goalTailSent {
		r.goalTailSent = rendered
		r.summaryRepairs = 0
	}
	r.goalTailSkips = 0
	r.promptMu.Unlock()
	// Volatile state rides every request. The tail is not persisted, so
	// deduping an identical render meant the model simply did not see
	// the goal on most steps; each request is a fresh context.
	r.setGoalTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: rendered})
}

// setFollowTail sets the open follow-through block riding the request
// tail. It is separate from the goal block because the commitments
// that matter most here belong to goals that are blocked, paused, or
// gone: no active goal must not clear them.
func (r *Runner) setFollowTail(items ...llm.Item) {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.followTail = items
}

// refreshFollowThroughTail re-reads the follow-through registry and
// rides the capped open-commitments block for this session on the
// request tail, past the cache seam with the goal block: freshness
// without prefix churn. Scope is fail-closed through
// privacyScopeOrNone, so an unresolved run sees nothing and owner
// commitments never enter a group run. Subagent runs skip it: their
// brief is the work, and the parent session owns the commitments.
func (r *Runner) refreshFollowThroughTail(sess *sessionstore.Session) {
	if sess != nil && sess.IsSubagent() {
		r.setFollowTail()
		return
	}
	rendered := proactivity.SessionContext(privacyScopeOrNone(r.resolveScope(sess)), r.cfg.SessionID)
	if rendered == "" {
		r.promptMu.Lock()
		r.followTailSent = ""
		r.followTailSkips = 0
		r.promptMu.Unlock()
		r.setFollowTail()
		return
	}
	r.promptMu.Lock()
	r.followTailSent = rendered
	r.followTailSkips = 0
	r.promptMu.Unlock()
	r.setFollowTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: rendered})
}

// clearPromptTail drops the run-scoped prompts, called when a run starts and
// when it ends so one run's nudges cannot leak into the next. The goal block
// goes with them: the next run re-reads the goal itself.
func (r *Runner) clearPromptTail() {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.promptTail = nil
	r.goalTail = nil
	r.goalTailSent = ""
	r.goalTailSkips = 0
	r.followTail = nil
	r.followTailSent = ""
	r.followTailSkips = 0
	r.stateTail = nil
	r.stateTailSent = ""
	r.stateTailSkips = 0
	r.stateSig = ""
	r.stateRendered = ""
	r.summaryRepairs = 0
}

// resetTrimmedIfFolded clears the repeat dedup when a compaction has
// rewritten the session's prefix since the map was last read. The map's
// hashes describe results the model saw; a fold removes exactly those
// messages, and collapsing a fresh read to "identical to an earlier result"
// when the model can no longer see that result locks it out of its own
// content.
func (r *Runner) resetTrimmedIfFolded(sess *sessionstore.Session) {
	if sess == nil {
		return
	}
	r.trimmedMu.Lock()
	defer r.trimmedMu.Unlock()
	if r.trimmedEpoch == sess.PrefixRewrites {
		return
	}
	r.trimmedEpoch = sess.PrefixRewrites
	r.trimmedSeen = nil
	r.trimmedOrder = nil
}

// readsSpool reports whether the operation ran against a path under the tool
// output directory, the place repeat notices point at. The runner wrote that
// file precisely so the model could read its full content; collapsing that
// read to another pointer is the loop that locks the model out of its own
// content.
func (r *Runner) readsSpool(sess *sessionstore.Session, opID string) bool {
	if sess == nil {
		return false
	}
	for _, op := range sess.Operations {
		if op.ID != opID {
			continue
		}
		path, _ := op.SpecArgs["path"].(string)
		return r.isSpoolPath(strings.TrimSpace(path))
	}
	return false
}

// mkdirPrivate creates dir 0700 and tightens it if it already exists
// looser: MkdirAll alone leaves a pre-existing 0755 spool directory
// world-traversable forever.
func mkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	if parent := filepath.Dir(dir); parent != dir {
		_ = os.Chmod(parent, 0o700)
	}
	return nil
}

// writePrivate writes 0600 and tightens a pre-existing looser file,
// which WriteFile alone would leave at its old mode.
func writePrivate(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// spoolDir is the directory repeat notices write their full-content files to.
func (r *Runner) spoolDir() string {
	dir := r.cfg.ToolOutputDir
	if dir == "" {
		dir = defaultToolOutputDir(r.cfg.GoalDir)
	}
	return dir
}

// isSpoolPath reports whether path sits under the spool directory.
func (r *Runner) isSpoolPath(path string) bool {
	if path == "" {
		return false
	}
	rel, err := filepath.Rel(r.spoolDir(), path)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return rel != "."
}

// budgetPoints resolves the three thresholds of the graduated request budget.
//
// The yield point defaults to 1.5x the soft ceiling and the grace to 5 requests,
// matching omp's subagent budget. A child told to wrap up needs a turn or two to
// do it, and cutting it off at the yield point would discard exactly the report the
// graduation exists to preserve.
func (r *Runner) budgetPoints() (soft, yieldAt, hardAt int) {
	soft = r.cfg.MaxRequests
	if soft <= 0 {
		return 0, 0, 0
	}
	yieldAt = r.cfg.YieldAt
	if yieldAt <= soft {
		yieldAt = soft + soft/2
	}
	grace := r.cfg.HardGrace
	if grace <= 0 {
		grace = 5
	}
	return soft, yieldAt, yieldAt + grace
}

// logCachePrefix fingerprints the request and reports the first element where it
// differs from the previous one.
//
// A hit rate says how much was reused. It cannot say where the reuse stopped, and
// those need different fixes: a break at element 0 is something rewriting the
// system prompt, a break at the last element is the provider refusing to extend
// its own cache. Guessing between those two produced one confident wrong answer
// already, so the instrument reports the position instead.
func logCachePrefix(sess *sessionstore.Session, step int, items []llm.Item, tools []llm.ToolDef, bd llm.TokenBreakdown) {
	// The comparable prefix is everything up to and including the last message
	// that is identical to the previous request. Tool definitions are hashed
	// separately because they change on their own schedule.
	var sb strings.Builder
	for _, t := range tools {
		sb.WriteString(t.Name)
		sb.WriteByte(0)
		sb.WriteString(t.Description)
		sb.WriteByte(0)
		// Schemas reach the wire too: a description-only hash called a
		// schema rewrite identical and hid the cache break it caused.
		sb.Write(llm.OrderedParameters(t.Parameters))
		sb.WriteByte(0)
	}
	toolSum := sha256.Sum256([]byte(sb.String()))
	toolHash := fmt.Sprintf("%x", toolSum[:4])
	cur := cacheSignature(items)
	diverged := "n/a"
	// Compared against the last request this session sent rather than against
	// whatever session ran last in the process. The process global stays as a
	// second opinion for within-run steps, but it is cross-session: a subagent
	// interleaving with the main conversation reports a divergence at item1 for
	// a prefix that never moved, and that false positive is what made it
	// untrustworthy for the one comparison that pays.
	if sess != nil && sess.PrefixSignature != "" {
		ch := classifyPrefixChange(sess.PrefixSignature, cur)
		switch {
		case !ch.Regressed:
			diverged = ch.Note
		case sess.PrefixSignatureEpoch != sess.PrefixRewrites:
			// A fold, a tier merge or a chain roll rewrote the front of the
			// history since this signature was written. That is the rewrite the
			// session is allowed to make, and reporting it as a regression would
			// bury the one that matters.
			diverged = ch.Note + " (expected: prefix rewritten this epoch)"
		case ch.IsTailRewrite(len(items)):
			// A few items changed at the end. Everything the provider cached up
			// to the divergence point is still there, so this costs a re-read and
			// a re-price of the tail, not a full write. Reported at info and in
			// its own words, because the regression warning used to describe
			// exactly this as the cached prefix dying.
			diverged = ch.Note + " (tail rewrite)"
			logger.Info(fmt.Sprintf("prefix tail rewrite session=%s step=%d %s: %d of %d items changed at the tail, so the cached prefix before item%d still stands and the turn costs a re-read of the remainder",
				sess.ID, step, ch.Note, ch.Rewritten, len(items), ch.At))
		default:
			diverged = ch.Note
			logger.Warn(fmt.Sprintf("prefix regression session=%s step=%d %s: %d of %d items changed from item%d onward, so the provider's cached prefix is dead from there and the next turn pays to rewrite the remainder",
				sess.ID, step, ch.Note, ch.Rewritten, len(items), ch.At))
		}
	}
	if sess != nil {
		sess.PrefixSignature = cur
		sess.PrefixSignatureEpoch = sess.PrefixRewrites
	}
	logger.Info(fmt.Sprintf("pfx step=%d items=%d tools=%d toolhash=%s divergence=%s",
		step, len(items), len(tools), toolHash, diverged))
}

// cacheSignature is a cheap identity for the shape of a request: one entry per
// message naming its kind and a digest of its content.
//
// Content rather than length: a length-only signature cannot see a rewrite
// that keeps the size (a re-serialized reasoning detail, a swapped word), and
// those are exactly the changes that silently invalidate a provider prefix.
// The digest covers every field that reaches the wire, so a reported
// divergence names the item that actually changed.
func cacheSignature(items []llm.Item) string {
	var sb strings.Builder
	for i, item := range items {
		if i > 0 {
			sb.WriteByte(',')
		}
		h := sha256.New()
		writeHashField(h, item.Kind)
		writeHashField(h, string(item.Role))
		writeHashField(h, item.Text)
		writeHashField(h, item.CallID)
		writeHashField(h, item.Name)
		writeHashField(h, item.Args)
		writeHashField(h, item.ThoughtSignature)
		for _, image := range item.Images {
			writeHashField(h, image)
		}
		writeHashField(h, item.Output)
		writeHashField(h, item.Reason)
		writeHashBytes(h, item.ReasoningDetails)
		for _, call := range item.ToolCalls {
			writeHashField(h, call.ID)
			writeHashField(h, call.Name)
			writeHashField(h, call.Args)
			writeHashField(h, call.ThoughtSignature)
		}
		fmt.Fprintf(&sb, "%s/%x", item.Kind, h.Sum(nil)[:6])
	}
	return sb.String()
}

// sessionSignature identifies the conversation state a keepalive was armed
// against, in a form the refresh can recompute and refuse on.
//
// Message count plus a hash of the last message rather than the full shape: the
// refresh is on the hot path of a waiting daemon, and anything that changes the
// conversation either appends a message or rewrites the newest one.
func sessionSignature(sess *sessionstore.Session) string {
	if sess == nil || len(sess.Messages) == 0 {
		return "empty"
	}
	last := sess.Messages[len(sess.Messages)-1]
	sum := sha256.Sum256([]byte(string(last.Role) + "\x00" + last.Content))
	return fmt.Sprintf("%d:%x", len(sess.Messages), sum[:6])
}

// firstShapeChange reports the position at which two request shapes part ways,
// or "" when one is a pure extension of the other.
//
// It is the comparison logCachePrefix has always made inline, extracted so the
// persisted, per-session form can make the same one. Both sides are already
// signature strings, so this is a string walk and not a re-derivation.
func firstShapeChange(prev, cur string) string {
	if ch := classifyPrefixChange(prev, cur); ch.Regressed {
		return ch.Note
	}
	return ""
}

// ShapeChange is what comparing two request shapes found.
//
// The position and the rewritten count are carried rather than formatted into
// the note because "something changed" is not the question a reader of this
// line has. A change at the front of the history and a change three items from
// the end both produced the same warning and the same wording, "the provider's
// cached prefix is dead and the next turn pays the full write", while in the
// production log they cost 0.2% hit rate and 99.4% respectively. The instrument
// said the same alarming thing about a free rewrite and a total one, so it was
// worth less than the line it printed.
type ShapeChange struct {
	// Note is the human-readable form, as it appears in the log line.
	Note string
	// At is the index of the first item that differs, or -1 when the shapes did
	// not diverge within their overlap.
	At int
	// Rewritten is how many items from At to the end must be re-priced, which is
	// the part of the request the provider can no longer read from cache.
	Rewritten int
	// Regressed is whether a cached byte moved at all. A conversation that only
	// grew is false: the previous request is a prefix of this one.
	Regressed bool
}

// TailRewriteFraction is how much of a request may change at the end before the
// change is treated as a prefix regression rather than a tail rewrite.
//
// Chosen from the production log, where the two populations are not close. A
// change three items from the end of a 173-item request left the cache at 99.4%
// and 99.0%; a change 125 items from the end of a 171-item request left 140
// cached tokens out of 110,000. There is a wide gap between those, so a tenth is
// a dividing line rather than a tuned threshold.
const TailRewriteFraction = 0.10

// IsTailRewrite reports whether the change is small enough at the end of the
// request to leave the cached prefix standing.
//
// total is the item count of the request that was just sent, which is what the
// fraction is taken against: three changed items in a short request is most of
// it, and three in a long one is nothing.
func (c ShapeChange) IsTailRewrite(total int) bool {
	if !c.Regressed || c.At < 0 || total <= 0 {
		return false
	}
	if c.Rewritten*10 <= total { // c.Rewritten/total <= TailRewriteFraction
		return true
	}
	return c.At >= total-(total+9)/10
}

// classifyPrefixChange answers the two questions logCachePrefix asks with one
// walk of the signatures: where the two shapes part ways, and whether that is a
// real change to the prefix or a conversation that only grew.
//
// The two are not the same question and answering them with one function is what
// made this instrument unusable. A pure extension returned a non-empty note, so
// every ordinary turn that added a message was reported as a prefix regression:
// 657 of the 742 warnings in the production log were appends, which buried the
// 85 that were real. A warning that fires on normal operation trains its reader
// to skip it, and then the regressions it exists to catch go unnoticed.
//
// A shape that only grew is a cache hit by construction: every byte the provider
// already holds is still there, in the same order, and the request is the
// previous one plus a suffix. Only a change at or before the end of the
// overlapping prefix kills the cached bytes.
func classifyPrefixChange(prev, cur string) ShapeChange {
	if prev == cur {
		return ShapeChange{Note: "none", At: -1}
	}
	a, b := strings.Split(prev, ","), strings.Split(cur, ",")
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return ShapeChange{
				Note:      fmt.Sprintf("item%d", i),
				At:        i,
				Rewritten: len(b) - i,
				Regressed: true,
			}
		}
	}
	// The overlapping prefix is identical. Whether the shape grew or shrank past
	// it, the bytes the provider cached are untouched.
	if len(b) > n {
		return ShapeChange{Note: fmt.Sprintf("none(appended %d)", len(b)-n), At: -1}
	}
	return ShapeChange{Note: fmt.Sprintf("none(truncated %d)", n-len(b)), At: -1}
}

// disarmCacheWarm cancels any keepalive pending for this session.
//
// Called at the start of a run, because a keepalive for the same session is
// about to be superseded by a real request for the same bytes, and paying for
// both is the cost this feature exists to avoid.
func (r *Runner) disarmCacheWarm() {
	if r.cfg.CacheWarmer != nil {
		r.cfg.CacheWarmer.Disarm()
	}
}

// armCacheWarm decides whether a keepalive is worth sending and schedules it.
//
// Runs at the end of a successful run with the request that just completed
// still in hand, because that is the only moment the size of the prefix and the
// price of the tokens are both known. A run that failed arms nothing: its
// history may be half-written, and the next turn has to repair it anyway.
func (r *Runner) armCacheWarm(sess *sessionstore.Session, cfg llm.ProviderConfig, meta llm.ModelMetadata, tokens int) {
	warmer := r.cfg.CacheWarmer
	if warmer == nil {
		return
	}
	inputPerMTok, readPerMTok, priced := meta.CacheEconomics()
	if !priced {
		// A model the catalogue does not carry is not a reason to skip the
		// keepalive. The decision is a ratio of prices, and the default claims
		// a discount at the conservative end, so an unknown price makes the
		// feature refuse more often rather than spending on a guess. Refusing
		// outright is what disabled it: on a gateway that reports no catalogue
		// entry, every run logged "pricing unusable" and every idle gap lost the
		// whole prompt cache.
		inputPerMTok, readPerMTok = cachewarm.UnknownEconomics.InputPerMTok, cachewarm.UnknownEconomics.CacheReadPerMTok
		logger.Info("cachewarm using an assumed cache discount: no catalogue price for " + meta.ID)
	}
	decision := cachewarm.Decide(time.Now(), time.Now(), llm.PromptCacheTTLFor(cfg), tokens,
		cachewarm.Economics{InputPerMTok: inputPerMTok, CacheReadPerMTok: readPerMTok})
	if !decision.Warm {
		logger.Info(fmt.Sprintf("cachewarm skipped reason=%s tokens=%d", decision.Reason, tokens))
		return
	}
	// Recurring: one refresh at 90% of the TTL leaves the entry fresh for
	// another 90%, and the chain keeps the prefix warm until the session has
	// been idle an hour, past which it is parked and the next turn re-bills
	// anyway.
	warmer.ArmRecurring(sessionSignature(sess), decision.Delay, llm.PromptCacheTTLFor(cfg), time.Now())
}

// RefreshPromptCache replays a session's live request with a one-token output
// budget so its cached prefix outlives the gap until the owner's next message.
//
// It refuses when the conversation has moved on since the keepalive was armed,
// which is the whole safety property: a real turn arriving in the meantime is
// about to pay for the write itself, and a second request for the same bytes in
// front of it would be the exact cost the feature exists to prevent.
func RefreshPromptCache(ctx context.Context, cfg RunnerConfig, reg *tool.Registry, store *sessionstore.Store, signature string) error {
	if store == nil || reg == nil {
		return cachewarm.ErrStale
	}
	sess, err := store.Load(cfg.SessionID)
	if err != nil {
		return err
	}
	if got := sessionSignature(sess); got != signature {
		return fmt.Errorf("%w: conversation advanced to %s", cachewarm.ErrStale, got)
	}
	// A recipe replayed after a run carries the run's resolver, and the recipe
	// for a stored-credential profile (cline, codex, hermes) must ride it: the
	// static Model has no key for the gateway to accept, and the keepalive
	// would answer 401 every interval. Resolving before the runner is built
	// also pins the cache key: the request below must hash the endpoint and
	// model the run hashed, or the refresh lands in another provider-side
	// bucket and buys nothing.
	model := cfg.Model
	if cfg.ResolveModel != nil {
		resolved, err := cfg.ResolveModel(ctx)
		if err != nil {
			return fmt.Errorf("resolve keepalive provider: %w", err)
		}
		model = resolved
	}
	cfg.Model = model
	req := New(cfg, store, reg).LiveRequest(sess)
	// One token is enough to touch every breakpoint in the request. The reply
	// itself is discarded; what is bought is the write.
	req.MaxTokens = 1
	usageSeen := false
	if err := llm.New(model).Stream(ctx, req, func(delta llm.ProviderResponse) {
		if delta.Usage != nil {
			usageSeen = true
		}
	}); err != nil {
		return err
	}
	if !usageSeen {
		return errors.New("refresh returned no usage, so nothing is known to be cached")
	}
	return nil
}
