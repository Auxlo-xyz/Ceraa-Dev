package tui

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/harness/cachewarm"
	"ceraa/harness/compaction"
	"ceraa/harness/coordinator"
	"ceraa/harness/evaluation"
	"ceraa/harness/inbox"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/permission"
	"ceraa/harness/sessioncontrol"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal"
	"ceraa/internal/agent"
	"ceraa/internal/auditlog"
	"ceraa/internal/config"
	"ceraa/internal/paths"
	"ceraa/internal/prompt"
	"ceraa/internal/providerresolve"
	"ceraa/internal/secret"
	"ceraa/internal/subagent"
)

// SessionController is the read-only controller seam used by the TUI.
// Implementations may be local stores or an embedding application's controller;
// the TUI does not define a cross-process transport.
type SessionController interface {
	Status(context.Context, sessioncontrol.StatusRequest) (sessioncontrol.SessionStatus, error)
}

// Session is one interactive conversation on the terminal.
//
// It owns the stores, the tool registry and the runner, and it is built once and
// reused for every turn. That is the whole difference from the one-shot path:
// rebuilding per turn is fine for a single prompt and wrong for a REPL, because a
// session that is rebuilt each turn is a session that forgets.
type Session struct {
	cfg     *config.Config
	store   *sessionstore.Store
	runner  *coordinator.Runner
	render  *Renderer
	perms   *permission.Manager
	session string
	workDir string
	// readLine reads one line, used by the REPL loop and by the permission
	// prompt so both go through one path.
	readLine func(string) (string, error)

	// turnInbox is the session's front door for mid-run prompts: the REPL
	// reads lines while a turn runs and submits into here, and the runner
	// reads it at every tool boundary.
	turnInbox *inbox.Inbox

	// resolver is kept so a slash command can rebuild the runner against a
	// different provider without reloading the whole config.
	resolver   func() (llm.ProviderConfig, config.LLMProvider, error)
	registry   func() (*tool.Registry, error)
	controller SessionController

	// The keepalive warmer and the recipe it replays. The warmer is built
	// once; the recipe is recorded again on every provider rebuild, so the
	// refresh always hashes the bytes the current provider would send.
	warmMu     sync.Mutex
	warmRecipe coordinator.RunnerConfig
	warmReg    *tool.Registry
	warmerOnce sync.Once
	warmer     *cachewarm.Warmer
}

// SessionOptions configures a Session.
type SessionOptions struct {
	// Config is the resolved configuration. Required.
	Config *config.Config
	// Renderer renders the run. Required.
	Renderer *Renderer
	// SessionID is the conversation id. Empty starts a fresh one.
	SessionID string
	// ReadLine reads one line of input, used for the interactive loop and for
	// permission prompts. It is a field so both go through one path and a test can
	// drive either without a terminal.
	ReadLine func(prompt string) (string, error)
	// Controller supplies read-only lifecycle status for /status. It does not
	// change how Ctrl-C cancels a turn or how `ceraa stop` stops a process.
	Controller SessionController
}

// NewSession builds a session, opening the credential store and the file-backed
// stores the runner needs.
func NewSession(opts SessionOptions) (*Session, error) {
	cfg := opts.Config
	if cfg == nil {
		return nil, fmt.Errorf("tui: nil config")
	}
	if opts.Renderer == nil {
		return nil, fmt.Errorf("tui: nil renderer")
	}
	// Opened here, before anything can need a credential, for the same reason the
	// Telegram daemon does it: a subscription provider resolves its provider fine
	// and then fails with no credential, which reads as a broken login rather than
	// an uninitialised store.
	if err := secret.Init(paths.SecretKeyPath(), filepath.Join(paths.SessionDir(), "secrets.json")); err != nil {
		return nil, fmt.Errorf("secret store: %w", err)
	}
	if cfg.EvaluationFile == "" {
		cfg.EvaluationFile = "evaluations.json"
	}
	store, err := sessionstore.New(cfg.SessionFile)
	if err != nil {
		return nil, fmt.Errorf("session store: %w", err)
	}
	sid := opts.SessionID
	if sid == "" {
		sid = newSessionID()
	}
	s := &Session{
		cfg:        cfg,
		store:      store,
		render:     opts.Renderer,
		perms:      permission.NewManager(),
		session:    sid,
		workDir:    cfg.WorkspaceRootPath(),
		controller: opts.Controller,
	}
	s.readLine = opts.ReadLine
	if s.controller == nil {
		control, err := sessioncontrol.New(sessioncontrol.Dependencies{Store: store})
		if err != nil {
			return nil, fmt.Errorf("session control: %w", err)
		}
		s.controller = control
	}
	if err := s.build(); err != nil {
		return nil, err
	}
	return s, nil
}

