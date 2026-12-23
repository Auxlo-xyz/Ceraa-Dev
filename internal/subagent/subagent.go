// Package subagent builds child runs for the task tool.
//
// It lives outside both front-ends because neither may own it: the CLI must not
// import Telegram, and a child's registry must be built the way its own
// front-end builds one (NewRegistry), or a child would get a different tool set
// from its parent.
package subagent

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/coordinator"
	"ceraa/harness/evaluation"
	"ceraa/harness/goal"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"

	"ceraa/harness/tool"
	"ceraa/internal/config"
	"ceraa/internal/logger"
)

// Factory builds child runs for the task tool.
//
// The tool layer cannot import the coordinator, which imports the tool layer, so
// the seam is a factory supplied from here: the one place that knows how a run is
// assembled, which provider is resolved, and what stores exist.
//
// A child is an ordinary run with three differences. All three are cost or safety
// decisions rather than features.
//
// It gets **no history**. The parent's transcript is never copied. Ceraa's largest
// live context was 118,599 tokens, 91.9% of it tool output, and a child that
// inherited that would pay for all of it on its first turn at the cold cache rate,
// for a subtask that usually needs three files. The brief is the whole input.
//
// Its stable system block stays **byte-identical to the parent's**. Its tool
// list is the parent's minus the two delegation tools, subagent and research:
// a child cannot delegate further, so advertising them paid their full schema
// on every child request for calls Translate would refuse. The trade is the
// shared provider cache bucket for the tools array; the saving per child
// request is the larger number. Nesting is still refused in Translate, where
// a crafted call actually executes.
//
// It gets a **request budget**, graduated rather than hard, so a confused child
// cannot spend indefinitely and still returns what it found.

// rolePrompt opens the child's first brief. It is a prompt, not
// a tool description, so usage guidance belongs here rather than in a schema.
var rolePrompt = map[string]string{
	"explore": "Look into this and report back: file paths, line numbers, and what is actually there. Do not change anything.",
	"general": "Do the whole of this job, then report what you did and what is left.",
	"review":  "Review this and report problems: correctness, security, and anything that would break. Do not fix them; say what is wrong and why.",
}

// Factory builds child runs for the task tool.
type Factory struct {
	Cfg           *config.Config
	User          string
	ParentSession string
	ProjectRoot   string
	ProviderID    string
	ProviderCfg   config.LLMProvider
	// ResolveModel is the parent's credential resolver. A subscription provider
	// such as DeepSeek authenticates from the encrypted account grant rather
	// than the profile's api key, and without this a child sends the plain key
	// and is answered 401 while the parent succeeds on the same turn.
	ResolveModel    func(context.Context) (llm.ProviderConfig, error)
	Reasoning       llm.ReasonLevel
	ParentPrompt    string
	EvaluationStore *evaluation.Store
	Store           *sessionstore.Store
	// OnChildUsage rolls a child's spend into the parent's, so a cheap fan-out and
	// an expensive one do not look identical in the event stream.
	OnChildUsage func(llm.UsageInfo)
	// WallClock bounds one child regardless of what it is doing. Backgrounding makes
	// cost worse rather than better, because a child keeps spending after the person
	// stops watching.
	WallClock time.Duration
	// NewRegistry builds the child's tool set the way its front-end builds one, so
	// a child gets the same tools as its parent. A nil seam falls back to the
	// default registry rather than failing: a child with no tools is a wasted run.
	NewRegistry func(user string) *tool.Registry
	// InstructionRules is the parent's compiled project-instruction loader. A
	// nil field is legal and means the child runs with no instruction
	// delivery, which is what every construction site did before the field
	// existed: a child that reads and writes project files had no idea what
	// AGENTS.md said its parent was held to.
	InstructionRules func() instruction.Snapshot
	// InstructionStale is the parent's staleness check for the same loader, so
	// a child recompiles the rules when the file changes under it too. Nil
	// keeps the child's snapshot frozen, the same contract the parent's nil
	// keeps.
	InstructionStale func() bool
	// NeedsAuthorization and AuthorizeTool are the parent run's permission
	// policy, inherited whole. A child must never be less gated than its
	// parent: delegation used to disable authorization entirely, so a
	// group member prompt that persuaded the model to delegate got
	// ungated bash, writes, secret use, mcp installs and scheduling.
	// Nil means the parent surface itself is ungated (local CLI owner).
	NeedsAuthorization func(name string, args map[string]any) bool
	AuthorizeTool      func(ctx context.Context, callID, name string, args map[string]any) (bool, error)
	// PrivacyScope is the parent run's memory privacy scope, inherited
	// whole: a child of a group run matches, recalls and forgets in
	// group scope, never owner. Empty is the operator-surface default
	// and reads as owner; a surface that could not resolve its scope
	// passes config.PrivacyNone.
	PrivacyScope string
	// ActorID, ActorRole, ActorSource and ChatID are the parent run's
	// audit attribution, inherited whole: a child's tool calls are the
	// parent actor's responsibility in the audit log, marked as coming
	// through a subagent. Empty is the local operator default.
	ActorID     string
	ActorRole   string
	ActorSource string
	ChatID      int64

	mu       sync.Mutex
	children map[string]*childRun
	counter  int
}

