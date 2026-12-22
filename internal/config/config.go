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
	"sync"

	"ceraa/internal/auditlog"
	"ceraa/internal/logger"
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
	CompactAtPercent *int `json:"compact_at_percent,omitempty"`
	// Context350kMigrated records that the one-time upgrade migration of
	// stored provider context limits to the 350k default has run, so a
	// limit the user deliberately sets below 350k afterwards stays set.
	Context350kMigrated      bool           `json:"context_350k_migrated,omitempty"`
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

// ProviderProfile is a named provider selection. It is an alias, not a
// copy: the profile and the resolved provider carry exactly the same
// fields, and keeping two near-duplicate structs converted by hand per
// surface is how reasoning vocabulary and service tier were dropped on
// one surface and kept on another. One struct means every field
// round-trips by construction, including fields added later.
type ProviderProfile = LLMProvider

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
	if override := strings.TrimSpace(envs.Raw(WorkspaceRootEnv)); override != "" {
		return override
	}
	if configured != "" {
		return configured
	}
	return defaultWorkspaceRoot()
}

// baseProviderID names the provider defined by the base llm block (the
// file's llm section, or the CERAA_* environment overlay on it) when no
// named profile is selected. It is a resolution label, not a stored
// profile: nothing is written under this name unless the user saves a
// profile with it, and a stored profile of this name is an ordinary
// named profile that serves only when selected.
const baseProviderID = "config"

// baseProviderConfigured reports whether the base llm block defines a
// provider at all. A block carrying only tuning defaults (the compiled
// MaxOutputTokens) defines nothing.
func (c *Config) baseProviderConfigured() bool {
	base := c.LLM
	return strings.TrimSpace(base.URL) != "" || strings.TrimSpace(base.Model) != "" ||
		strings.TrimSpace(base.APIKey) != "" || strings.TrimSpace(base.Subscription) != "" ||
		strings.TrimSpace(base.HermesProvider) != ""
}

// EffectiveProviderID names the provider that will actually serve: the
// selected named profile, or the base-block provider when nothing is
// selected. Reporting ActiveProvider directly printed "provider=" with
// nothing after it on an install serving from the base block.
func (c *Config) EffectiveProviderID() string {
	id := strings.TrimSpace(c.ActiveProvider)
	if id != "" {
		if _, ok := c.ProviderProfiles[id]; ok || id != "default" {
			return id
		}
		// A selection of "default" with no such profile is the retired
		// synthetic name; it selects nothing, so the base block decides.
	}
	if c.baseProviderConfigured() {
		return baseProviderID
	}
	return ""
}

// RemoveProviderProfile deletes a stored profile from config.json. The
// base-block provider is not a stored profile, so it cannot be removed
// here: it is defined by the llm block or the environment, and removing
// it means editing those.
func (c *Config) RemoveProviderProfile(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("provider name is empty")
	}
	if _, ok := c.ProviderProfiles[id]; !ok {
		return fmt.Errorf("no provider named %s", id)
	}
	// Delete under the Store lock against the stored document, not this
	// possibly stale copy, then mirror the result on the receiver.
	if err := NewStore().Update(func(stored *Config) error {
		if _, ok := stored.ProviderProfiles[id]; !ok {
			return fmt.Errorf("no provider named %s", id)
		}
		delete(stored.ProviderProfiles, id)
		if strings.TrimSpace(stored.ActiveProvider) == id {
			stored.ActiveProvider = ""
		}
		return nil
	}); err != nil {
		return err
	}
	delete(c.ProviderProfiles, id)
	if strings.TrimSpace(c.ActiveProvider) == id {
		c.ActiveProvider = ""
	}
	return nil
}

// ActiveLLM resolves the provider to serve with.
//
// A selected named profile serves exactly as stored: a name with no
// profile fails closed as unconfigured rather than inheriting the base
// block, which sent one provider's runs to another's endpoint with no
// error anywhere. With nothing selected, the base llm block serves;
// that is where the CERAA_* environment provider lands, and applyEnv
// clears the selection when an env endpoint is meant to win.
// HasEffectiveProvider reports whether a run would resolve to a
// provider that can actually serve: a selected profile that exists,
// or a configured base block. An empty or dangling selection with no
// base block resolves to the zero provider and the run fails with an
// empty model, which is the state a first Mini App profile save used
// to leave behind.
func (c *Config) HasEffectiveProvider() bool {
	p := c.activeLLM()
	return strings.TrimSpace(p.URL) != "" || strings.TrimSpace(p.Model) != "" ||
		strings.TrimSpace(p.Subscription) != "" || strings.TrimSpace(p.HermesProvider) != ""
}

func (c *Config) ActiveLLM() LLMProvider {
	provider := c.activeLLM()
	// The resolved key is the only plaintext that ever leaves this package:
	// everything the file holds, this function returns it already resolved,
	// and the file itself keeps the reference.
	provider.APIKey = Secret(provider.APIKey)
	return provider
}

func (c *Config) activeLLM() LLMProvider {
	id := strings.TrimSpace(c.ActiveProvider)
	if id == "" {
		if c.baseProviderConfigured() {
			return c.LLM
		}
		return LLMProvider{}
	}
	if profile, ok := c.ProviderProfiles[id]; ok {
		return profile
	}
	if id == "default" && c.baseProviderConfigured() {
		return c.LLM
	}
	return LLMProvider{}
}