// readLineFn returns the input hook, defaulting to stdin.
func (s *Session) readLineFn() func(string) (string, error) {
	if s.readLine != nil {
		return s.readLine
	}
	return defaultReadLine
}

// build assembles the registry and runner for the current provider.
//
// It is called once at construction and again whenever the provider changes, so
// that a model switch takes effect on the next turn rather than the next process.
func (s *Session) build() error {
	provider := s.cfg.ActiveLLM()
	modelConfig := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	modelConfig.PromptCacheMode = provider.PromptCacheMode
	modelConfig.PromptCacheTTL = provider.PromptCacheTTL
	modelConfig.ServiceTier = provider.ServiceTier
	modelConfig.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)

	compactor := compaction.New(modelConfig)
	compactor.ContextLimit = provider.ContextLimit
	compactor.MaxOutputTokens = provider.MaxOutputTokens
	compactor.MemoryDir = s.cfg.SessionFile
	// Stored memories still using the old "summary" JSON key converge on
	// "memory" here; best effort, and the decode side accepts the old key.
	compaction.MigrateMemoryKeysAtBoot(s.cfg.SessionFile)
	compactor.GoalDir = s.cfg.SessionFile
	// Same scheduler store the daemon fires from, so a fold carries this
	// session's set jobs across the checkpoint instead of dropping them.
	compactor.SchedulerFile = s.cfg.SchedulerFile

	resolveModel := func(ctx context.Context) (llm.ProviderConfig, error) {
		return resolveProviderModel(ctx, provider)
	}
	compactor.ResolveModel = resolveModel
	compactor.Learn = compaction.ChainLearn(compactor.Learn, internal.NoteLearner(internal.NoteLearnConfig{
		Main:       modelConfig,
		NotesDir:   config.NotesDir(),
		WorkDir:    s.workDir,
		SessionDir: s.cfg.SessionFile,
	}))
	s.resolver = func() (llm.ProviderConfig, config.LLMProvider, error) {
		return modelConfig, provider, nil
	}

	evaluationStore, err := newEvaluationStore(s.cfg)
	if err != nil {
		return err
	}

	registry := tool.DefaultRegistryForUser("cli")
	// Kept so the banner can count what a turn would actually be offered. The
	// field existed and was never assigned, so the count came back empty and the
	// row was left out.
	// Rule scoping is opt-in and off by default. Without credentials the
	// deterministic pass alone runs, which scopes every rule that names a real
	// path - no model, no network. Adding credentials asks a model for the rest
	// and the filesystem still decides what survives.
	instructionProposer, _ := internal.ProposeScopes(modelConfig)

	// Background delegation is global, terminal included: attach the
	// factory here or the registered subagent tool is inert on this
	// surface. Delivery is wired by the coordinator into the turn inbox,
	// and the runner waits for reports at turn end (no idle wake here).
	subagent.Attach(registry, &subagent.Factory{
		ParentSession:    s.session,
		ProjectRoot:      s.workDir,
		Reasoning:        llm.ReasonLevel(s.Effort()),
		ProviderID:       s.cfg.EffectiveProviderID(),
		ProviderCfg:      provider,
		ResolveModel:     resolveModel,
		ParentPrompt:     prompt.System,
		EvaluationStore:  evaluationStore,
		Store:            s.store,
		WallClock:        operation.TaskTimeout,
		NewRegistry:      tool.DefaultRegistryForUser,
		Cfg:              s.cfg,
		User:             "cli",
		InstructionRules: internal.InstructionRules(s.workDir, instructionProposer),
		InstructionStale: internal.InstructionStale(s.workDir),
		// Children inherit the terminal owner's permission policy.
		NeedsAuthorization: s.needsAuthorization,
		AuthorizeTool:      s.authorizeTool,
	})

	s.registry = func() (*tool.Registry, error) { return registry, nil }

	cfg := s.runnerConfig(sessionRunnerDeps{
		provider:            provider,
		modelConfig:         modelConfig,
		resolveModel:        resolveModel,
		compactor:           compactor,
		evaluationStore:     evaluationStore,
		instructionProposer: instructionProposer,
	})
	// The keepalive is wired like the chat surfaces: the recipe the refresh
	// replays is recorded beside this session's warmer, callbacks stripped,
	// and the warmer is the session's own. A provider rebuild replaces the
	// recipe and disarms whatever the old one armed, so a stale keepalive
	// can never replay a provider the session has moved off.
	warmer := s.cacheWarmer()
	recipe := cfg
	recipe.Callbacks = coordinator.Callbacks{}
	s.recordWarmRecipe(recipe, registry)
	warmer.Disarm()
	cfg.CacheWarmer = warmer
	// The turn inbox is created once and survives provider rebuilds, so
	// steering keeps working whichever provider the session is on.
	if s.turnInbox == nil {
		in, err := inbox.New(context.Background(), nil, 0)
		if err != nil {
			return err
		}
		s.turnInbox = in
	}
	cfg.Inbox = s.turnInbox
	s.runner = coordinator.New(cfg, s.store, registry)
	return nil
}

