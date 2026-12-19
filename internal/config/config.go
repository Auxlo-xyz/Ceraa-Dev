package config

import (
	"ceraa/harness/redact"
	"ceraa/internal/envs"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"ceraa/internal/auditlog"
	"ceraa/internal/paths"
)

// env reads a Ceraa setting from the environment; see internal/envs for the
// single definition of the prefix.
func env(name string) string {
	return envs.Get(name)
}

// Config holds all Ceraa settings.
type Config struct {
	LLM              LLMProvider                `json:"llm"`
	ProviderProfiles map[string]ProviderProfile `json:"provider_profiles,omitempty"`
	ActiveProvider   string                     `json:"active_provider,omitempty"`
	// Model, Reasoning and Agent are the model-facing settings the
	// Telegram menu edits. They used to live in bridge-state.json, which made config
	// have two sources of truth for one question: the menu and the run path read
	// "which model is this" from different files under different precedence rules,
	// so a provider switched from Telegram was not the provider the next run used.
	// They belong beside ActiveProvider, which is the same kind of decision.
	Model     string `json:"model,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
	Agent     string `json:"agent,omitempty"`
	// CompactAtPercent overrides when compaction starts, as a percentage of the
	// model's window. Nil keeps the compiled default. Zero is not the same as nil:
	// it is meaningless as a trigger and falls back to the default.
	CompactAtPercent         *int           `json:"compact_at_percent,omitempty"`
	Subscriptions            Subscriptions  `json:"subscriptions,omitempty"`
	Telegram                 TelegramConfig `json:"telegram,omitempty"`
	SessionFile              string         `json:"session_file,omitempty"`
	WorkspaceRoot            string         `json:"workspace_root,omitempty"`
	ToolOutputDir            string         `json:"tool_output_dir,omitempty"`
	MaxToolResultChars       int            `json:"max_tool_result_chars,omitempty"`
	MaxConcurrentTools       int            `json:"max_concurrent_tools,omitempty"`
	ModelCatalogURL          string         `json:"model_catalog_url,omitempty"`
	ModelCatalogCache        string         `json:"model_catalog_cache,omitempty"`
	ModelCatalogRefreshHours int            `json:"model_catalog_refresh_hours,omitempty"`
	TitleAPIURL              string         `json:"title_api_url,omitempty"`
	TitleModel               string         `json:"title_model,omitempty"`

	EvaluationFile string `json:"evaluation_file,omitempty"`
	SchedulerFile  string `json:"scheduler_file,omitempty"`
	// AppToken is the bearer token the Ceraa Android app presents. Empty
	// disables the app surface rather than admitting everyone.
	AppToken string `json:"app_token,omitempty"`
	// AppFilesDir holds app uploads and the app transcript.
	AppFilesDir string `json:"app_files_dir,omitempty"`
	// Health holds the local health monitor's toggles and thresholds.
	// Pointer toggles distinguish "not set" (compiled default) from an
	// explicit false in config.json.
	Health HealthConfig `json:"health,omitempty"`
}

// HealthConfig is the operator's health monitoring policy. Zero numeric
// fields keep the compiled defaults in internal/health; the CERAA_HEALTH_*
// environment variables override the file, like every other setting here.
type HealthConfig struct {
	Enabled                 *bool   `json:"enabled,omitempty"`
	AlertsEnabled           *bool   `json:"alerts_enabled,omitempty"`
	ProviderProbe           *bool   `json:"provider_probe,omitempty"`
	IntervalSeconds         int     `json:"interval_seconds,omitempty"`
	CooldownSeconds         int     `json:"cooldown_seconds,omitempty"`
	DiskWarnPercent         float64 `json:"disk_warn_percent,omitempty"`
	DiskCriticalPercent     float64 `json:"disk_critical_percent,omitempty"`
	MemoryWarnPercent       float64 `json:"memory_warn_percent,omitempty"`
	MemoryCriticalPercent   float64 `json:"memory_critical_percent,omitempty"`
	BackupWarnAgeHours      int     `json:"backup_warn_age_hours,omitempty"`
	BackupCriticalAgeHours  int     `json:"backup_critical_age_hours,omitempty"`
	RunFailureWindowHours   int     `json:"run_failure_window_hours,omitempty"`
	RunFailureWarnCount     int     `json:"run_failure_warn_count,omitempty"`
	RunFailureCriticalCount int     `json:"run_failure_critical_count,omitempty"`
	PollStaleSeconds        int     `json:"poll_stale_seconds,omitempty"`
	SchedulerOverdueSeconds int     `json:"scheduler_overdue_seconds,omitempty"`
}

// LLMProvider holds LLM API settings.
type LLMProvider struct {
	URL   string `json:"url"`
	Model string `json:"model"`
	// Reasoning selects how much the model thinks before answering: off,
	// minimal, low, medium, high, xhigh, or max. It is advisory; a provider
	// clamps it to what its model supports. Empty leaves the provider on its
	// own default.
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningEfforts is the effort vocabulary this model declared when it was
	// added, resolved from the model catalog. Empty means unresolved: the level
	// is sent as-is and never clamped.
	ReasoningEfforts []string `json:"reasoning_efforts,omitempty"`
	// ReasoningDefault is the effort the model uses when none is sent, from the
	// same resolution.
	ReasoningDefault string `json:"reasoning_default,omitempty"`
	// ReasoningMandatory is the model always think and cannot be told not to.
	ReasoningMandatory bool   `json:"reasoning_mandatory,omitempty"`
	APIKey             string `json:"api_key,omitempty"`
	ContextLimit       int    `json:"context_limit,omitempty"`
	MaxOutputTokens    int    `json:"max_output_tokens,omitempty"`
	PromptCacheMode    string `json:"prompt_cache_mode,omitempty"`
	PromptCacheTTL     string `json:"prompt_cache_ttl,omitempty"`
	ServiceTier        string `json:"service_tier,omitempty"`
	Subscription       string `json:"subscription,omitempty"`
	HermesProvider     string `json:"hermes_provider,omitempty"`
}

type ProviderProfile struct {
	URL       string `json:"url"`
	APIKey    string `json:"api_key,omitempty"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningEfforts, ReasoningDefault and ReasoningMandatory are the model's
	// thinking parameters as the catalog declared them when the profile was
	// saved. See LLMProvider for what an empty vocabulary means.
	ReasoningEfforts   []string `json:"reasoning_efforts,omitempty"`
	ReasoningDefault   string   `json:"reasoning_default,omitempty"`
	ReasoningMandatory bool     `json:"reasoning_mandatory,omitempty"`
	ContextLimit       int      `json:"context_limit,omitempty"`
	MaxOutputTokens    int      `json:"max_output_tokens,omitempty"`
	PromptCacheMode    string   `json:"prompt_cache_mode,omitempty"`
	PromptCacheTTL     string   `json:"prompt_cache_ttl,omitempty"`
	ServiceTier        string   `json:"service_tier,omitempty"`
	Subscription       string   `json:"subscription,omitempty"`
	HermesProvider     string   `json:"hermes_provider,omitempty"`
}

