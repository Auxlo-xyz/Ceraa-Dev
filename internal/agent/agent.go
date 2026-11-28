package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	"ceraa/internal/providerresolve"
	"ceraa/internal/config"
	"ceraa/internal/featuredocs"
	"ceraa/internal/paths"
	"ceraa/internal/prompt"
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
	if err := secret.Init(filepath.Join(paths.DataDir(), "secret.key"), filepath.Join(paths.DataDir(), "secrets.json")); err != nil {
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
	pcfg.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)
	compactor := compaction.New(pcfg)
	compactor.ContextLimit = provider.ContextLimit
	compactor.MaxOutputTokens = provider.MaxOutputTokens
	compactor.ArchiveDir = cfg.SessionFile
	// Stored archives still using the old "summary" JSON key converge on
	// "memory" here; best effort, and the decode side accepts the old key.
	compaction.MigrateArchiveMemoryKeysAtBoot(cfg.SessionFile)
	compactor.GoalDir = cfg.SessionFile
	modelConfig := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	modelConfig.PromptCacheMode = provider.PromptCacheMode
	modelConfig.PromptCacheTTL = provider.PromptCacheTTL
	modelConfig.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)
	resolver := providerresolve.NewResolver(agentRunID)
	resolveModel := func(ctx context.Context) (llm.ProviderConfig, error) {
		return resolver(ctx, provider)
	}
	compactor.ResolveModel = resolveModel
	registry := tool.DefaultRegistryForUser(user)
	attachSubagents(registry, cfg, user, provider, resolveModel, evaluationStore, store)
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
func attachSubagents(registry *tool.Registry, cfg *config.Config, user string, provider config.LLMProvider,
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
func agentRunnerConfig(d agentRunDeps) coordinator.RunnerConfig {
	return coordinator.RunnerConfig{
		SessionID:           "cli",
		SystemPrompt:        prompt.System,
		Model:               d.modelConfig,
		ResolveModel:        d.resolveModel,
		ContextLimit:        d.provider.ContextLimit,
		MaxOutputTokens:     d.provider.MaxOutputTokens,
		ToolOutputDir:       d.cfg.ToolOutputDir,
		MaxToolResultChars:  d.cfg.MaxToolResultChars,
		MaxConcurrentTools:  d.cfg.MaxConcurrentTools,
		GoalDir:             d.cfg.SessionFile,
		ModelCatalogURL:     d.cfg.ModelCatalogURL,
		ModelCatalogCache:   d.cfg.ModelCatalogCache,
		ModelCatalogRefresh: time.Duration(d.cfg.ModelCatalogRefreshHours) * time.Hour,
		// The CLI runs in the process working directory: this config sets no
		// WorkDir, so the runner resolves relative paths against it, and the
		// instruction store has to resolve against the same place or a project's
		// AGENTS.md is read from somewhere the commands do not run.
		InstructionRules: internal.InstructionRules(".", d.instructionProposer),
		EvaluationStore:  d.evaluationStore,
		Reasoning:        llm.ReasonLevel(strings.TrimSpace(d.provider.Reasoning)),
		ReasoningEfforts: d.provider.ReasoningEfforts,
		ReasoningDefault: d.provider.ReasoningDefault,
		Compactor:        d.compactor,
		Callbacks: coordinator.Callbacks{
			OnContent: func(content string) { fmt.Print(content) },
			OnToolStart: func(_, name string, _ map[string]any) {
				fmt.Printf("\n» %s\n", name)
			},
			OnToolDone: func(_, name string, result operation.ResultEvent) {
				fmt.Printf("%s %s → %d chars\n", result.Status, name, len(result.Output))
			},
			OnCompactionStart: func() { fmt.Println("⚡ Compacting context...") },
		},
	}
}

// agentRunID is the run identifier sent to a provider that correlates on it.
const agentRunID = "cli"