// sessionRunnerDeps is what one turn's runner config is built from.
//
// A struct rather than a parameter list because the literal reads nearly all of
// them, and a signature that long invites a transposed argument, which would
// wire the wrong store into the runner with nothing failing to compile.
type sessionRunnerDeps struct {
	provider            config.LLMProvider
	modelConfig         llm.ProviderConfig
	resolveModel        func(context.Context) (llm.ProviderConfig, error)
	compactor           *compaction.Compactor
	evaluationStore     *evaluation.Store
	instructionProposer instruction.Proposer
}

// runnerConfig builds the RunnerConfig for a turn.
// runnerConfig builds the RunnerConfig for a turn.
func (s *Session) runnerConfig(d sessionRunnerDeps) coordinator.RunnerConfig {
	return agent.BuildSessionRunner(agent.SessionRunnerDeps{
		SessionID:           s.session,
		Scope:               config.ScopeOwner,
		Cfg:                 s.cfg,
		Provider:            d.provider,
		Model:               d.modelConfig,
		ResolveModel:        d.resolveModel,
		Reasoning:           llm.ReasonLevel(s.Effort()),
		WorkDir:             s.workDir,
		InstructionRoot:     s.workDir,
		InstructionProposer: d.instructionProposer,
		EvaluationStore:     d.evaluationStore,
		Compactor:           d.compactor,
		Callbacks:           s.callbacks(),
		// No idle wake on the terminal: hold the turn open for
		// background reports instead of stranding them at the prompt.
		WaitForBackgroundTasks: true,
		NeedsAuthorization:     s.needsAuthorization,
		AuthorizeTool:          s.authorizeTool,
	})
}

// callbacks wires the coordinator to the renderer.

// cacheWarmer returns this session's keepalive warmer, built once. The
// refresh replays the recipe the most recent build recorded, so the keepalive
// hashes the same bytes a turn sent; with no recipe recorded yet it refuses,
// the same stale signal the daemon's keepalives carry.
func (s *Session) cacheWarmer() *cachewarm.Warmer {
	s.warmerOnce.Do(func() {
		s.warmer = cachewarm.New(func(ctx context.Context, signature string) error {
			recipe, registry := s.warmRecipeSnapshot()
			if registry == nil || recipe.SessionID == "" {
				return cachewarm.ErrStale
			}
			return coordinator.RefreshPromptCache(ctx, recipe, registry, s.store, signature)
		}, nil)
	})
	return s.warmer
}

// recordWarmRecipe keeps the config a keepalive needs, with the callbacks
// already stripped by the caller.
func (s *Session) recordWarmRecipe(recipe coordinator.RunnerConfig, registry *tool.Registry) {
	s.warmMu.Lock()
	defer s.warmMu.Unlock()
	s.warmRecipe = recipe
	s.warmReg = registry
}

func (s *Session) warmRecipeSnapshot() (coordinator.RunnerConfig, *tool.Registry) {
	s.warmMu.Lock()
	defer s.warmMu.Unlock()
	return s.warmRecipe, s.warmReg
}