// Subscriptions holds provider subscription settings.
type Subscriptions struct {
	Providers map[string]SubProvider `json:"providers"`
}

// SubProvider holds subscription-specific settings.
type SubProvider struct {
	Kind    string            `json:"kind"`
	APIKey  string            `json:"api_key,omitempty"`
	CLIPath string            `json:"cli_path,omitempty"`
	AuthDir string            `json:"auth_dir,omitempty"`
	Extra   map[string]string `json:"extra,omitempty"`
}

type TelegramConfig struct {
	BotToken      string `json:"bot_token,omitempty"`
	AllowedUserID int64  `json:"allowed_user_id,omitempty"`
}

// defaultWorkspaceRoot derives the workspace from the installed binary's
// directory, so an agent's "where my commands run" is a real project directory
// rather than wherever it happened to be started.
//
// A location that cannot survive a restart is not a project. The executable is
// skipped when it lives under the system temp directory, because that is where
// the Go toolchain puts a test binary — /tmp/go-buildNNN/bNNN/pkg.test — and a
// workspace derived from one is a path that no longer exists once the build ends.
// Nothing about that failure is loud: the agent is told its workspace is an empty
// directory, every relative path resolves to nothing, and the only symptom is a
// bot that appears to have forgotten the project it lives in. It reached the live
// config as "/tmp/go-build2223616541/b001/workspace".
func defaultWorkspaceRoot() string {
	if executable, err := os.Executable(); err == nil {
		if resolved, resolveErr := filepath.EvalSymlinks(executable); resolveErr == nil {
			executable = resolved
		}
		if !underTempDir(executable) {
			directory := filepath.Dir(executable)
			if filepath.Base(directory) == "bin" {
				directory = filepath.Dir(directory)
			}
			candidate := filepath.Join(directory, "workspace")
			// Only when it can actually be used. A binary installed to
			// /usr/local/bin resolves here to /usr/local/workspace, which a
			// non-root user cannot create, so every relative path the agent
			// resolves would fail against a directory that does not exist. The
			// symptom is the agent reporting files it can plainly see, so the
			// fallback has to be picked before the first command rather than
			// after it goes wrong.
			if creatable(candidate) {
				return candidate
			}
		}
	}
	if workingDirectory, err := os.Getwd(); err == nil && !underTempDir(workingDirectory) {
		return filepath.Join(workingDirectory, "workspace")
	}
	return paths.DefaultWorkspaceRoot()
}