func (c *Config) ProviderProfile(id string) (ProviderProfile, bool) {
	// The base-block provider answers to its label while it is the one
	// serving (nothing selected, or only the retired synthetic
	// "default" selection), so a caller resolving the effective
	// provider finds the env/file definition even when a stored profile
	// happens to share the name. A selected profile of that name is
	// reached through the stored map below.
	selected := strings.TrimSpace(c.ActiveProvider)
	if selected == "default" {
		if _, ok := c.ProviderProfiles[selected]; !ok {
			selected = ""
		}
	}
	if id == baseProviderID && selected == "" && c.baseProviderConfigured() {
		profile := c.LLM
		profile.APIKey = Secret(profile.APIKey)
		return profile, true
	}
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
	ids := make([]string, 0, len(c.ProviderProfiles)+1)
	for id := range c.ProviderProfiles {
		ids = append(ids, id)
	}
	if c.baseProviderConfigured() {
		if _, ok := c.ProviderProfiles[baseProviderID]; !ok {
			ids = append(ids, baseProviderID)
		}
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
	armCredentialRedaction(cfg)
	return cfg, nil
}

func Load() (*Config, error) {
	cfg := DefaultConfig()

	if err := loadFile(cfg); err != nil {
		return nil, fmt.Errorf("config file: %w", err)
	}
	applyEnv(cfg)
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

var envProviderWarned sync.Once

func warnEnvProviderOnce(message string) {
	envProviderWarned.Do(func() { logger.Warn(message) })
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
	// Env provider precedence, decided here and nowhere else. An env
	// endpoint (CERAA_API_URL) is a provider definition in the base
	// block: it wins over a named profile selected in the file, by
	// clearing the selection so the base block serves. It used to land
	// in an unselected profile while runs kept using the file profile,
	// with no warning. An explicit CERAA_PROVIDER pin is the one thing that
	// outranks it, and a lone CERAA_MODEL or CERAA_API_KEY does not
	// redefine the provider: both ignored cases warn once instead of
	// failing silently.
	switch {
	case env("API_URL") != "" && env("PROVIDER") == "":
		cfg.ActiveProvider = ""
	case env("API_URL") != "" && env("PROVIDER") != "":
		warnEnvProviderOnce("CERAA_API_URL is set but CERAA_PROVIDER pins a named profile; the env endpoint is ignored")
	case (env("MODEL") != "" || env("API_KEY") != "") &&
		strings.TrimSpace(cfg.ActiveProvider) != "" &&
		strings.TrimSpace(cfg.ActiveProvider) != "default":
		warnEnvProviderOnce("CERAA_MODEL/CERAA_API_KEY are set without CERAA_API_URL while a named provider profile is active; they do not override the profile")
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

// loadedFrom records which file the last loadFile actually read, or empty
// when it read none.
var loadedFrom string

// Selection is the model-facing choice, read as one value.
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

// migratedContextLimit is the default context window stored provider
// limits were migrated to on upgrade. It mirrors
// llm.FallbackContextWindow; config cannot import llm without dragging
// the provider stack into every config reader, so the number is stated
// here and the two must move together.
const migratedContextLimit = 350000

// migrateContextLimits is the one-time upgrade migration of stored
// provider context limits to the 350k default. Profiles saved under the
// old defaults carry a stored limit (a Codex profile at 200k, say) that
// would otherwise keep governing runs after the default moved, so the
// install would never actually be on 350k. Every stored nonzero limit
// below 350k, in the base llm block and in each named profile, is
// raised to 350k exactly once: the marker is set in memory here and
// persisted by the next save, and once it is on disk a limit the user
// deliberately sets below 350k stays set. An unset limit stays unset
// (the resolver already defaults it to 350k) and a limit above 350k is
// a deliberate larger window, left alone. Running it again is a no-op,
// including on a config that was migrated in memory but never saved.
func migrateContextLimits(cfg *Config) {
	if cfg.Context350kMigrated {
		return
	}
	cfg.Context350kMigrated = true
	if cfg.LLM.ContextLimit > 0 && cfg.LLM.ContextLimit < migratedContextLimit {
		cfg.LLM.ContextLimit = migratedContextLimit
	}
	for id, profile := range cfg.ProviderProfiles {
		if profile.ContextLimit > 0 && profile.ContextLimit < migratedContextLimit {
			profile.ContextLimit = migratedContextLimit
			cfg.ProviderProfiles[id] = profile
		}
	}
}

// loadFile reads the canonical config.json, the one location config is
// read from and written to. The pre-consolidation fallback locations
// (XDG, ./ceraa.json) are retired: an install still holding its config
// there must move it to the data directory.
func loadFile(cfg *Config) error {
	loadedFrom = ""
	path := paths.ConfigFile()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			migrateContextLimits(cfg)
			return nil
		}
		return err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.ProviderProfiles == nil {
		cfg.ProviderProfiles = map[string]ProviderProfile{}
	}
	migrateContextLimits(cfg)
	loadedFrom = path
	return nil
}

// Save replaces the whole config document through the Store, under its
// lock. Production edits use Store.Update, which re-reads under the
// lock; Save remains for callers holding a complete document. It used
// to write directly with no lock, racing menu writes through
// Store.Update in the same process.
func Save(cfg *Config) error {
	return NewStore().Replace(cfg)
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