// callbacks wires the coordinator to the renderer.
//
// Each callback is a one-line forward: the renderer owns presentation, so a
// change to what a run looks like never reaches the coordinator.
func (s *Session) callbacks() coordinator.Callbacks {
	return coordinator.Callbacks{
		OnContent:         s.render.Content,
		OnReasoning:       s.render.Reasoning,
		OnToolStart:       func(_, name string, args map[string]any, _ string) { s.render.ToolStart(name, args) },
		OnToolDone:        func(_, name string, res operation.ResultEvent) { s.render.ToolDone(name, res) },
		OnRetry:           s.render.Retry,
		OnCompactionStart: func() { s.render.Compaction(false, nil) },
		OnCompactionDone:  s.render.Compaction,
		OnUsage:           s.render.Usage,
		OnCost:            s.render.Cost,
		// Deliberately not wired to render.Error. The runner fires OnError for
		// every error it returns, and the loop reports the same error once the
		// turn is back, so wiring it here printed the message twice - three
		// wrapped rows, then the same three rows again - and turned an interrupt
		// into `x context canceled` followed by `interrupted`. The loop is the
		// single place a failure reaches the screen.
	}
}

// needsAuthorization is the shared gate table from harness/tool: the same
// rule the bot applies, so a tool that asks the user on Telegram asks the
// user here, and a rule that only existed in one surface would be a rule the
// other surface walks around. It stays a method so the runner wiring and its
// test keep one seam to point at.
func (s *Session) needsAuthorization(name string, args map[string]any) bool {
	return tool.NeedsPermission(name, args)
}

// authorizeTool asks on the terminal.
//
// The permission manager is used rather than a bare bool so "always allow" is
// remembered for the session, and the prompt is answered inside the manager's
// ready hook so the wait and the read cannot disagree about which call is being
// answered.
func (s *Session) authorizeTool(ctx context.Context, callID, name string, args map[string]any) (bool, error) {
	summary := ToolArgsSummary(name, args)
	permKey := tool.PermissionKey(name, args)
	decision, _, err := s.perms.CreateReceipt(ctx, permission.Request{
		SessionID: s.session, RequestID: callID, Tool: name, PermKey: permKey,
		AuditScope: "owner",
		Requester:  auditlog.Actor{ID: "local", Role: "owner", Source: "tui"},
		Args:       args, Timeout: 5 * time.Minute,
	}, func(receiptID string) {
		s.askPermission(callID, name, permKey, summary, receiptID)
	})
	if err != nil {
		return false, err
	}
	return decision.Allowed(), nil
}

// askPermission prints the prompt and answers the manager for one call.
//
// The call id arrives as a parameter rather than through a package variable,
// because two tools can ask at once and a shared variable would answer the wrong
// prompt.
func (s *Session) askPermission(callID, name, permKey, summary, receiptID string) {
	r := s.render
	r.write("\n")
	r.line(r.pal.Reverse(" permission ") + " " + r.pal.Bold(ToolLabel(name)) + " " + r.pal.Dim(summary) + " " + r.pal.Dim("receipt "+auditlog.ShortCodeFor(receiptID)))
	r.write(r.pal.Dim("  allow once [y]  always [a]  deny [n] "))
	answer, err := s.readLineFn()("")
	decision := permission.DecisionDeny
	if err == nil {
		switch a := strings.ToLower(strings.TrimSpace(answer)); {
		case strings.HasPrefix(a, "a"):
			s.perms.AllowAlways(permKey)
			decision = permission.DecisionAllowAlways
		case strings.HasPrefix(a, "y"):
			decision = permission.DecisionAllowOnce
		}
	}
	s.perms.AnswerBy(s.session, callID, decision, auditlog.Actor{ID: "local", Role: "owner", Source: "tui"})
}

// Run executes one turn.
func (s *Session) Run(ctx context.Context, userText string) error {
	s.render.TurnStart()
	defer func() { s.render.TurnEnd(nil) }()
	// The turn registers its inbox while it runs, so lines typed into it
	// reach it at the next tool boundary rather than queueing.
	inbox.RegisterActive(s.session, s.turnInbox)
	defer inbox.ClearActive(s.session)
	_, err := s.runner.Run(ctx, userText)
	return err
}

// RunContext executes one turn and reports its error to the renderer, so a
// failure is visible on the terminal rather than only in the exit status.
func (s *Session) RunContext(ctx context.Context, userText string) error {
	s.render.TurnStart()
	inbox.RegisterActive(s.session, s.turnInbox)
	defer inbox.ClearActive(s.session)
	_, err := s.runner.Run(ctx, userText)
	s.render.TurnEnd(err)
	return err
}

// Steer submits a prompt into the turn that is running, if there is one. It
// reports whether the line was delivered; false means no turn is live and the
// REPL keeps the line for the next prompt.
func (s *Session) Steer(text string) bool {
	return inbox.Steer(s.session, text)
}