// creatable reports whether a directory could be used at path by this process.
//
// True when it already exists and is writable, or when it does not exist but its
// nearest existing parent is. A path that does not exist yet is the normal case
// for a first run, so treating "missing" as unusable would reject every fresh
// install and send it to the fallback.
func creatable(path string) bool {
	info, err := os.Stat(path)
	switch {
	case err == nil:
		return info.IsDir() && info.Mode().Perm()&0o200 != 0
	case !os.IsNotExist(err):
		return false
	}
	for parent := filepath.Dir(path); ; {
		info, err := os.Stat(parent)
		if err == nil {
			return info.IsDir() && info.Mode().Perm()&0o200 != 0
		}
		next := filepath.Dir(parent)
		if next == parent {
			return false
		}
		parent = next
	}
}

// underTempDir reports whether a path is inside the system temp directory.
//
// Compared on cleaned absolute paths so a symlinked /tmp, the macOS /var ->
// /private/var indirection, or a trailing separator cannot slip past. A name test
// would also be wrong here: it is the location that matters, not the spelling.
func underTempDir(path string) bool {
	temp := strings.TrimRight(filepath.Clean(os.TempDir()), string(filepath.Separator))
	if temp == "" {
		return false
	}
	cleaned := filepath.Clean(path)
	if cleaned == temp {
		return true
	}
	return strings.HasPrefix(cleaned, temp+string(filepath.Separator))
}

// DefaultConfig returns the base defaults before env/file overrides.
func DefaultConfig() *Config {
	base := paths.DataDir()
	return &Config{
		// ContextLimit is deliberately left unset. It used to default to 236000,
		// which made an absent limit indistinguishable from a deliberate one, so the
		// runner could never fall back to the model catalog's advertised window. Zero
		// means "ask the catalog"; the resolver supplies a conservative default when
		// the catalog is silent.
		LLM:              LLMProvider{MaxOutputTokens: 8192},
		ProviderProfiles: map[string]ProviderProfile{},
		// Absolute, derived from the config dir like the other store paths
		// below. A relative default resolves against whatever cwd the daemon
		// inherited, which split session state across two trees on a host
		// where the supervisor starts elsewhere. An explicit value is still
		// honoured as written.
		SessionFile:              paths.SessionDir(),
		WorkspaceRoot:            defaultWorkspaceRoot(),
		MaxToolResultChars:       7000,
		MaxConcurrentTools:       20,
		ModelCatalogURL:          "https://openrouter.ai/api/v1/models",
		ModelCatalogRefreshHours: 24,
		TitleAPIURL:              "https://generativelanguage.googleapis.com/v1beta",
		EvaluationFile:           filepath.Join(base, "evaluations.json"),
		SchedulerFile:            filepath.Join(base, "scheduler.json"),
		AppFilesDir:              filepath.Join(base, "app-files"),
	}
}

// WorkspaceRootEnv is the environment override for the agent's workspace root.
//
// It takes precedence over the config file, as do other supported environment
// variables, but prompt text is intentionally not configurable at runtime.// takes precedence over the built-in prompt path: an environment variable is a
// deliberate setting for one invocation, a config file is the standing default.
// The installer writes this into the config rather than exporting it, so this is
// here for the cases an installer cannot cover, such as a container image or a
// CI job whose workspace has to be a mounted volume.
const WorkspaceRootEnv = "CERAA_WORKSPACE_ROOT"

func (c *Config) WorkspaceRootPath() string {
	abs, err := filepath.Abs(resolveWorkspaceRoot(c.WorkspaceRoot))
	if err != nil {
		return resolveWorkspaceRoot(c.WorkspaceRoot)
	}
	return abs
}

// resolveWorkspaceRoot applies the override, kept separate so the precedence is
// stated once and testable without touching the filesystem.
func resolveWorkspaceRoot(configured string) string {
	if override := strings.TrimSpace(os.Getenv(WorkspaceRootEnv)); override != "" {
		return override
	}
	if configured != "" {
		return configured
	}
	return defaultWorkspaceRoot()
}

// mergeProfile overlays a profile onto a base provider, field by field.
//
// Field-by-field rather than wholesale so an unset field in the profile keeps the
// base value. The runtime state and config.json are written by different code and
// do not populate the same fields.
func mergeProfile(base LLMProvider, profile ProviderProfile) LLMProvider {
	if profile.URL != "" {
		base.URL = profile.URL
	}
	if profile.APIKey != "" {
		base.APIKey = profile.APIKey
	}
	if profile.Model != "" {
		base.Model = profile.Model
	}
	if profile.Reasoning != "" {
		base.Reasoning = profile.Reasoning
	}
	if profile.ContextLimit > 0 {
		base.ContextLimit = profile.ContextLimit
	}
	if profile.MaxOutputTokens > 0 {
		base.MaxOutputTokens = profile.MaxOutputTokens
	}
	if profile.PromptCacheMode != "" {
		base.PromptCacheMode = profile.PromptCacheMode
	}
	if profile.PromptCacheTTL != "" {
		base.PromptCacheTTL = profile.PromptCacheTTL
	}
	if profile.ServiceTier != "" {
		base.ServiceTier = profile.ServiceTier
	}
	if profile.Subscription != "" {
		base.Subscription = profile.Subscription
	}
	if profile.HermesProvider != "" {
		base.HermesProvider = profile.HermesProvider
	}
	return base
}