// childRun records what a child cost, so a completed and a stopped child can be
// told apart at the Hub.
type childRun struct {
	id       string
	kind     string
	requests int
	yielded  bool
	done     bool
}

var _ tool.SubagentFactory = (*Factory)(nil)

// processStamp separates this process's child ids from a previous process's,
// whose counter started over at 1.
var processStamp = strconv.FormatInt(time.Now().UnixNano(), 36)

func (f *Factory) NewSubagent(kind string) (tool.Subagent, string, error) {
	if f.Store == nil {
		return nil, "", fmt.Errorf("background work is not available here")
	}
	if _, ok := rolePrompt[kind]; !ok {
		return nil, "", fmt.Errorf("background work type %q is not known", kind)
	}
	f.mu.Lock()
	// The map is created here rather than at the construction site because a
	// nil map assignment is a panic, and every construction site that has ever
	// existed omitted it: production, the wiring test, and this one. Lazy
	// creation under the same lock that guards it cannot be beaten by a
	// construction path that forgets.
	if f.children == nil {
		f.children = make(map[string]*childRun)
	}
	f.counter++
	// The counter restarts with the process, so the id carries a per-process
	// stamp: reusing a previous process's id would overwrite that child's
	// session and make the inbox treat the new report as a redelivery.
	id := fmt.Sprintf("%s-sub-%s-%d-%s", f.ParentSession, kind, f.counter, processStamp)
	f.children[id] = &childRun{id: id, kind: kind}
	f.mu.Unlock()

	if err := f.Store.Save(&sessionstore.Session{
		ID:       id,
		ParentID: f.ParentSession,
		Version:  2,
		// The kind rides on the child's own record, so a restarted process
		// can rebuild the registry entry from disk without a second store.
		Kind:      kind,
		TaskOwner: tool.ProcessTaskOwner(),
		Messages:  []sessionstore.Message{},
	}); err != nil {
		f.mu.Lock()
		delete(f.children, id)
		f.mu.Unlock()
		return nil, "", fmt.Errorf("that background task could not be started, so it is not running. Try again in a moment.")
	}
	logger.Info(fmt.Sprintf("subagent started: id=%s kind=%s parent=%s", id, kind, f.ParentSession))
	return &childAgent{factory: f, id: id, kind: kind}, id, nil
}

