package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ceraa/harness/compaction"
	"ceraa/harness/coordinator"
	"ceraa/harness/evaluation"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/runtime"
	"ceraa/harness/sessionstore"

	"ceraa/harness/tool"
	"ceraa/internal"
	"ceraa/internal/config"
	"ceraa/internal/featuredocs"
	"ceraa/internal/paths"
	"ceraa/internal/prompt"
	"ceraa/internal/providerresolve"
	"ceraa/internal/secret"
	"ceraa/internal/subagent"
)

func Run(user string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	return RunWithConfig(user, cfg)
}

func RunWithConfig(user string, cfg *config.Config) error {
	return RunWithConfigContext(context.Background(), user, cfg)
}

func RunWithConfigContext(ctx context.Context, user string, cfg *config.Config) error {
	if err := featuredocs.Install(featuredocs.DefaultDir()); err != nil {
		return fmt.Errorf("feature docs: %w", err)
	}
	// Open the encrypted credential store before anything can need a credential.
	//
	// The Telegram daemon does this, the CLI did not, so a provider profile chosen
	// in Telegram was visible here but its stored token was not: the CLI resolved
	// the provider and then failed with no credential, which reads as a broken
	// login rather than an uninitialised store. Subscription transports read their
	// tokens from here, so without it no subscription provider can work from the
	// CLI at all.
	if err := secret.Init(paths.SecretKeyPath(), filepath.Join(paths.SessionDir(), "secrets.json")); err != nil {
		return fmt.Errorf("secret store: %w", err)
	}
	if cfg.EvaluationFile == "" {
		cfg.EvaluationFile = "evaluations.json"
	}
	store, err := sessionstore.New(cfg.SessionFile)
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}
	evaluationStore, err := evaluation.New(cfg.EvaluationFile)
	if err != nil {
		return fmt.Errorf("evaluation store: %w", err)
	}
	provider := cfg.ActiveLLM()
	pcfg := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	pcfg.PromptCacheMode = provider.PromptCacheMode
	pcfg.PromptCacheTTL = provider.PromptCacheTTL
	pcfg.ServiceTier = provider.ServiceTier
	pcfg.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)
	compactor := compaction.New(pcfg)
	compactor.ContextLimit = provider.ContextLimit
	compactor.MaxOutputTokens = provider.MaxOutputTokens
	compactor.MemoryDir = cfg.SessionFile
	// Stored memories still using the old "summary" JSON key converge on
	// "memory" here; best effort, and the decode side accepts the old key.
	compaction.MigrateMemoryKeysAtBoot(cfg.SessionFile)
	compactor.GoalDir = cfg.SessionFile
	compactor.SchedulerFile = cfg.SchedulerFile
	modelConfig := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	modelConfig.PromptCacheMode = provider.PromptCacheMode
	modelConfig.PromptCacheTTL = provider.PromptCacheTTL
	modelConfig.ServiceTier = provider.ServiceTier
	modelConfig.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)
	resolver := providerresolve.NewResolver(agentRunID)
	resolveModel := func(ctx context.Context) (llm.ProviderConfig, error) {
		return resolver(ctx, provider)
	}
	compactor.ResolveModel = resolveModel
	cwd, _ := os.Getwd()
	compactor.Learn = compaction.ChainLearn(compactor.Learn, internal.NoteLearner(internal.NoteLearnConfig{
		Main:       modelConfig,
		NotesDir:   config.NotesDir(),
		WorkDir:    cwd,
		SessionDir: cfg.SessionFile,
	}))
	registry := tool.DefaultRegistryForUser(user)
	attachSubagents(ctx, registry, cfg, user, provider, resolveModel, evaluationStore, store)
	// The CLI has a provider too, so a media view works the same way there.
	// Rule scoping is opt-in and off by default. Without credentials the
	// deterministic pass alone runs, which scopes every rule that names a real
	// path - no model, no network. Adding credentials asks a model for the rest
	// and the filesystem still decides what survives.
	instructionProposer, _ := internal.ProposeScopes(modelConfig)

	runner := runtime.New(agentRunnerConfig(agentRunDeps{
		cfg:                 cfg,
		provider:            provider,
		modelConfig:         modelConfig,
		resolveModel:        resolveModel,
		instructionProposer: instructionProposer,
		evaluationStore:     evaluationStore,
		compactor:           compactor,
	}), store, registry).Coordinator
	_, err = runner.Run(ctx, user)
	return err
}