// standaloneProfile builds a provider from a profile alone, with no base
// block underneath. A named profile resolves only from what it names: an
// empty URL stays empty and fails closed as unconfigured instead of silently
// running on another provider's endpoint and key. Optional tunables
// (reasoning, limits, caching) keep their zero values, which all mean
// "provider default" downstream.
func standaloneProfile(profile ProviderProfile) LLMProvider {
	return LLMProvider{
		URL:                profile.URL,
		Model:              profile.Model,
		Reasoning:          profile.Reasoning,
		ReasoningEfforts:   profile.ReasoningEfforts,
		ReasoningDefault:   profile.ReasoningDefault,
		ReasoningMandatory: profile.ReasoningMandatory,
		APIKey:             profile.APIKey,
		ContextLimit:       profile.ContextLimit,
		MaxOutputTokens:    profile.MaxOutputTokens,
		PromptCacheMode:    profile.PromptCacheMode,
		PromptCacheTTL:     profile.PromptCacheTTL,
		ServiceTier:        profile.ServiceTier,
		Subscription:       profile.Subscription,
		HermesProvider:     profile.HermesProvider,
	}
}

// MigrateLegacyProvider turns the old synthetic "default" provider into a
// named profile when, and only when, the user actually configured it. An
// empty base block produces no profile and no active provider. A configured
// base block is preserved as "config" (or the next free config-N name), and
// an active selection of "default"/empty follows it. Existing named profiles
// are never overwritten.
func (c *Config) MigrateLegacyProvider() {
	if c.ProviderProfiles == nil {
		c.ProviderProfiles = map[string]ProviderProfile{}
	}
	unique := func() string {
		if _, ok := c.ProviderProfiles["config"]; !ok {
			return "config"
		}
		for i := 2; ; i++ {
			id := fmt.Sprintf("config-%d", i)
			if _, ok := c.ProviderProfiles[id]; !ok {
				return id
			}
		}
	}
	if profile, ok := c.ProviderProfiles["default"]; ok {
		delete(c.ProviderProfiles, "default")
		id := unique()
		c.ProviderProfiles[id] = profile
		if strings.TrimSpace(c.ActiveProvider) == "default" {
			c.ActiveProvider = id
		}
	}
	base := c.LLM
	configured := strings.TrimSpace(base.URL) != "" || strings.TrimSpace(base.Model) != "" ||
		strings.TrimSpace(base.APIKey) != "" || strings.TrimSpace(base.Subscription) != "" ||
		strings.TrimSpace(base.HermesProvider) != ""
	if configured {
		profile := ProviderProfile{URL: base.URL, APIKey: base.APIKey, Model: base.Model, Reasoning: base.Reasoning, ReasoningEfforts: base.ReasoningEfforts, ReasoningDefault: base.ReasoningDefault, ReasoningMandatory: base.ReasoningMandatory, ContextLimit: base.ContextLimit, MaxOutputTokens: base.MaxOutputTokens, PromptCacheMode: base.PromptCacheMode, PromptCacheTTL: base.PromptCacheTTL, ServiceTier: base.ServiceTier, Subscription: base.Subscription, HermesProvider: base.HermesProvider}
		id := ""
		for name, existing := range c.ProviderProfiles {
			if existing.URL == profile.URL && existing.Model == profile.Model && existing.APIKey == profile.APIKey && existing.Subscription == profile.Subscription {
				id = name
				break
			}
		}
		if id == "" {
			id = unique()
			c.ProviderProfiles[id] = profile
		}
		if active := strings.TrimSpace(c.ActiveProvider); active == "" || active == "default" {
			c.ActiveProvider = id
		}
		c.LLM = LLMProvider{}
	} else if strings.TrimSpace(c.ActiveProvider) == "default" {
		c.ActiveProvider = ""
	}
}

