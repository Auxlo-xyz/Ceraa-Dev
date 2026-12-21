package agent

import (
	"context"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/coordinator"
	"ceraa/harness/evaluation"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/internal"
	"ceraa/internal/config"
	"ceraa/internal/prompt"
)

// SessionRunnerDeps is what varies from surface to surface; everything the
// runner needs that does not vary is wired once in BuildSessionRunner, so a
// surface cannot drift from the run path by forgetting a field. The MiniApp
// compaction preview used to build a config missing the tool-budget and
// catalog wiring the run path carried, and each surface's copy of the
// assembly invited exactly that.
type SessionRunnerDeps struct {
	Cfg       *config.Config
	SessionID string
	// Scope is required and typed: every surface states whose memory
	// the run may see. There is no owner default here; the zero value
	// is unresolved and the coordinator resolves it from the session
	// stamp or fails closed, never to owner.
	Scope               config.RunScope
	Provider            config.LLMProvider
	Model               llm.ProviderConfig
	ResolveModel        func(context.Context) (llm.ProviderConfig, error)
	Reasoning           llm.ReasonLevel
	PlanMode            bool
	WorkDir             string
	InstructionRoot     string
	InstructionProposer instruction.Proposer
	EvaluationStore     *evaluation.Store
	Compactor           *compaction.Compactor
	ForcedCompaction    func() bool
	// WaitForBackgroundTasks is set by surfaces with no idle wake
	// (one-shot CLI, terminal): the turn holds open for background
	// reports instead of stranding them. Telegram leaves it off; its
	// supervisor wakes the session on delivery.
	WaitForBackgroundTasks bool
	NeedsAuthorization     func(string, map[string]any) bool
	AuthorizeTool          func(context.Context, string, string, map[string]any) (bool, error)
	Callbacks              coordinator.Callbacks
}

// BuildSessionRunner wires the runner-config fields every surface shares:
// the session identity, the system prompt and model, the provider-derived
// limits and reasoning ranges, the workspace and catalog paths, the
// instruction rules, the evaluation store and the compactor. Surface hooks
// (callbacks, authorization, forced compaction, plan mode) ride in through
// the deps; ChatID and Inbox stay surface-only and are set by the caller.
func BuildSessionRunner(d SessionRunnerDeps) coordinator.RunnerConfig {
	return coordinator.RunnerConfig{
		SessionID: d.SessionID,
		Scope:     string(d.Scope),
		// The operator's own surfaces act as the local owner in the audit
		// log; Telegram overrides with the actual user and role.
		ActorID:                "local",
		ActorRole:              "owner",
		ActorSource:            "local",
		SystemPrompt:           prompt.System,
		Model:                  d.Model,
		ResolveModel:           d.ResolveModel,
		ContextLimit:           d.Provider.ContextLimit,
		MaxOutputTokens:        d.Provider.MaxOutputTokens,
		Reasoning:              d.Reasoning,
		PlanMode:               d.PlanMode,
		ReasoningEfforts:       d.Provider.ReasoningEfforts,
		ReasoningDefault:       d.Provider.ReasoningDefault,
		WorkDir:                d.WorkDir,
		ToolOutputDir:          d.Cfg.ToolOutputDir,
		MaxToolResultChars:     d.Cfg.MaxToolResultChars,
		MaxConcurrentTools:     d.Cfg.MaxConcurrentTools,
		GoalDir:                d.Cfg.SessionFile,
		NotesDir:               config.NotesDir(),
		ModelCatalogURL:        d.Cfg.ModelCatalogURL,
		ModelCatalogCache:      d.Cfg.ModelCatalogCache,
		ModelCatalogRefresh:    time.Duration(d.Cfg.ModelCatalogRefreshHours) * time.Hour,
		InstructionRules:       internal.InstructionRules(d.InstructionRoot, d.InstructionProposer),
		InstructionStale:       internal.InstructionStale(d.InstructionRoot),
		EvaluationStore:        d.EvaluationStore,
		Compactor:              d.Compactor,
		ForcedCompaction:       d.ForcedCompaction,
		WaitForBackgroundTasks: d.WaitForBackgroundTasks,
		NeedsAuthorization:     d.NeedsAuthorization,
		AuthorizeTool:          d.AuthorizeTool,
		Callbacks:              d.Callbacks,
	}
}