// attachSubagents wires the CLI's task tool to a factory built from this run's
// provider, project and stores. The registry builds the task tool inert, so
// without this every task call fails with "no factory is attached": a tool the
// model can see and use that cannot do anything. It is a helper rather than
// inline so the wiring can be asserted without driving a whole run.
func attachSubagents(ctx context.Context, registry *tool.Registry, cfg *config.Config, user string, provider config.LLMProvider,
	resolveModel func(context.Context) (llm.ProviderConfig, error),
	evaluationStore *evaluation.Store, store *sessionstore.Store) {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	subagent.Attach(registry, &subagent.Factory{
		ParentSession:   agentRunID,
		ProjectRoot:     cwd,
		Reasoning:       llm.ReasonLevel(strings.TrimSpace(provider.Reasoning)),
		ProviderID:      cfg.EffectiveProviderID(),
		ProviderCfg:     provider,
		ResolveModel:    resolveModel,
		ParentPrompt:    prompt.System,
		EvaluationStore: evaluationStore,
		Store:           store,
		WallClock:       operation.TaskTimeout,
		NewRegistry:     tool.DefaultRegistryForUser,
		Cfg:             cfg,
		User:            user,
	})
	// Children derive from the CLI run's context: a hard stop (Ctrl-C)
	// cancels them, and the process exiting after the turn cannot strand
	// a report because the runner waits for background delivery.
	if entry, found := registry.Get("subagent"); found {
		if taskTool, ok := entry.(*tool.TaskTool); ok {
			taskTool.BaseContext = ctx
		}
	}
}

// agentRunDeps is what one CLI run's RunnerConfig is built from.
//
// A struct rather than a parameter list because the literal reads nearly all of
// them, and a signature that long invites a transposed argument, which would
// wire the wrong store into the runner with nothing failing to compile.
type agentRunDeps struct {
	cfg                 *config.Config
	provider            config.LLMProvider
	modelConfig         llm.ProviderConfig
	resolveModel        func(context.Context) (llm.ProviderConfig, error)
	instructionProposer instruction.Proposer
	evaluationStore     *evaluation.Store
	compactor           *compaction.Compactor
}

// agentRunnerConfig builds the RunnerConfig for one CLI run.
// agentRunnerConfig builds the RunnerConfig for one CLI run.
func agentRunnerConfig(d agentRunDeps) coordinator.RunnerConfig {
	// The CLI runs in the process working directory: no WorkDir is set, so
	// the runner resolves relative paths against it, and the instruction
	// store has to resolve against the same place or a project's AGENTS.md
	// is read from somewhere the commands do not run.
	return BuildSessionRunner(SessionRunnerDeps{
		SessionID:           "cli",
		Scope:               config.ScopeOwner,
		Cfg:                 d.cfg,
		Provider:            d.provider,
		Model:               d.modelConfig,
		ResolveModel:        d.resolveModel,
		Reasoning:           llm.ReasonLevel(strings.TrimSpace(d.provider.Reasoning)),
		InstructionRoot:     ".",
		InstructionProposer: d.instructionProposer,
		EvaluationStore:     d.evaluationStore,
		Compactor:           d.compactor,
		// One-shot process, no idle wake: hold the turn open for
		// background reports rather than exiting under them.
		WaitForBackgroundTasks: true,
		Callbacks: coordinator.Callbacks{
			OnContent: func(content string) { fmt.Print(content) },
			OnToolStart: func(_, name string, _ map[string]any, _ string) {
				fmt.Printf("\n» %s\n", name)
			},
			OnToolDone: func(_, name string, result operation.ResultEvent) {
				fmt.Printf("%s %s → %d chars\n", result.Status, name, len(result.Output))
			},
			OnCompactionStart: func() { fmt.Println("⚡ Compacting context...") },
		},
	})
}

// agentRunID is the run identifier sent to a provider that correlates on it.
const agentRunID = "cli"