// migrateRuntimeDefaultProfile folds a legacy bridge-state profile literally
// named "default" into the named profile set. It runs only on load paths, not
// from MigrateLegacyProvider, so constructing a Config in memory never reads
// bridge-state.json as a side effect. Existing profiles are never overwritten;
// a collision lands in config-N. An empty/default active selection follows it.
func (c *Config) migrateRuntimeDefaultProfile() {
	state, err := LoadRuntimeState()
	if err != nil {
		return
	}
	profile, ok := state.ProviderProfiles["default"]
	if !ok {
		return
	}
	if c.ProviderProfiles == nil {
		c.ProviderProfiles = map[string]ProviderProfile{}
	}
	id := ""
	for name, existing := range c.ProviderProfiles {
		if existing.URL == profile.URL && existing.Model == profile.Model && existing.APIKey == profile.APIKey && existing.Subscription == profile.Subscription {
			id = name
			break
		}
	}
	if id == "" {
		if _, exists := c.ProviderProfiles["config"]; !exists {
			id = "config"
		} else {
			for i := 2; ; i++ {
				candidate := fmt.Sprintf("config-%d", i)
				if _, exists := c.ProviderProfiles[candidate]; !exists {
					id = candidate
					break
				}
			}
		}
		c.ProviderProfiles[id] = profile
	}
	if active := strings.TrimSpace(c.ActiveProvider); active == "" || active == "default" {
		if strings.TrimSpace(state.Provider) == "" || strings.TrimSpace(state.Provider) == "default" {
			c.ActiveProvider = id
		}
	}
}

// EffectiveProviderID names the provider that will actually serve, whether it came
// from config.json or from the runtime selection.
//
// ActiveProvider is empty when the active profile was chosen from the Telegram
// menu, so reporting it directly printed "provider=" with nothing after it on a
// perfectly working install.
func (c *Config) EffectiveProviderID() string {
	c.MigrateLegacyProvider()
	if id := strings.TrimSpace(c.ActiveProvider); id != "" {
		return id
	}
	if state, _, ok := activeRuntimeSelection(); ok {
		if name := strings.TrimSpace(state.Provider); name != "" && name != "default" {
			return name
		}
	}
	return ""
}

// RemoveProviderProfile deletes a stored profile from config.json.
//
// Needed because the menus read both config.json and bridge-state.json. Removal
// that only cleared the runtime store left a config.json copy in place, so the
// provider was still listed immediately after being removed.
func (c *Config) RemoveProviderProfile(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("provider name is empty")
	}
	if _, ok := c.ProviderProfiles[id]; !ok {
		return fmt.Errorf("no provider named %s", id)
	}
	delete(c.ProviderProfiles, id)
	if strings.TrimSpace(c.ActiveProvider) == id {
		c.ActiveProvider = ""
	}
	return Save(c)
}

// ActiveLLM resolves the provider to serve with.
//
// Precedence is deliberate. A provider written in config.json wins, because it is
// something the user typed and can see. Only when config.json names no endpoint
// does the runtime selection apply, so a provider activated from the Telegram menu
// is honoured by every entry point rather than only the one that wrote it. That
// ordering also means adding a config.json provider later takes effect immediately,
// without having to remember to clear the runtime selection.
func (c *Config) ActiveLLM() LLMProvider {
	provider := c.activeLLM()
	// The resolved key is the only plaintext that ever leaves this package:
	// everything the file holds, this function returns it already resolved,
	// and the file itself keeps the reference.
	provider.APIKey = Secret(provider.APIKey)
	return provider
}

func (c *Config) activeLLM() LLMProvider {
	c.MigrateLegacyProvider()
	id := strings.TrimSpace(c.ActiveProvider)
	if id == "" {
		return c.withRuntimeSelection(LLMProvider{})
	}
	profile, ok := c.ProviderProfile(id)
	if !ok {
		profile = ProviderProfile{}
	}
	return c.withRuntimeSelectionFor(id, standaloneProfile(profile))
}

// withRuntimeSelectionFor adopts the runtime-selected provider, but only when
// it names this id. Adopting any runtime selection regardless of id sent one
// provider's runs to another's endpoint whenever the two disagreed, with no
// error anywhere.
func (c *Config) withRuntimeSelectionFor(id string, base LLMProvider) LLMProvider {
	if strings.TrimSpace(base.URL) != "" {
		return base
	}
	state, profile, found := activeRuntimeSelection()
	if !found || state.Provider != id || strings.TrimSpace(profile.URL) == "" {
		return base
	}
	merged := mergeProfile(base, profile)
	// Reasoning lives beside the profile in the runtime state rather than inside
	// it, and is a session setting the menu maintains, so it has to be picked up
	// separately or the CLI silently runs at the provider default while the daemon
	// runs at the level the user chose.
	if strings.TrimSpace(merged.Reasoning) == "" {
		merged.Reasoning = state.Reasoning
	}
	return merged
}