// SubagentFor resumes a child by id.
//
// The same session is reused, so the child's context and therefore its warm cache
// survive. It is also re-checked against its budget on every resume: a child that
// is resumed is a child that can outlive the run which started it.
func (f *Factory) SubagentFor(id string) (tool.Subagent, error) {
	f.mu.Lock()
	child, known := f.children[id]
	f.mu.Unlock()
	var sess *sessionstore.Session
	var err error
	if known {
		sess, err = f.Store.Load(id)
		if err != nil {
			return nil, fmt.Errorf("I cannot see that background task right now. Try again in a moment.")
		}
	} else {
		// After a restart the in-memory registry is empty while the child
		// session persists on disk with its kind recorded, so a resume that
		// passes the same parent gate reconstructs the entry instead of
		// failing with "no subagent with that id".
		sess, err = f.Store.Load(id)
		if err != nil {
			return nil, fmt.Errorf("there is no background task with that id")
		}
		// A task id is not a capability. Without this a parent could name
		// another session's child and read its transcript through the brief
		// it supplies.
		if sess.ParentID != f.ParentSession {
			return nil, fmt.Errorf("that background task belongs to a different chat")
		}
		kind := sess.Kind
		if kind == "" {
			// Children saved before the kind was recorded resume as
			// general-purpose, the kind a plain task always got.
			kind = "general"
		}
		f.mu.Lock()
		if f.children == nil {
			f.children = make(map[string]*childRun)
		}
		if existing, ok := f.children[id]; ok {
			child = existing
		} else {
			child = &childRun{id: id, kind: kind}
			f.children[id] = child
		}
		f.mu.Unlock()
	}
	// A task id is not a capability. Without this a parent could name another
	// session's child and read its transcript through the brief it supplies.
	if sess.ParentID != f.ParentSession {
		return nil, fmt.Errorf("that background task belongs to a different chat")
	}
	// A resumed child is running again: clear the delivered state and
	// stamp this process as owner, so orphan recovery and the next
	// completion stamp read the new run, not the previous one.
	sess.TaskState = ""
	sess.TaskOwner = tool.ProcessTaskOwner()
	if err := f.Store.Save(sess); err != nil {
		return nil, fmt.Errorf("that background task could not be started, so it is not running. Try again in a moment.")
	}
	return &childAgent{factory: f, id: id, kind: child.kind}, nil
}

// childAgent is one child. A per-child type rather than the factory itself,
// because the factory outlives every child it creates and Run has to know which
// session it is driving.
type childAgent struct {
	factory *Factory
	id      string
	kind    string
}

var _ tool.Subagent = (*childAgent)(nil)

func (c *childAgent) Run(ctx context.Context, brief string, budget tool.RequestBudget) (tool.SubagentResult, error) {
	f := c.factory
	if f.WallClock > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.WallClock)
		defer cancel()
	}

	// The child's tool list is built the way the parent built its own, minus
	// the delegation tools it cannot use; see childRegistry.
	registry := f.childRegistry()

	runner := coordinator.New(c.runnerConfig(budget), f.Store, registry)

	// The role prompt rides the child's first brief only: a resumed child
	// already carries it in the conversation it is continuing, and repeating
	// it would shift every later prefix. It lives in the brief rather than
	// the system prompt so the child's stable system block stays
	// byte-identical to the parent's.
	first := true
	if sess, err := f.Store.Load(c.id); err == nil && len(sess.Messages) > 0 {
		first = false
	}
	// The parent's active goal constraints ride the first brief only: a
	// resumed child already carries them in the conversation it is
	// continuing, and repeating them would shift every later prefix.
	var locked string
	if first {
		locked = f.parentLocked()
	}
	result, err := runner.Run(ctx, childBrief(c.kind, brief, locked, first))
	if err != nil {
		// A child that ran out of budget returns an error, and that is not a
		// failure to report as one: the findings it had are worth more than the
		// reason it stopped.
		if result.Final != "" {
			logger.Warn(fmt.Sprintf("subagent %s ended early: %v (with findings)", c.id, err))
		} else {
			return tool.SubagentResult{}, err
		}
	}

	yielded := isBudgetStop(err)
	f.mu.Lock()
	if rec, ok := f.children[c.id]; ok {
		rec.yielded = yielded
		rec.done = true
	}
	f.mu.Unlock()
	logger.Info(fmt.Sprintf("subagent finished: id=%s kind=%s yielded=%v chars=%d", c.id, c.kind, yielded, len(result.Final)))
	return tool.SubagentResult{Final: result.Final, Yielded: yielded}, nil
}

func subagentActorSource(parent string) string {
	if parent == "" {
		return "subagent"
	}
	return parent + "/subagent"
}

func chatIDString(chatID int64) string {
	if chatID == 0 {
		return ""
	}
	return strconv.FormatInt(chatID, 10)
}