// Status returns the persisted status through the optional read-only controller.
// A missing controller is not an error in tests or embedders that only need the
// conversation loop.
func (s *Session) Status(ctx context.Context) (sessioncontrol.SessionStatus, error) {
	if s == nil || s.controller == nil {
		return sessioncontrol.SessionStatus{}, fmt.Errorf("tui: status controller is unavailable")
	}
	return s.controller.Status(ctx, sessioncontrol.StatusRequest{SessionID: sessioncontrol.SessionID(s.session)})
}

// SessionID reports the conversation id.
//
// A nil Session answers empty rather than panicking, because the loop prints the
// id in its prompt and the exit line and must not depend on a session existing to
// be readable.
func (s *Session) SessionID() string {
	if s == nil {
		return ""
	}
	return s.session
}

// Store exposes the session store so slash commands can list conversations.
func (s *Session) Store() *sessionstore.Store {
	if s == nil {
		return nil
	}
	return s.store
}

// WorkDir reports the directory a run's relative paths resolve against.
func (s *Session) WorkDir() string {
	if s == nil {
		return ""
	}
	return s.workDir
}

// Effort reports the configured reasoning level, which is the one setting that
// changes what a turn costs and how long it takes without changing the model.
//
// It is reported from config rather than from what the provider was finally
// sent, because a provider clamps it to what its model accepts and the banner
// that says "high" while the request carried "medium" is the kind of lie that
// costs an afternoon.
func (s *Session) Effort() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	return strings.TrimSpace(s.cfg.Reasoning)
}

// Agent reports the selected agent, if one was chosen.
func (s *Session) Agent() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	return strings.TrimSpace(s.cfg.Agent)
}

// ToolCount reports how many tools the model may call.
//
// Counted from the registry rather than kept as a number, so it cannot drift
// from what a turn would actually be offered. Zero means the registry could not
// be built, which is not the same as having no tools, so the banner leaves the
// row out rather than claiming an empty set.
func (s *Session) ToolCount() int {
	if s == nil || s.registry == nil {
		return 0
	}
	reg, err := s.registry()
	if err != nil || reg == nil {
		return 0
	}
	return len(reg.All())
}

// providerHost reduces a base URL to its host, so the banner names a provider
// rather than printing a URL at it.
//
// The URL is what the config holds, but a provider row reading
// "https://api.example.com/v1" is the longest string in the block and pushes the
// value column off a phone. The host is the part that identifies it.
func providerHost(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return rawURL
	}
	return parsed.Host
}

// Model reports the active provider and model for the banner and the footer.
func (s *Session) Model() (providerName, modelName string) {
	if s == nil || s.cfg == nil {
		return "", ""
	}
	p := s.cfg.ActiveLLM()
	// EffectiveProviderID answers "where did this come from" and returns default
	// or config when no profile is named. Neither is a provider name, and
	// printing one read like a provider called default, so an install with
	// nothing configured looked configured. Those two also meant the fallbacks
	// below them were unreachable, so nothing named the provider at all.
	switch name := s.cfg.EffectiveProviderID(); name {
	case "default", "config":
		switch {
		case p.Subscription != "":
			providerName = p.Subscription
		case p.URL != "":
			providerName = providerHost(p.URL)
		}
	default:
		providerName = name
	}
	return providerName, p.Model
}

// resolveProviderModel picks the transport for a subscription profile. The
// shared resolver is built per call here, as the old local switch was.
func resolveProviderModel(ctx context.Context, provider config.LLMProvider) (llm.ProviderConfig, error) {
	return providerresolve.NewResolver("cli")(ctx, provider)
}

// newSessionID names a conversation.
//
// A timestamp is enough and is honest about what it is. A random id would look
// like a session key and would be mistaken for one in a directory listing.
func newSessionID() string {
	return fmt.Sprintf("cli-%d", time.Now().Unix())
}

// defaultReadLine reads one line from stdin, used when the caller supplies none.
func defaultReadLine(p string) (string, error) {
	if p != "" {
		fmt.Fprint(os.Stderr, p)
	}
	var line string
	if _, err := fmt.Fscanln(os.Stdin, &line); err != nil {
		return "", err
	}
	return line, nil
}

func newEvaluationStore(cfg *config.Config) (*evaluation.Store, error) {
	store, err := evaluation.New(cfg.EvaluationFile)
	if err != nil {
		return nil, fmt.Errorf("evaluation store: %w", err)
	}
	return store, nil
}