// withRuntimeSelection adopts the provider the running service selected, but only
// when nothing else named an endpoint.
//
// The trigger is an unresolved endpoint: only a named profile with an endpoint
// counts as configured, otherwise the legacy runtime selection may still serve.
func (c *Config) withRuntimeSelection(base LLMProvider) LLMProvider {
	if strings.TrimSpace(base.URL) != "" {
		return base
	}
	state, profile, found := activeRuntimeSelection()
	if !found || strings.TrimSpace(profile.URL) == "" {
		return base
	}
	merged := mergeProfile(base, profile)
	// Reasoning lives beside the profile in the runtime state rather than inside
	// it, and is a session setting the menu maintains, so it has to be picked up
	// separately or the CLI silently runs at the provider default while the daemon
	// runs at the level the user chose.
	if strings.TrimSpace(merged.Reasoning) == "" {
		merged.Reasoning = state.Reasoning
	}
	return merged
}

func (c *Config) ProviderProfile(id string) (ProviderProfile, bool) {
	if profile, ok := c.ProviderProfiles[id]; ok {
		// A stored "$faze:<name>" reference resolves here, at the read
		// boundary: the struct the file holds keeps the reference, so a Save
		// round-trip never writes the plaintext back into config.json.
		profile.APIKey = Secret(profile.APIKey)
		return profile, true
	}
	return ProviderProfile{}, false
}

func (c *Config) ProviderIDs() []string {
	c.MigrateLegacyProvider()
	ids := make([]string, 0, len(c.ProviderProfiles))
	for id := range c.ProviderProfiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Load loads config from config file + env override + defaults.
// LoadPersisted reads the configuration as stored, without environment overrides.
//
// Load is right for running and wrong for editing. It applies CERAA_* on top of
// the file, so a command that loads and then saves turns a runtime override into
// permanent configuration: setup would write the environment's provider, model
// and token limits into config.json, and unsetting the variable afterwards would
// change nothing. This is the base an editing command should save from.
func LoadPersisted() (*Config, error) {
	cfg := DefaultConfig()
	if err := loadFile(cfg); err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	cfg.MigrateLegacyProvider()
	cfg.migrateRuntimeDefaultProfile()
	armCredentialRedaction(cfg)
	return cfg, nil
}

func Load() (*Config, error) {
	cfg := DefaultConfig()

	if err := loadFile(cfg); err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	applyEnv(cfg)
	cfg.MigrateLegacyProvider()
	cfg.migrateRuntimeDefaultProfile()
	armCredentialRedaction(cfg)
	return cfg, nil
}

// armCredentialRedaction registers the credentials a loaded config holds
// with the scrubber. Save already did this for new values, but a process
// that only loads (CLI, TUI) never armed the ones it read, so its first
// provider error could quote a key into a log whole.
func armCredentialRedaction(cfg *Config) {
	for _, value := range cfg.CredentialValues() {
		redact.RegisterLiteral(value)
	}
}

// applyEnv overlays CERAA_* onto a loaded config.
//
// Split out of Load so the process-wide Load and the Store's Update apply
// exactly the same rules. Two copies of an override list is how a variable
// ends up honoured on one path and ignored on the other.
func applyEnv(cfg *Config) {
	if v := env("PROVIDER"); v != "" {
		cfg.ActiveProvider = v
	}
	if v := env("API_URL"); v != "" {
		cfg.LLM.URL = v
	}
	if v := env("MODEL"); v != "" {
		cfg.LLM.Model = v
	}
	if v := env("API_KEY"); v != "" {
		cfg.LLM.APIKey = v
	}
	// Reasoning sits beside the model rather than inside the LLM block, so it is
	// overridden here rather than in the block above. Every other model-facing
	// setting had an env override and this one did not, which meant the effort the
	// banner reports could only be changed by editing the file.
	if v := env("REASONING"); v != "" {
		cfg.Reasoning = v
	}
	if v := env("CONTEXT_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.LLM.ContextLimit = n
		}
	}
	if v := env("MAX_OUTPUT_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.LLM.MaxOutputTokens = n
		}
	}
	if v := env("PROMPT_CACHE_MODE"); v != "" {
		cfg.LLM.PromptCacheMode = v
	}
	if v := env("PROMPT_CACHE_TTL"); v != "" {
		cfg.LLM.PromptCacheTTL = v
	}
	if v := env("SERVICE_TIER"); v != "" {
		cfg.LLM.ServiceTier = v
	}
	if v := env("SUBSCRIPTION"); v != "" {
		cfg.LLM.Subscription = v
	}
	if v := env("HERMES_PROVIDER"); v != "" {
		cfg.LLM.HermesProvider = v
	}
	if v := env("SESSION_FILE"); v != "" {
		cfg.SessionFile = v
	}
	if v := env("WORKSPACE_ROOT"); v != "" {
		cfg.WorkspaceRoot = v
	}
	if v := env("TOOL_OUTPUT_DIR"); v != "" {
		cfg.ToolOutputDir = v
	}
	if v := env("MAX_TOOL_RESULT_CHARS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxToolResultChars = n
		}
	}
	if v := env("MAX_CONCURRENT_TOOLS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxConcurrentTools = n
		}
	}
	if v := env("MODEL_CATALOG_URL"); v != "" {
		cfg.ModelCatalogURL = v
	}
	if v := env("MODEL_CATALOG_CACHE"); v != "" {
		cfg.ModelCatalogCache = v
	}
	if v := env("MODEL_CATALOG_REFRESH_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.ModelCatalogRefreshHours = n
		}
	}
	if v := env("TITLE_API_URL"); v != "" {
		cfg.TitleAPIURL = v
	}
	if v := env("TITLE_MODEL"); v != "" {
		cfg.TitleModel = v
	}

	if v := env("EVALUATION_FILE"); v != "" {
		cfg.EvaluationFile = v
	}
	if v := env("SCHEDULER_FILE"); v != "" {
		cfg.SchedulerFile = v
	}
	if v := env("APP_TOKEN"); v != "" {
		cfg.AppToken = v
	}
	if v := env("APP_FILES_DIR"); v != "" {
		cfg.AppFilesDir = v
	}
	applyHealthEnv(&cfg.Health)
}