// runnerConfig is the coordinator config one child run drives.
//
// The child inherits three things it used to be denied: a compactor of its
// own, the parent's project instruction rules, and the provider's reasoning
// effort vocabulary. A child without a compactor never folded - a
// high-urgency child can take up to sixty requests, and it rode destructive
// complete-turn trims all the way - and a child without InstructionRules
// ignored every AGENTS.md rule its parent was held to while reading and
// writing the same files.
func (c *childAgent) runnerConfig(budget tool.RequestBudget) coordinator.RunnerConfig {
	f := c.factory
	return coordinator.RunnerConfig{
		SessionID:           c.id,
		Reasoning:           f.Reasoning,
		SystemPrompt:        f.ParentPrompt,
		Model:               childModelConfig(f.ProviderCfg),
		ResolveModel:        f.ResolveModel,
		ReasoningEfforts:    f.ProviderCfg.ReasoningEfforts,
		ReasoningDefault:    f.ProviderCfg.ReasoningDefault,
		ContextLimit:        f.ProviderCfg.ContextLimit,
		MaxOutputTokens:     f.ProviderCfg.MaxOutputTokens,
		WorkDir:             f.ProjectRoot,
		ToolOutputDir:       filepath.Join(f.Cfg.SessionFile, ".state", "subagent-output"),
		MaxToolResultChars:  f.Cfg.MaxToolResultChars,
		MaxConcurrentTools:  f.Cfg.MaxConcurrentTools,
		GoalDir:             f.Cfg.SessionFile,
		ModelCatalogURL:     f.Cfg.ModelCatalogURL,
		ModelCatalogCache:   f.Cfg.ModelCatalogCache,
		ModelCatalogRefresh: time.Duration(f.Cfg.ModelCatalogRefreshHours) * time.Hour,

		Compactor:        childCompactor(f),
		InstructionRules: f.InstructionRules,
		InstructionStale: f.InstructionStale,

		EvaluationStore: f.EvaluationStore,
		// The budget is the point of the child, and it is enforced in the loop rather
		// than here, because here is the only place that sees the turns a child takes
		// after compaction and continuations.
		MaxRequests: budget.Soft,
		YieldAt:     budget.YieldAt,
		HardGrace:   budget.HardAfter,
		// The child inherits the parent's permission policy exactly: same
		// gate table, same approver. A gated call in a child prompts the
		// owner the same way the parent's would, in the parent's chat.
		NeedsAuthorization: f.NeedsAuthorization,
		AuthorizeTool:      f.AuthorizeTool,
		Scope:              f.PrivacyScope,
		ActorID:            f.ActorID,
		ActorRole:          f.ActorRole,
		ActorSource:        subagentActorSource(f.ActorSource),
		ChatID:             chatIDString(f.ChatID),
		// A child exists to return one answer to its parent. The goal went
		// global, so without this a child that finds the owner's goal active
		// would continue it inside the child run instead of answering, spending
		// the goal's budget as someone who was never asked. goalclose_test.go
		// pins the same flag on its runner for the same reason.
		StopWhenIdle: true,
		Callbacks: coordinator.Callbacks{
			// The child's own verdict is not forwarded: its spend is rolled into the
			// parent's accumulator here, and the parent reconciles on the way out.
			OnUsage: func(u llm.UsageInfo, _ llm.UsageTrust) {
				if f.OnChildUsage != nil {
					f.OnChildUsage(u)
				}
			},
		},
	}
}

// isBudgetStop distinguishes "stopped at its budget" from "broke", so the parent
// is told which it got. Presenting a partial report as complete is how a model
// proceeds on a wrong belief.
func isBudgetStop(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "abandoned after") || strings.Contains(msg, "ran too long and was stopped") || strings.Contains(msg, "budget")
}

// childModelConfig is the model config a child runs on: the parent's provider
// with the cache settings carried over. A child whose request does not ask for
// the same cache behaviour its parent asked for cannot share the parent's
// cached prefix even where the provider supports it, and pays full input price
// on its first turn for a prompt that is byte-identical to the parent's.
//
// Gemini thought signatures need no carrying: FromProvider detects them from
// the model and host, so the child already asks for the same behaviour. The
// gateway flag for subscription providers arrives through ResolveModel, which
// is the parent's resolver and returns the same resolved config the parent's
// own request loop adopts.
func childModelConfig(provider config.LLMProvider) llm.ProviderConfig {
	model := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	model.PromptCacheMode = provider.PromptCacheMode
	model.PromptCacheTTL = provider.PromptCacheTTL
	model.ServiceTier = provider.ServiceTier
	return model
}