// applyHealthEnv overlays CERAA_HEALTH_* onto the health policy. An
// unparseable value is ignored rather than failing config load: a typo in
// a threshold must not stop the daemon booting, and the compiled default
// it falls back to is the safe one.
func applyHealthEnv(h *HealthConfig) {
	boolEnv := func(name string, dst **bool) {
		switch strings.ToLower(strings.TrimSpace(env(name))) {
		case "1", "true", "yes", "on":
			v := true
			*dst = &v
		case "0", "false", "no", "off":
			v := false
			*dst = &v
		}
	}
	intEnv := func(name string, dst *int) {
		if v := env(name); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	floatEnv := func(name string, dst *float64) {
		if v := env(name); v != "" {
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				*dst = n
			}
		}
	}
	boolEnv("HEALTH_ENABLED", &h.Enabled)
	boolEnv("HEALTH_ALERTS", &h.AlertsEnabled)
	boolEnv("HEALTH_PROVIDER_PROBE", &h.ProviderProbe)
	intEnv("HEALTH_INTERVAL_SECONDS", &h.IntervalSeconds)
	intEnv("HEALTH_COOLDOWN_SECONDS", &h.CooldownSeconds)
	floatEnv("HEALTH_DISK_WARN_PERCENT", &h.DiskWarnPercent)
	floatEnv("HEALTH_DISK_CRITICAL_PERCENT", &h.DiskCriticalPercent)
	floatEnv("HEALTH_MEMORY_WARN_PERCENT", &h.MemoryWarnPercent)
	floatEnv("HEALTH_MEMORY_CRITICAL_PERCENT", &h.MemoryCriticalPercent)
	intEnv("HEALTH_BACKUP_WARN_AGE_HOURS", &h.BackupWarnAgeHours)
	intEnv("HEALTH_BACKUP_CRITICAL_AGE_HOURS", &h.BackupCriticalAgeHours)
	intEnv("HEALTH_RUN_FAILURE_WINDOW_HOURS", &h.RunFailureWindowHours)
	intEnv("HEALTH_RUN_FAILURE_WARN_COUNT", &h.RunFailureWarnCount)
	intEnv("HEALTH_RUN_FAILURE_CRITICAL_COUNT", &h.RunFailureCriticalCount)
	intEnv("HEALTH_POLL_STALE_SECONDS", &h.PollStaleSeconds)
	intEnv("HEALTH_SCHEDULER_OVERDUE_SECONDS", &h.SchedulerOverdueSeconds)
}

// loadedFrom records which file the last loadFile actually read, or empty when it
// read none. A config assembled from a legacy location is working, and the only way
// to know that is to be told, so the path is surfaced rather than inferred.
var loadedFrom string

// Selection is the model-facing choice, read as one value.
//
// It exists so a reader cannot pick the model from one file and the provider from
// another. The menus used to do exactly that: provider and profiles came from
// bridge-state.json while the CLI read config.json, so a screen could describe a
// provider the run path was not using.
type Selection struct {
	ActiveProvider string                     `json:"active_provider,omitempty"`
	Model          string                     `json:"model,omitempty"`
	Agent          string                     `json:"agent,omitempty"`
	Reasoning      string                     `json:"reasoning,omitempty"`
	Profiles       map[string]ProviderProfile `json:"provider_profiles,omitempty"`
}

// LoadSelection reads the model-facing selection from the one config file.
func LoadSelection() (Selection, error) {
	cfg, err := Load()
	if err != nil {
		return Selection{}, err
	}
	return Selection{
		ActiveProvider: strings.TrimSpace(cfg.ActiveProvider),
		Model:          strings.TrimSpace(cfg.Model),
		Agent:          strings.TrimSpace(cfg.Agent),
		Reasoning:      strings.TrimSpace(cfg.Reasoning),
		Profiles:       cfg.ProviderProfiles,
	}, nil
}

// LoadedFrom is the path the most recent Load read, empty if it read no file.
func LoadedFrom() string { return loadedFrom }

// loadFile reads the canonical config.json, falling back to the pre-consolidation
// locations so an existing install is not orphaned by the path change.
//
// The canonical path is tried first and alone decides the result when it exists:
// consulting the fallbacks first would let a stray ./ceraa.json in a working
// directory keep shadowing the real one indefinitely.
func loadFile(cfg *Config) error {
	loadedFrom = ""
	for _, path := range paths.ConfigCandidates() {
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if err := json.Unmarshal(data, cfg); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		loadedFrom = path
		return nil
	}
	return nil
}

func Save(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	// A config change can introduce a new credential; arm the redactor
	// with the new values before anything can log them.
	for _, value := range cfg.CredentialValues() {
		redact.RegisterLiteral(value)
	}
	path := filepath.Join(paths.DataDir(), "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create config temp file: %w", err)
	}
	tmpPath := tmp.Name()
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set config permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close config: %w", err)
	}
	previous, _ := os.ReadFile(path)
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	remove = false
	auditConfigChange(previous, data, cfg)
	return nil
}

// auditConfigChange records which top-level config keys changed, never
// their values: a provider switch and a credential rotation look the same
// here (key names only), which is the point. A save that changes nothing
// records nothing.
func auditConfigChange(previous, next []byte, cfg *Config) {
	changed := changedTopLevelKeys(previous, next)
	if len(changed) == 0 {
		return
	}
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    "config.changed",
		Actor:   auditlog.Actor{ID: "local", Role: "operator", Source: "config"},
		Scope:   "owner",
		Outcome: "saved",
		Summary: "changed: " + strings.Join(changed, ", "),
		Detail: map[string]string{
			"changed_keys":    strings.Join(changed, ","),
			"active_provider": cfg.ActiveProvider,
			"model":           cfg.Model,
		},
	})
}

func changedTopLevelKeys(previous, next []byte) []string {
	var before, after map[string]json.RawMessage
	_ = json.Unmarshal(previous, &before)
	if err := json.Unmarshal(next, &after); err != nil {
		return nil
	}
	var changed []string
	for key, value := range after {
		if old, ok := before[key]; !ok || string(old) != string(value) {
			changed = append(changed, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	return changed
}

// candidatePaths lists config.json locations in precedence order. The legacy
// locations are appended so an install that has not been moved still finds its
// config, and a Ceraa config always takes precedence over a pre-rename one.
func candidatePaths() []string {
	return paths.ConfigCandidates()
}

// RuntimeState is the provider selection the running service persists.
//
// DEPRECATED: the provider selection moved into Config itself, so that config has
// exactly one source of truth. This type and the reader below exist only to fold
// an old bridge-state.json into the consolidated config, and are removed once no
// install still needs the migration.
//
// It used to live in bridge-state.json beside chat, project and permission state,
// which is what let the menu and the run path disagree about which provider was
// active: they read the same fact through two different files with two different
// precedence rules. A provider activated from Telegram was therefore invisible to
// the CLI, which reported no endpoint configured for a provider that was working a
// moment earlier.
type RuntimeState struct {
	Provider         string                     `json:"provider,omitempty"`
	Model            string                     `json:"model,omitempty"`
	Reasoning        string                     `json:"reasoning,omitempty"`
	ProviderProfiles map[string]ProviderProfile `json:"provider_profiles,omitempty"`
}

// runtimeStateFile is the on-disk name of the runtime selection.
const runtimeStateFile = "bridge-state.json"

// LoadRuntimeState reads the provider selection the service persisted.
//
// A missing or unreadable file is not an error: a fresh install has no service
// state yet, and that is a normal condition rather than a failure.
func LoadRuntimeState() (RuntimeState, error) {
	var state RuntimeState
	raw, err := os.ReadFile(filepath.Join(paths.DataDir(), runtimeStateFile))
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return state, err
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return RuntimeState{}, fmt.Errorf("parse %s: %w", runtimeStateFile, err)
	}
	return state, nil
}

// activeRuntimeSelection returns the provider the service is currently serving,
// along with the state it came from.
func activeRuntimeSelection() (RuntimeState, ProviderProfile, bool) {
	state, err := LoadRuntimeState()
	if err != nil || len(state.ProviderProfiles) == 0 {
		return RuntimeState{}, ProviderProfile{}, false
	}
	id := state.Provider
	if id == "" || id == "default" {
		profile, ok := state.ProviderProfiles["default"]
		if !ok {
			return RuntimeState{}, ProviderProfile{}, false
		}
		state.Provider = "config"
		return state, profile, true
	}
	profile, ok := state.ProviderProfiles[id]
	if !ok {
		return RuntimeState{}, ProviderProfile{}, false
	}
	return state, profile, true
}