// childCompactor builds the compactor a child run folds with: the child's own
// model config, its provider's limits, and the same session directory the
// parent memories into. Nothing is shared with the parent's compactor - the
// child folds its own transcript, keyed by its own session id.
func childCompactor(f *Factory) *compaction.Compactor {
	c := compaction.New(childModelConfig(f.ProviderCfg))
	c.ContextLimit = f.ProviderCfg.ContextLimit
	c.MaxOutputTokens = f.ProviderCfg.MaxOutputTokens
	c.MemoryDir = f.Cfg.SessionFile
	c.GoalDir = f.Cfg.SessionFile
	c.ResolveModel = f.ResolveModel
	c.PrivacyScope = f.PrivacyScope
	return c
}

// childRegistry builds the child's tool set the way its front-end builds the
// parent's, then removes the two delegation tools. A child cannot delegate
// further: subagent and research both refuse at Translate when depth is set,
// so carrying their schemas on every child request bought nothing. Everything
// else stays, including question and the goal tools.
func (f *Factory) childRegistry() *tool.Registry {
	newRegistry := f.NewRegistry
	if newRegistry == nil {
		newRegistry = tool.DefaultRegistryForUser
	}
	registry := newRegistry(f.User)
	registry.Remove("subagent")
	registry.Remove("research")
	return registry
}

// childBrief assembles the user text a child run starts from. The role prompt
// rides the first brief only: a resumed child already carries it in the
// conversation it is continuing, and repeating it would shift every later
// prefix. The parent's constraints, when there are any, sit between the role
// and the task so the child reads what must hold before it reads what to do.
// The parent's brief itself is passed through untouched.
func childBrief(kind, brief, constraints string, first bool) string {
	if !first {
		return brief
	}
	role := rolePrompt[kind]
	if role == "" {
		role = rolePrompt["general"]
	}
	if constraints != "" {
		return role + "\n\n" + constraints + "\n\n" + brief
	}
	return role + "\n\n" + brief
}

// parentConstraints opens the constraint block a child inherits from its
// parent's active goal. It tells the child what holds, not why the parent is
// locked: the why lives in the goal's own record.
const parentConstraints = "These settled decisions apply to this task too. Do not go against them:"

// parentLocked renders the parent's active goal lock - the invariants and
// decisions pinning the work - as constraint lines for a child's opening
// brief. Empty when the parent has no active goal or the store cannot be
// read, so a child inherits constraints only when the parent is actually
// held to them right now. A paused, blocked or completed goal injects
// nothing: its lock is not the work in progress.
func (f *Factory) parentLocked() string {
	if f.Cfg == nil || strings.TrimSpace(f.Cfg.SessionFile) == "" || strings.TrimSpace(f.ParentSession) == "" {
		return ""
	}
	store, err := goal.New(f.Cfg.SessionFile)
	if err != nil {
		return ""
	}
	current, exists, err := store.Load(goal.SessionKey(f.ParentSession))
	if err != nil || !exists || current.Status != goal.StatusActive {
		return ""
	}
	return current.RenderLocked()
}

// Attach hands the registry a subagent tool wired to a factory built from
// this run's provider, project and stores.
//
// Attached rather than constructed in the registry because the tool layer cannot
// import the coordinator, and because a child that used a different provider or
// project from its parent would be a surprise rather than a delegation.
func Attach(registry *tool.Registry, factory *Factory) {
	task, ok := registry.Get("subagent")
	if !ok {
		logger.Warn("subagents unavailable: the subagent tool is not registered")
		return
	}
	wired, ok := task.(*tool.TaskTool)
	if !ok {
		logger.Warn("subagents unavailable: the subagent tool has an unexpected type")
		return
	}
	wired.Factory = factory
	wired.MaxConcurrent = 5
	wired.MaxDepth = 1
	if wired.WallClock == 0 {
		wired.WallClock = factory.WallClock
	}
	// The research tool fans out through the same factory: its children are
	// ordinary subagents, so one wiring point serves both.
	if research, ok := registry.Get("research"); ok {
		if rt, ok := research.(*tool.ResearchTool); ok {
			rt.Factory = factory
			if rt.WallClock == 0 {
				rt.WallClock = factory.WallClock
			}
		}
	}
}
