package telegram

import (
	"bytes"
	"ceraa/internal/envs"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/coordinator"
	"ceraa/harness/evaluation"
	"ceraa/harness/goal"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/internal/logger"

	"ceraa/harness/permission"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
	"ceraa/harness/snapshot"
	"ceraa/harness/todo"
	"ceraa/harness/tool"
	"ceraa/internal"
	"ceraa/internal/agent"
	"ceraa/internal/build"
	"ceraa/internal/claudeauth"
	"ceraa/internal/clineauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/config"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/hermesauth"
	"ceraa/internal/miniapp"
	"ceraa/internal/minimaxauth"
	"ceraa/internal/modelrefresh"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
	"ceraa/internal/xaiauth"
)

// Control wiring: the dashboard's backend, injected into the Mini App server.
//
// Each function here reads the stores the bot already owns and returns only
// what the page may show. Credentials never appear: profiles carry a has-key
// flag, secrets carry lengths, and the values stay in the store. The shapes
// are miniapp's structs, so this package fills them and the page package
// stays free of harness imports.

// webControl assigns the dashboard's backend into the Mini App server config.
// One line per concern, each naming the function that owns it, so a missing
// wire is visible here rather than as a 503 discovered from the page.
func webControl(cfg *miniapp.Config, token string, tunnelAddr func() string) {
	cfg.Meta = webMeta
	cfg.Providers = webProviders
	cfg.ProviderModels = webProviderModels
	cfg.SetActiveProvider = webSetActiveProvider
	cfg.SaveProvider = webSaveProvider
	cfg.DeleteProvider = webDeleteProvider
	cfg.Subscriptions = webSubscriptions
	cfg.SubscriptionAction = webSubscriptionAction(token)
	cfg.Catalog = webCatalog
	cfg.Mcps = webMcps
	cfg.RefreshCatalog = webRefreshCatalog
	cfg.RunParams = webRunParams
	cfg.SetRunParams = webSetRunParams
	cfg.Tools = webTools
	cfg.SetToolAllowed = webSetToolAllowed
	cfg.Secrets = webSecretLengths
	cfg.Skills = webSkills
	cfg.TriggerCompaction = webTriggerCompaction
	cfg.SetTimezone = webSetTimezone
	cfg.Schedules = webSchedules
	cfg.AddSchedule = webAddSchedule
	cfg.DeleteSchedule = webDeleteSchedule
	cfg.Stats = webStats
	cfg.Activity = webActivity
	cfg.Files = webFiles
	cfg.ReadFile = webReadFile
	cfg.WriteFile = webWriteFile
	cfg.DeleteFile = webDeleteFile
	cfg.Suggest = webSuggest
	cfg.Status = webStatus(tunnelAddr)
	cfg.Snapshots = webSnapshots
	cfg.RevertSnapshot = webRevertSnapshot
	cfg.Worktrees = webWorktrees
	cfg.Todos = webTodos
	cfg.Goal = webGoal
	cfg.SetTodo = webSetTodo
	cfg.RenameSession = webRenameSession
	cfg.DeleteSession = webDeleteSession
	cfg.Projects = webProjects
	cfg.SetProject = webSetProject
	cfg.StopActiveRun = stopActiveRun
	cfg.Groups = webGroups
	cfg.SetGroup = webSetGroup
}

func webMeta() map[string]any {
	levels := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	// The levels mirror llm's ReasonLevel constants. A level renamed there
	// must be renamed here too, which is why this list is built beside the
	// validation it has to agree with rather than quoted in the page.
	for _, level := range levels {
		if !llm.ReasonLevel(level).Valid() {
			levels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
			break
		}
	}
	registry := tool.DefaultRegistry()
	inventory := registry.All()
	toolIDs := make([]string, 0, len(inventory))
	for _, t := range inventory {
		toolIDs = append(toolIDs, t.Name())
	}
	return map[string]any{
		"reasoning_levels":  levels,
		"tool_ids":          toolIDs,
		"reserved_prefixes": secret.ReservedPrefixes(),
		"source_tree":       "/workspace/development/ceraa",
	}
}

// servedModels returns only a live-fetched subscription list. Plain profiles
// and subscriptions without a live list use configured/manual models.
func servedModels(subscription string, hasKey bool) []string {
	if subscription == "" {
		return nil
	}
	return llm.SubscriptionModels(subscription)
}

func webProviders() (string, []miniapp.ProviderEntry, error) {
	active := defaultState.provider()
	profiles := providers.profiles()
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, _ := config.Load()
	var catalog *llm.CatalogClient
	if cfg != nil {
		catalog = llm.NewCatalogClient(cfg.ModelCatalogURL, cfg.ModelCatalogCache, time.Duration(cfg.ModelCatalogRefreshHours)*time.Hour)
	}
	list := []miniapp.ProviderEntry{}
	for _, name := range names {
		profile := profiles[name]
		entry := miniapp.ProviderEntry{
			ID:           name,
			Endpoint:     profile.URL,
			Model:        profile.Model,
			Reasoning:    profile.Reasoning,
			ContextLimit: profile.ContextLimit,
			OutputCap:    profile.MaxOutputTokens,
			CacheMode:    profile.PromptCacheMode,
			HasKey:       strings.TrimSpace(profile.APIKey) != "",
			Subscription: llm.IsSubscription(profile.Subscription),
			Models:       servedModels(profile.Subscription, strings.TrimSpace(profile.APIKey) != ""),
		}
		// Pricing comes from the catalog when it knows the model, and the
		// entry reports unusable otherwise. A lookup that fails for any
		// reason, including the network being gone, is unusable rather than
		// an error, because one unknown model must not hide the rest.
		if catalog != nil && strings.TrimSpace(profile.Model) != "" {
			if metadata, err := catalog.Lookup(ctx, profile.Model); err == nil {
				entry.PricingUsable = metadata.PricingUsable()
			}
		}
		list = append(list, entry)
	}
	return active, list, nil
}

var endpointModelsCache = struct {
	sync.Mutex
	entries map[string]struct {
		models []string
		at     time.Time
	}
}{entries: map[string]struct {
	models []string
	at     time.Time
}{}}

// webProviderModels resolves a picker's list live on open: subscription
// catalog APIs, or the custom endpoint's own /models with its stored key
// server-side. Cached 15 minutes; configured model stays the fallback.
func webProviderModels(ctx context.Context, id string) ([]string, string, error) {
	profile, ok := providers.profiles()[id]
	if !ok {
		return nil, "none", fmt.Errorf("no provider called %s", id)
	}
	if profile.Subscription != "" {
		return modelrefresh.RefreshOne(ctx, profile.Subscription)
	}
	endpointModelsCache.Lock()
	if entry, hit := endpointModelsCache.entries[id]; hit && time.Since(entry.at) < modelrefresh.CacheTTL {
		models := append([]string(nil), entry.models...)
		endpointModelsCache.Unlock()
		return models, "cache", nil
	}
	endpointModelsCache.Unlock()
	models, err := modelrefresh.FetchEndpointModels(ctx, profile.URL, profile.APIKey)
	if err == nil && len(models) > 0 {
		seen := map[string]bool{}
		cleaned := models[:0]
		for _, m := range models {
			m = strings.TrimSpace(m)
			if m == "" || seen[strings.ToLower(m)] {
				continue
			}
			seen[strings.ToLower(m)] = true
			cleaned = append(cleaned, m)
		}
		endpointModelsCache.Lock()
		endpointModelsCache.entries[id] = struct {
			models []string
			at     time.Time
		}{append([]string(nil), cleaned...), time.Now()}
		endpointModelsCache.Unlock()
		return cleaned, "live", nil
	}
	endpointModelsCache.Lock()
	entry, hit := endpointModelsCache.entries[id]
	endpointModelsCache.Unlock()
	if hit {
		return entry.models, "cache", err
	}
	return nil, "none", err
}

func webSetActiveProvider(id string) error {
	return defaultState.setProvider(id)
}

// providerOrigin reduces an endpoint to the scheme and host a credential
// would be sent to. A path change on the same origin keeps the credential
// with the same party; anything unparseable compares as itself, so a
// malformed stored value never silently matches a new one.
func providerOrigin(endpoint string) string {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.ToLower(strings.TrimSpace(endpoint))
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
}

// webSaveProvider creates or replaces a stored profile. The map arrives from
// JSON, so every field is validated before anything is written: one bad field
// must not store a profile the runner then chokes on.
func webSaveProvider(id string, profile map[string]any) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("give the provider a name")
	}
	if id == "default" {
		return fmt.Errorf("pick a provider by name; there is no default one")
	}
	// Start from what is already stored, not from a zero value. The form carries
	// six of the ten profile fields, so building the replacement from the body
	// alone silently reset the four the page cannot see: the cache TTL, the
	// subscription it draws its key from, and the Hermes provider. Editing a
	// model in the dashboard used to unbind those. Only fields the body
	// actually carries are overwritten below.
	stored := config.ProviderProfile{}
	if existing, ok := providers.profiles()[id]; ok {
		stored = existing
	}
	if raw, ok := profile["endpoint"].(string); ok {
		stored.URL = strings.TrimSpace(raw)
	}
	if stored.URL == "" {
		return fmt.Errorf("add the provider address")
	}
	if raw, ok := profile["model"].(string); ok {
		stored.Model = strings.TrimSpace(raw)
	}
	if stored.Model == "" {
		return fmt.Errorf("pick a model")
	}
	// Moving a profile to a new origin while keeping its stored
	// credential hands that credential to the new host on the next run.
	// A dashboard session holder could point an existing profile at a
	// server they control and collect the key without ever seeing it.
	// So an origin change must re-enter the key, and a
	// subscription-bound profile, whose credential the form cannot
	// re-enter, cannot be moved from here at all.
	if existing, ok := providers.profiles()[id]; ok && existing.URL != "" &&
		providerOrigin(existing.URL) != providerOrigin(stored.URL) {
		if existing.Subscription != "" || existing.HermesProvider != "" {
			return fmt.Errorf("this provider is tied to a subscription sign-in, so its address cannot be changed here")
		}
		if raw, ok := profile["api_key"].(string); !ok || strings.TrimSpace(raw) == "" {
			if strings.TrimSpace(existing.APIKey) != "" {
				return fmt.Errorf("the provider address changed, so enter the key again; the saved key is not carried to a new address")
			}
		}
	}
	if raw, ok := profile["api_key"].(string); ok && strings.TrimSpace(raw) != "" {
		// A key arrives only when the user typed a new one. An empty value
		// keeps the stored key, so editing a profile's model does not blank
		// its credential by accident.
		stored.APIKey = raw
	} else if existing, ok := providers.profiles()[id]; ok {
		stored.APIKey = existing.APIKey
	}
	if raw, ok := profile["reasoning"].(string); ok && strings.TrimSpace(raw) != "" {
		if !llm.ReasonLevel(strings.TrimSpace(raw)).Valid() {
			return fmt.Errorf("I do not know that thinking level: %s", raw)
		}
		stored.Reasoning = strings.TrimSpace(raw)
	}
	if raw, ok := profile["context_limit"].(float64); ok {
		if raw < 0 {
			return fmt.Errorf("the memory limit cannot be below zero")
		}
		stored.ContextLimit = int(raw)
	}
	if raw, ok := profile["output_cap"].(float64); ok {
		if raw < 0 {
			return fmt.Errorf("the longest reply cannot be below zero")
		}
		stored.MaxOutputTokens = int(raw)
	}
	if raw, ok := profile["cache_mode"].(string); ok {
		stored.PromptCacheMode = strings.TrimSpace(raw)
	}
	return defaultState.setProviderProfile(id, stored)
}

func webDeleteProvider(id string) error {
	removed, err := defaultState.removeProviderProfile(id)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("no provider called %s", id)
	}
	return nil
}

func webSubscriptions() ([]miniapp.SubscriptionEntry, error) {
	active := ""
	if selection, err := config.LoadSelection(); err == nil {
		active = selection.ActiveProvider
	}
	entries := []miniapp.SubscriptionEntry{
		{ID: "codex", Label: "Codex", SignedIn: codexauth.Authenticated(), Active: active == llm.CodexSubscription},
		{ID: "hermes", Label: "Hermes", SignedIn: hermesauth.SignedIn(), Active: active == llm.HermesSubscription},
		{ID: "xai", Label: "xAI", SignedIn: xaiauth.SignedIn(), Active: active == llm.XAISubscription},
		{ID: "minimax", Label: "MiniMax", SignedIn: minimaxauth.SignedIn(minimaxauth.RegionGlobal), Active: active == llm.MiniMaxSubscription},
		{ID: "cline", Label: "Cline", SignedIn: clineauth.SignedIn(), Active: active == llm.ClineSubscription},
		{ID: "opencode", Label: "OpenCode Zen", SignedIn: opencodeauth.SignedIn(), Active: active == llm.OpenCodeSubscription},
		{ID: "deepseek", Label: "DeepSeek", SignedIn: deepseekauth.SignedIn(), Active: active == llm.DeepSeekSubscription},
		{ID: "claude", Label: "Claude", SignedIn: claudeauth.SignedIn(), Active: active == llm.ClaudeSubscription},
	}
	return entries, nil
}

// webMcps snapshots the mcp roster for the Tools board. Read-only and
// cheap: the roster is already in memory, so the page pays no spawn.
func webMcps() []miniapp.McpEntry {
	roster := tool.McpRoster()
	out := make([]miniapp.McpEntry, 0, len(roster))
	for _, p := range roster {
		out = append(out, miniapp.McpEntry{
			Name:     p.Name,
			Auto:     p.Auto,
			Enabled:  p.Enabled,
			Ready:    p.Ready,
			Note:     p.Note,
			Source:   p.Source,
			Version:  p.Version,
			Digest:   p.Digest,
			Tools:    p.Tools,
			Deferred: p.Deferred,
		})
	}
	return out
}

func webCatalog() (map[string]any, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return catalogSnapshot(cfg), nil
}

func catalogSnapshot(cfg *config.Config) map[string]any {
	out := map[string]any{
		"source_url":    cfg.ModelCatalogURL,
		"refresh_hours": cfg.ModelCatalogRefreshHours,
		"last_refresh":  "never",
		"models":        -1,
	}
	path := cfg.ModelCatalogCache
	if path == "" {
		path = llm.DefaultModelCatalogCachePath()
	}
	if info, err := os.Stat(path); err == nil {
		out["last_refresh"] = info.ModTime().UTC().Format(time.RFC3339)
	}
	return out
}

func webRefreshCatalog() (map[string]any, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	client := llm.NewCatalogClient(cfg.ModelCatalogURL, cfg.ModelCatalogCache, time.Duration(cfg.ModelCatalogRefreshHours)*time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	models, err := client.List(ctx)
	out := catalogSnapshot(cfg)
	out["models"] = len(models)
	out["refreshed"] = err == nil
	if err != nil {
		// A failed refresh still reports the stale cache rather than nothing:
		// the dashboard shows what the runner will actually use.
		out["refresh_error"] = err.Error()
	}
	return out, nil
}

func webRunParams() map[string]any {
	cfg, _ := config.Load()
	model, agent := defaultState.values()
	out := map[string]any{
		"reasoning": defaultState.reasoning(),
		"agent":     agent,
		"model":     model,
	}
	if cfg != nil {
		// context_limit is reported raw so the row stays editable, but it is the
		// *base* block and it is deliberately unset by default - config.DefaultConfig
		// leaves it zero so the runner asks the model catalog. Reading that raw value
		// reported a window the agent never uses, and dividing it by a thousand
		// printed "0k tok".
		//
		// It also read the wrong block entirely when a provider profile is active.
		// mergeProfile folds the profile's limit onto the base, and ActiveLLM is
		// that merged view, so the limit in force is 200k from the profile while
		// cfg.LLM.ContextLimit alone still says zero. Resolving against the base
		// would have reported the fallback for a provider that states 200k, which
		// is a different kind of wrong: a plausible number rather than an obvious
		// one. Reusing llm.ResolveContextWindow keeps the dashboard on the runner's
		// resolution rule rather than a second one that can disagree with it.
		//
		// The model's advertised window is passed so this resolves the same number
		// the runner budgets against, including a downward correction. The catalog
		// can only lower a limit, so a missing or stale catalog leaves the
		// configured value in force rather than changing it. The advertised figure
		// travels alongside so the row can say what the model could take.
		active := cfg.ActiveLLM()
		effective, source, advertised := resolveContextLimitForDisplay(cfg)
		out["context_limit"] = active.ContextLimit
		out["context_limit_effective"] = effective
		out["context_limit_source"] = string(source)
		out["context_limit_advertised"] = advertised
		out["max_output_tokens"] = active.MaxOutputTokens
		out["max_tool_result_chars"] = cfg.MaxToolResultChars
		out["max_concurrent_tools"] = cfg.MaxConcurrentTools
		out["prompt_cache_mode"] = active.PromptCacheMode
		out["prompt_cache_ttl"] = active.PromptCacheTTL

	}
	return out
}

// webSetRunParams applies run parameter changes. Reasoning, agent and model
// travel the menu's own setters so validation stays in one place; the numeric
// runner tunables persist through the config store with bounds checking here,
// because a negative context limit must be refused before it is saved rather
// than discovered when the next run misbehaves.
func webSetRunParams(update map[string]any) error {
	intKeys := map[string]bool{
		"context_limit": true, "max_output_tokens": true,
		"max_tool_result_chars": true, "max_concurrent_tools": true,
	}
	stringKeys := map[string]bool{
		"prompt_cache_mode": true, "prompt_cache_ttl": true,
	}
	for key, raw := range update {
		switch {
		case key == "reasoning" || key == "agent" || key == "model":
			if _, ok := raw.(string); !ok {
				return fmt.Errorf("setting %q must be a string", key)
			}
		case intKeys[key]:
			number, ok := raw.(float64)
			if !ok || number < 0 || number != float64(int(number)) {
				return fmt.Errorf("setting %q must be a non-negative integer", key)
			}
		case stringKeys[key]:
			if _, ok := raw.(string); !ok {
				return fmt.Errorf("setting %q must be a string", key)
			}
		default:
			return fmt.Errorf("I do not know the setting %q. Refresh and try again.", key)
		}
	}

	for key, raw := range update {
		var err error
		switch key {
		case "reasoning":
			err = defaultState.setReasoning(raw.(string))
		case "agent":
			err = defaultState.setAgent(raw.(string))
		case "model":
			err = defaultState.setModel(raw.(string))
		}
		if err != nil {
			return err
		}
	}
	numeric := map[string]any{}
	for key := range intKeys {
		if raw, ok := update[key]; ok {
			numeric[key] = int(raw.(float64))
		}
	}
	stringsSet := map[string]string{}
	for key := range stringKeys {
		if raw, ok := update[key].(string); ok {
			stringsSet[key] = strings.TrimSpace(raw)
		}
	}
	if len(numeric) == 0 && len(stringsSet) == 0 {
		return nil
	}
	// Through Store.Update, genuinely under the store lock against the
	// stored document. This used to load, mutate and Save unlocked under
	// a comment claiming the lock discipline, racing menu writes in the
	// same process and persisting env overrides Load had applied.
	return config.NewStore().Update(func(cfg *config.Config) error {
		activeID := strings.TrimSpace(cfg.ActiveProvider)
		profile, hasProfile := cfg.ProviderProfiles[activeID]
		needsProfile := false
		for _, key := range []string{"context_limit", "max_output_tokens"} {
			if _, ok := numeric[key]; ok {
				needsProfile = true
			}
		}
		if len(stringsSet) > 0 {
			needsProfile = true
		}
		if needsProfile && !hasProfile {
			return fmt.Errorf("pick a provider first, then change these")
		}
		for key, raw := range numeric {
			switch key {
			case "context_limit":
				profile.ContextLimit = raw.(int)
			case "max_output_tokens":
				profile.MaxOutputTokens = raw.(int)
			case "max_tool_result_chars":
				cfg.MaxToolResultChars = raw.(int)
			case "max_concurrent_tools":
				if raw.(int) == 0 {
					return fmt.Errorf("max concurrent tools must be at least 1")
				}
				cfg.MaxConcurrentTools = raw.(int)
			}
		}
		for key, raw := range stringsSet {
			switch key {
			case "prompt_cache_mode":
				profile.PromptCacheMode = raw
			case "prompt_cache_ttl":
				profile.PromptCacheTTL = raw
			}
		}
		if hasProfile {
			cfg.ProviderProfiles[activeID] = profile
		}
		return nil
	})
}

func webSkills() ([]miniapp.SkillEntry, error) {
	skills, err := config.ListSkills()
	if err != nil {
		return nil, err
	}
	entries := make([]miniapp.SkillEntry, 0, len(skills))
	for _, sk := range skills {
		entries = append(entries, miniapp.SkillEntry{Name: sk.Name, Description: sk.Description})
	}
	return entries, nil
}

// boardTools is the Mini App tool board inventory: the tools the model
// is actually offered (hidden deferred mcp tools excluded), plus the
// telegram-registered tools the default registry does not carry.
// Building the board from DefaultRegistry().All() listed hidden tools
// the model never sees and refused toggles for schedule, send_media and
// tg_react as unknown, so the board disagreed with daemon state.
func boardTools() []miniapp.ToolEntry {
	registry := tool.DefaultRegistry()
	inventory := []miniapp.ToolEntry{}
	seen := map[string]bool{}
	add := func(t tool.Tool) {
		if seen[t.Name()] {
			return
		}
		seen[t.Name()] = true
		inventory = append(inventory, miniapp.ToolEntry{Name: t.Name(), Description: t.Description()})
	}
	for _, t := range registry.Offered() {
		add(t)
	}
	add(&tool.ScheduleTool{})
	add(&tool.SendMediaTool{})
	add(&tool.TgReactTool{})
	sort.Slice(inventory, func(i, j int) bool { return inventory[i].Name < inventory[j].Name })
	return inventory
}

func webTools() ([]string, []miniapp.ToolEntry, error) {
	inventory := boardTools()
	known := make(map[string]bool, len(inventory))
	for _, entry := range inventory {
		known[entry.Name] = true
	}
	defaultState.mu.RLock()
	allowed := make([]string, 0, len(defaultState.AlwaysAllow))
	ownerScope := defaultState.ownerPrivateScope()
	for key := range defaultState.AlwaysAllow {
		// The page toggles owner-private grants only; member and group
		// scopes are not listed and cannot be widened from here.
		scope, name := splitAlwaysAllowKey(key)
		if scope != "" && scope != ownerScope {
			continue
		}
		// A removed tool must not keep a toggle. The entry is dead state from
		// before the tool was deleted, and the menu cannot even untoggle it
		// because webSetToolAllowed refuses unknown names, so it would sit on
		// the page forever. Filtering here is what stops the next tool removal
		// from leaving the same four rows behind.
		// Only grants a call can actually match are listed: a bare-name
		// grant for one or mcp_use never matches their finer
		// PermissionKeys, and a never-ask tool has nothing to grant.
		if known[name] && tool.Grantable(name) {
			allowed = append(allowed, name)
		}
	}
	defaultState.mu.RUnlock()
	sort.Strings(allowed)
	return allowed, inventory, nil
}

func webSetToolAllowed(name string, allowed bool) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("tool name is empty")
	}
	known := false
	for _, entry := range boardTools() {
		if entry.Name == name {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("no tool named %q", name)
	}
	if allowed && !tool.Grantable(name) {
		// Recording this grant would report success and change nothing:
		// one and mcp_use bind remembered decisions to a finer
		// PermissionKey than the bare name, and never-ask tools have no
		// prompt to pre-approve. Clearing a stale grant stays allowed.
		return fmt.Errorf("%s cannot be allowed for good; I will ask each time", name)
	}
	// The running manager is seeded from state once, at startup (bot.go). A
	// toggle that only persisted would report success and change nothing until
	// the next restart, which is the difference between a permission and a
	// stored intention. The Telegram toggle updates both; this one has to as well.
	if err := defaultState.setAlwaysAllow(name, allowed); err != nil {
		return err
	}
	scope := defaultState.ownerPrivateScope()
	if allowed {
		permission.Default.AllowAlwaysScoped(scope, name)
	} else {
		permission.Default.ClearAlwaysScoped(scope, name)
	}
	return nil
}

// webSecretLengths lists user secrets with lengths, never values. The lengths
// are read here, server-side, one Get per name: the response carries numbers,
// so a leaked response body is not a leaked key.
func webSecretLengths() ([]miniapp.SecretEntry, error) {
	out := []miniapp.SecretEntry{}
	for _, name := range secret.ListUser() {
		length := "?"
		if value, err := secret.Get(name); err == nil {
			length = fmt.Sprintf("%d chars", len([]rune(value)))
		}
		out = append(out, miniapp.SecretEntry{Name: name, Length: length})
	}
	return out, nil
}

// webLiveDeps is what the dashboard's live-request runner config is built from.
type webLiveDeps struct {
	sessionID           string
	scope               config.RunScope
	cfg                 *config.Config
	providerConfig      config.LLMProvider
	modelConfig         llm.ProviderConfig
	projectRoot         string
	instructionProposer instruction.Proposer
	evaluationStore     *evaluation.Store
}

// webLiveRunnerConfig builds the RunnerConfig the compaction button previews
// from.
//

func webLiveRunnerConfig(d webLiveDeps) coordinator.RunnerConfig {
	// Shared builder, so the preview carries the same workspace, catalog and
	// tool-budget wiring the run path does: whatever the run sets, the
	// button's request hashes the same.
	rc := agent.BuildSessionRunner(agent.SessionRunnerDeps{
		SessionID:           d.sessionID,
		Scope:               d.scope,
		Cfg:                 d.cfg,
		Provider:            d.providerConfig,
		Model:               d.modelConfig,
		WorkDir:             d.projectRoot,
		InstructionRoot:     d.projectRoot,
		InstructionProposer: d.instructionProposer,
		EvaluationStore:     d.evaluationStore,
		// The key the request hashes must match the run's, and the run
		// resolves its provider per attempt: a stored-credential profile
		// (cline, codex, hermes) carries no static endpoint. Without this
		// the button hashed the static config and landed in a different
		// provider-side bucket than the conversation it is about to fold.
		ResolveModel: providerModelResolver(d.providerConfig, d.sessionID),
	})
	// Same summary mode and Dev Mode generation as the Telegram run
	// path, or the catalogue (and frozen-window match) diverges.
	rc.ToolSummaries = true
	rc.ToolWindowGeneration = defaultState.devModeGeneration()
	rc.UserTimezone = defaultState.timezoneForSession(d.sessionID)
	return rc
}

// sessionScope names the privacy scope of the session being compacted,
// explicitly, from its own stamp. The Mini App button serves whichever
// session was named, group sessions included, so it must never inherit
// an owner default: a group compaction summarising with the owner bond
// in its prompt, then stamping the harvest group, is the leak this
// closes. An unstamped legacy session resolves only from an
// unambiguous id shape, else shared-only.
func sessionScope(sess *sessionstore.Session) config.RunScope {
	if sess == nil {
		return config.ScopeNone
	}
	if scope := strings.TrimSpace(sess.Scope); scope != "" {
		return config.RunScope(scope)
	}
	switch sess.ID {
	case "cli", "web":
		return config.ScopeOwner
	}
	if chatID, err := strconv.ParseInt(sess.ID, 10, 64); err == nil && chatID != 0 {
		return config.ScopeForChat(chatID)
	}
	return config.ScopeNone
}

// webLiveRequest returns the request a run would send for this session, so the
// Mini App's compaction button compacts in-band by default rather than cold.
//
// It assembles the same parts the bridge hands the runner: the system prompt,
// the memory block and the same tool registry. Whatever
// drifts between the two is a place the button's prefix stops matching the
// runs', which costs cache hits but never correctness. If the session has no
// project any more the button cannot build one and reports it: a session whose
// workspace is gone has nothing live to summarise from, and there is no other
// summariser left.
func webLiveRequest(cfg *config.Config, store *sessionstore.Store, sess *sessionstore.Session) (func(context.Context, *sessionstore.Session) llm.StreamRequest, error) {
	projectRoot := defaultState.projectForSession(sess.ID)
	if projectRoot == "" {
		return nil, nil
	}
	providerID := cfg.EffectiveProviderID()
	providerConfig := activeProviderConfig(cfg, providerID)
	modelConfig := llm.FromProvider(providerConfig.URL, providerConfig.APIKey, providerConfig.Model)
	modelConfig.PromptCacheMode = providerConfig.PromptCacheMode
	modelConfig.PromptCacheTTL = providerConfig.PromptCacheTTL
	modelConfig.ServiceTier = providerConfig.ServiceTier
	modelConfig.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(providerConfig.Model, providerConfig.URL)
	evaluationStore, err := evaluation.New(cfg.EvaluationFile)
	if err != nil {
		return nil, err
	}
	// Rule scoping is opt-in and off by default. Without credentials the
	// deterministic pass alone runs, which scopes every rule that names a real
	// path - no model, no network. Adding credentials asks a model for the rest
	// and the filesystem still decides what survives.
	instructionProposer, _ := internal.ProposeScopes(modelConfig)

	registry := telegramRegistry(cfg, "", 0, runActor{userID: ownerID()})
	builder := coordinator.LiveRequestFor(webLiveRunnerConfig(webLiveDeps{
		sessionID:           sess.ID,
		scope:               sessionScope(sess),
		cfg:                 cfg,
		providerConfig:      providerConfig,
		modelConfig:         modelConfig,
		projectRoot:         projectRoot,
		instructionProposer: instructionProposer,
		evaluationStore:     evaluationStore,
	}), registry, store)
	return builder, nil
}

func webTriggerCompaction(sessionID string) (map[string]any, error) {
	if strings.TrimSpace(sessionID) == "" {
		sessionID = currentSessionID(defaultState.allowedUserID())
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	store, err := configuredStore()
	if err != nil {
		return nil, err
	}
	// Load answers an unknown id with an empty session, so "not found" has to be
	// asked about separately. Without this the button reports "nothing to
	// compact" for a session that never existed, which is a wrong answer rather
	// than an honest one.
	if !store.Exists(sessionID) {
		return nil, fmt.Errorf("I could not find that chat. Refresh and try again.")
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		logger.Warn("mini app open chat: " + err.Error())
		return nil, fmt.Errorf("I could not open that chat just now. Try again in a moment.")
	}
	tokens := 0
	for _, message := range sess.Messages {
		tokens += (len(message.Content) + len(message.ToolResult) + len(message.Reasoning)) / 4
	}
	compactor := newCompactor(cfg, cfg.EffectiveProviderID(), sessionID)
	// Harvested claims stamp the session's own scope, stated here
	// rather than left to a fallback: group in, group stamped.
	compactor.PrivacyScope = string(sessionScope(sess))
	// Same credential story as the idle fold: a stored-credential profile has
	// nothing in the static client for the gateway to accept, so resolve per
	// attempt like a run does.
	compactor.ResolveModel = providerModelResolver(activeProviderConfig(cfg, cfg.EffectiveProviderID()), sessionID)
	// In-band is the only way the button summarises: it uses the same request
	// a run would send. Without a project there is no request to build, so the
	// button says so instead of summarising from a thinner copy.
	if builder, err := webLiveRequest(cfg, store, sess); err != nil {
		return nil, err
	} else if builder != nil {
		compactor.LiveRequest = builder
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	compacted, err := compactor.Compact(ctx, sess)
	if err != nil {
		return nil, err
	}
	// Compact rewrites the transcript in memory. Persisting it is what makes the
	// button a compaction rather than a preview: without this write the summary
	// is discarded when the request ends and the next run re-reads the full
	// history the operator just paid to compact. The in-run path saves for the
	// same reason (runner.go), so this mirrors it rather than inventing a second
	// rule.
	if compacted {
		if err := store.Save(sess); err != nil {
			logger.Warn("mini app tidy chat save: " + err.Error())
			return nil, fmt.Errorf("I could not tidy that chat just now. Try again in a moment.")
		}
	}
	return map[string]any{
		"session":         sessionID,
		"compacted":       compacted,
		"tokens_estimate": tokens,
	}, nil
}

// webSetTimezone records the browser's zone for the owner chat. It is the
// only place the zone exists, since Telegram carries none, and the next
// message stamps it on the session.
func webSetTimezone(tz string) error {
	chatID := defaultState.allowedUserID()
	if chatID == 0 {
		return fmt.Errorf("no chat has been claimed yet")
	}
	if err := defaultState.setTimezone(chatID, tz); err != nil {
		return err
	}
	logger.Get().Info(fmt.Sprintf("timezone: browser reported %q for chat %d", tz, chatID))
	return nil
}

func webSchedules() ([]miniapp.ScheduleJob, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	store, err := scheduler.New(cfg.SchedulerFile)
	if err != nil {
		return nil, err
	}
	jobs, err := store.List()
	if err != nil {
		return nil, err
	}
	out := make([]miniapp.ScheduleJob, 0, len(jobs))
	for _, job := range jobs {
		entry := miniapp.ScheduleJob{
			ID:       job.ID,
			Cron:     job.Cron,
			Task:     job.Prompt,
			Session:  job.SessionID,
			LastStat: string(job.LastStatus),
		}
		if entry.Task == "" {
			entry.Task = job.Command
		}
		if !job.LastRunAt.IsZero() {
			entry.LastRun = job.LastRunAt.UTC().Format(time.RFC3339)
		}
		out = append(out, entry)
	}
	return out, nil
}

func webAddSchedule(job map[string]any) (string, error) {
	cron, _ := job["cron"].(string)
	task, _ := job["task"].(string)
	if strings.TrimSpace(cron) == "" {
		return "", fmt.Errorf("cron is required")
	}
	if strings.TrimSpace(task) == "" {
		return "", fmt.Errorf("task is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	store, err := scheduler.New(cfg.SchedulerFile)
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("job-%d", time.Now().UnixNano())
	entry := scheduler.Job{
		ID:          id,
		Cron:        strings.TrimSpace(cron),
		Prompt:      strings.TrimSpace(task),
		SessionID:   currentSessionID(defaultState.allowedUserID()),
		ChatID:      defaultState.allowedUserID(),
		CreatorID:   ownerID(),
		CreatorRole: "owner",
		Scope:       "owner",
	}
	if err := store.Add(entry); err != nil {
		return "", err
	}
	return id, nil
}

func webDeleteSchedule(id string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := scheduler.New(cfg.SchedulerFile)
	if err != nil {
		return err
	}
	removed, err := store.RemoveAuthorized(id, ownerID(), true)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("no job named %q", id)
	}
	return nil
}

// webStats rolls session runs into dashboard numbers. Everything here is a sum
// over what the store already records: token usage and cost per run, tool
// operations per session, failures, and per-endpoint cache behaviour. Nothing
// is estimated except where the store says its own numbers are untrusted, and
// those runs contribute tokens but never cost.
func webStats() (map[string]any, error) {
	store, err := configuredStore()
	if err != nil {
		return nil, err
	}
	// Stats enumerate every session, children included: the board splits
	// main from subagent on each summary's kind and totals tokens across
	// both. Picker lists use ListTopLevel instead.
	ids, err := store.List()
	if err != nil {
		return nil, err
	}
	sessions := []map[string]any{}
	endpoints := map[string]*endpointAggregate{}
	points := []map[string]any{}
	var deletedTally map[string]any
	totals := map[string]any{
		"runs": 0, "tool_calls": 0, "errors": 0,
		"sessions": 0, "subagent_sessions": 0,
		"input_tokens": 0, "output_tokens": 0,
		"cache_read_tokens": 0, "cache_write_tokens": 0,
		"spend_usd": 0.0, "has_estimate": false,
	}
	addInt := func(key string, n int) {
		totals[key] = totals[key].(int) + n
	}
	// The decode rate is summed from the sessions rather than from the
	// lifetime totals: only kept runs carry their streaming windows, so a
	// lifetime token count over a window's seconds would report a speed
	// nothing ran at.
	decode := throughput{}
	for _, id := range ids {
		sess, err := store.Load(id)
		if err != nil {
			continue
		}
		summary, runPoints := webSessionStats(sess, endpoints)
		points = append(points, runPoints...)
		sessions = append(sessions, summary)
		if sess.IsSubagent() {
			addInt("subagent_sessions", 1)
		} else {
			addInt("sessions", 1)
		}
		decode.Runs += summary["tps_runs"].(int)
		decode.Output += summary["tps_output"].(int)
		decode.Seconds += summary["tps_seconds"].(float64)
		addInt("runs", summary["runs"].(int))
		addInt("tool_calls", summary["tool_calls"].(int))
		addInt("errors", summary["errors"].(int))
		addInt("input_tokens", summary["input_tokens"].(int))
		addInt("output_tokens", summary["output_tokens"].(int))
		addInt("cache_read_tokens", summary["cache_read_tokens"].(int))
		addInt("cache_write_tokens", summary["cache_write_tokens"].(int))
		totals["spend_usd"] = totals["spend_usd"].(float64) + summary["spend_usd"].(float64)
		if summary["has_estimate"].(bool) {
			totals["has_estimate"] = true
		}
	}
	totals["tps"] = decode.Rate()
	totals["tps_output"] = decode.Output
	totals["tps_seconds"] = decode.Seconds
	totals["tps_runs"] = decode.Runs
	// Deleted sessions keep their stats on the books: the storage layer
	// folds a session's final totals into the deleted tally inside the
	// delete transaction, before its context is erased. Per-endpoint and
	// per-run chart points stay window-based on purpose.
	if ds, ok, err := sessionstore.DeletedStatsTally(); err == nil && ok {
		addInt("runs", int(ds.Runs))
		addInt("tool_calls", int(ds.ToolCalls))
		addInt("input_tokens", int(ds.InputTokens))
		addInt("output_tokens", int(ds.OutputTokens))
		addInt("cache_read_tokens", int(ds.CacheReadTokens))
		addInt("cache_write_tokens", int(ds.CacheWriteTokens))
		totals["spend_usd"] = totals["spend_usd"].(float64) + ds.SpendUSD
		totals["deleted_sessions"] = int(ds.Sessions)
		deletedTally = map[string]any{
			"sessions": ds.Sessions, "runs": ds.Runs, "tool_calls": ds.ToolCalls,
			"input_tokens": ds.InputTokens, "output_tokens": ds.OutputTokens,
			"cache_read_tokens": ds.CacheReadTokens, "cache_write_tokens": ds.CacheWriteTokens,
			"spend_usd": ds.SpendUSD, "models": ds.Models,
		}
	}
	endpointList := []map[string]any{}
	for host, agg := range endpoints {
		// The shared ratio, not cached/input: split-reporting endpoints count
		// fresh tokens alone in input, so the naive quotient exceeds 1 and the
		// dashboard prints 270% hit rates. The discriminator lives in the
		// function, which is pinned by its own tests.
		hitRate := (llm.UsageInfo{InputTokens: agg.input, CachedInputTokens: agg.cached}).CacheReadRatio()
		models := make([]string, 0, len(agg.models))
		for model := range agg.models {
			models = append(models, model)
		}
		sort.Strings(models)
		endpointList = append(endpointList, map[string]any{
			"endpoint":     host,
			"hit_rate":     hitRate,
			"read_tokens":  agg.cached,
			"write_tokens": agg.written,
			"spend_usd":    agg.spend,
			"runs":         agg.runs,
			"models":       models,
		})
	}
	sort.Slice(endpointList, func(i, j int) bool {
		return endpointList[i]["spend_usd"].(float64) > endpointList[j]["spend_usd"].(float64)
	})
	// Newest activity first, so the dashboard opens on the live session rather
	// than whatever the filesystem listed first. Sessions without runs carry
	// no timestamp and sink to the bottom, which is where dead sessions belong.
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i]["updated_at"].(string) > sessions[j]["updated_at"].(string)
	})
	// Per-run points for the token chart, newest last. The chart buckets them
	// client-side by timeframe, so the backend reports instants and never
	// invents a bucket shape the data does not have.
	sort.Slice(points, func(i, j int) bool {
		return points[i]["t"].(string) < points[j]["t"].(string)
	})
	return map[string]any{
		"sessions":  sessions,
		"endpoints": endpointList,
		"totals":    totals,
		"points":    points,
		"deleted":   deletedTally,
	}, nil
}

type endpointAggregate struct {
	input   int
	cached  int
	written int
	spend   float64
	runs    int
	models  map[string]bool
}

func webSessionStats(sess *sessionstore.Session, endpoints map[string]*endpointAggregate) (map[string]any, []map[string]any) {
	summary := map[string]any{
		"id": sess.ID, "title": sess.Title, "display_title": sess.DisplayTitle(),
		"runs": 0, "tool_calls": len(sess.Operations), "errors": 0,
		"input_tokens": 0, "output_tokens": 0,
		"cache_read_tokens": 0, "cache_write_tokens": 0,
		"spend_usd": 0.0, "has_estimate": false, "updated_at": "",
		// The activity board splits main chats from subagent sessions on
		// this field and totals tokens per priced model from the runs.
		"kind":      strings.TrimSpace(sess.Kind),
		"parent_id": strings.TrimSpace(sess.ParentID),
		"models":    map[string]int{},
	}
	// The lifetime block carries what pruneRunHistory folded off the tail,
	// so the summary shows everything the session ever did, not just the
	// kept window. Errors stay window-only: they describe current health.
	if lt := sess.Lifetime; lt != nil {
		summary["runs"] = int(lt.Runs)
		summary["tool_calls"] = len(sess.Operations) + int(lt.ToolCalls)
		summary["input_tokens"] = int(lt.InputTokens)
		summary["output_tokens"] = int(lt.OutputTokens)
		summary["cache_read_tokens"] = int(lt.CacheReadTokens)
		summary["cache_write_tokens"] = int(lt.CacheWriteTokens)
		summary["spend_usd"] = lt.SpendUSD
		models := summary["models"].(map[string]int)
		for model, n := range lt.Models {
			models[model] += int(n)
		}
	}
	add := func(key string, n int) {
		summary[key] = summary[key].(int) + n
	}
	runPoints := []map[string]any{}
	for _, run := range sess.Runs {
		summary["runs"] = summary["runs"].(int) + 1
		if run.Status == sessionstore.RunFailed || strings.TrimSpace(run.Error) != "" {
			summary["errors"] = summary["errors"].(int) + 1
		}
		add("input_tokens", run.Usage.InputTokens)
		add("output_tokens", run.Usage.OutputTokens)
		add("cache_read_tokens", run.Usage.CachedInputTokens)
		add("cache_write_tokens", run.Usage.CacheWriteTokens)
		if model := strings.TrimSpace(run.PricingModel); model != "" {
			// Total tokens in the same unit the agent split uses, so the
			// board's top models and its split read against one scale.
			summary["models"].(map[string]int)[model] += run.Usage.InputTokens +
				run.Usage.OutputTokens + run.Usage.CachedInputTokens +
				run.Usage.CacheWriteTokens
		}
		if run.Cost.Known {
			summary["spend_usd"] = summary["spend_usd"].(float64) + run.Cost.TotalUSD
		} else {
			summary["has_estimate"] = true
		}
		stamp := run.UpdatedAt
		if stamp.IsZero() {
			stamp = run.CreatedAt
		}
		if !stamp.IsZero() {
			runPoints = append(runPoints, map[string]any{
				"t":     stamp.UTC().Format(time.RFC3339),
				"in":    run.Usage.InputTokens,
				"out":   run.Usage.OutputTokens,
				"read":  run.Usage.CachedInputTokens,
				"write": run.Usage.CacheWriteTokens,
				"cost":  run.Cost.TotalUSD,
				"known": run.Cost.Known,
				"req":   run.Requests,
			})
		}
		host := strings.TrimSpace(run.ProviderHost)
		if host == "" {
			continue
		}
		agg := endpoints[host]
		if agg == nil {
			agg = &endpointAggregate{models: map[string]bool{}}
			endpoints[host] = agg
		}
		// The hit-rate aggregate counts trusted runs only, for the same reason
		// the cache report does: a cumulative-total endpoint's figures outgrow
		// the conversation and turn the dashboard's 203.1% into a plausible
		// 100%. The run still counts toward agg.runs so the endpoint is not
		// quietly erased; its tokens simply say nothing about cache behaviour.
		if run.UsageTrust.Trusted {
			agg.input += run.Usage.InputTokens
			agg.cached += run.Usage.CachedInputTokens
		}
		agg.written += run.Usage.CacheWriteTokens
		agg.runs++
		if run.Cost.Known {
			agg.spend += run.Cost.TotalUSD
		}
		if strings.TrimSpace(run.PricingModel) != "" {
			agg.models[run.PricingModel] = true
		}
		if stamp := run.UpdatedAt; !stamp.IsZero() {
			summary["updated_at"] = stamp.UTC().Format(time.RFC3339)
		}
	}
	// Current context fill is the newest provider-reported request size,
	// the same figure compaction compares against the window. Zero means
	// no assistant turn has reported usage yet; the page says so instead
	// of inventing a percentage.
	contextUsed := 0
	for i := len(sess.Messages) - 1; i >= 0; i-- {
		if sess.Messages[i].Role != llm.RoleAssistant {
			continue
		}
		if n := sess.Messages[i].Usage.ContextTokens(); n > 0 {
			contextUsed = n
			break
		}
	}
	summary["context_used_tokens"] = contextUsed
	tp := measureThroughput(sess.Runs)
	summary["tps"] = tp.Rate()
	summary["tps_output"] = tp.Output
	summary["tps_seconds"] = tp.Seconds
	summary["tps_runs"] = tp.Runs
	return summary, runPoints
}

// webActivity feeds the dashboard's activity board from the mounted
// project's own git history, never a remote username. One git invocation
// per request reads the commit log over a one-year window: per-day
// commit counts and churn from --numstat, plus the recent commits the day
// filter lists. The root is this surface's own project mount, falling back
// to the workspace root, so the board describes the project the dashboard
// is running against. A directory without git history is a quiet state the
// page renders as an empty grid, not a fault bar; anything else surfaces as
// the error it is.
func webActivity() (map[string]any, error) {
	root := configuredWorkspaceRoot()
	defaultState.mu.RLock()
	if current := strings.TrimSpace(defaultState.SessionProjects[miniapp.WebSessionID]); current != "" {
		root = current
	}
	defaultState.mu.RUnlock()
	out := map[string]any{
		"root":   root,
		"git":    false,
		"days":   []map[string]any{},
		"recent": []map[string]any{},
		"total":  map[string]any{"commits": 0, "added": 0, "removed": 0},
	}
	repos := activityGitRoots(root)
	if len(repos) == 0 {
		return out, nil
	}
	var logs strings.Builder
	read := 0
	for _, repo := range repos {
		cmd := exec.Command("git", "-C", repo, "log",
			"--since=52 weeks ago", "--date=short", "--no-renames",
			"--pretty=format:%x1e%H%x1f%ad%x1f%aI%x1f%s", "--numstat")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			msg := stderr.String()
			if strings.Contains(msg, "not a git repository") ||
				strings.Contains(msg, "does not have any commits yet") {
				continue
			}
			logger.Warn("mini app git log " + repo + ": " + strings.TrimSpace(msg))
			return nil, fmt.Errorf("I could not read the recent commits in %s just now. Try again in a moment.", repo)
		}
		// Records are separated by \x1e, so concatenating logs from several
		// repositories is safe: parseGitActivity folds them into one board.
		logs.WriteString(stdout.String())
		read++
	}
	if read == 0 {
		return out, nil
	}
	dayList, recent, commits, added, removed := parseGitActivity(logs.String())
	out["git"] = true
	out["repos"] = read
	out["days"] = dayList
	out["recent"] = recent
	out["total"] = map[string]any{"commits": commits, "added": added, "removed": removed}
	return out, nil
}

// activityGitRoots lists the repositories the activity board may read: the
// root itself when it is a repository, otherwise every repository directly
// under it. The workspace root is normally a plain directory holding several
// project checkouts, so reading only the root showed no history at all.
func activityGitRoots(root string) []string {
	if isGitRepo(root) {
		return []string{root}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var repos []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if isGitRepo(path) {
			repos = append(repos, path)
		}
	}
	sort.Strings(repos)
	return repos
}

// isGitRepo accepts a .git directory or a .git file, so worktrees count too.
func isGitRepo(path string) bool {
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// parseGitActivity folds one git log's records (separated by \x1e, each
// headed %H\x1f%ad\x1f%aI\x1f%s and followed by --numstat lines) into the
// per-day and window totals the activity board renders. A malformed record
// is skipped, never guessed into a day.
func parseGitActivity(log string) ([]map[string]any, []map[string]any, int, int, int) {
	type dayCount struct{ commits, added, removed int }
	days := map[string]*dayCount{}
	recent := []map[string]any{}
	commits, added, removed := 0, 0, 0
	for _, record := range strings.Split(log, "\x1e") {
		record = strings.TrimPrefix(record, "\n")
		if strings.TrimSpace(record) == "" {
			continue
		}
		lines := strings.Split(record, "\n")
		head := strings.SplitN(lines[0], "\x1f", 4)
		if len(head) != 4 {
			continue
		}
		day, subject := head[1], head[3]
		files, cAdded, cRemoved := 0, 0, 0
		for _, line := range lines[1:] {
			parts := strings.Split(line, "\t")
			if len(parts) < 3 {
				continue
			}
			files++
			if n, err := strconv.Atoi(parts[0]); err == nil {
				cAdded += n
			}
			if n, err := strconv.Atoi(parts[1]); err == nil {
				cRemoved += n
			}
		}
		d := days[day]
		if d == nil {
			d = &dayCount{}
			days[day] = d
		}
		d.commits++
		d.added += cAdded
		d.removed += cRemoved
		commits++
		added += cAdded
		removed += cRemoved
		if len(recent) < 400 {
			recent = append(recent, map[string]any{
				"hash": head[0][:min(8, len(head[0]))], "date": day,
				"subject": subject, "added": cAdded, "removed": cRemoved,
				"files": files, "at": head[2],
			})
		}
	}
	dayList := []map[string]any{}
	for day, d := range days {
		dayList = append(dayList, map[string]any{
			"date": day, "commits": d.commits, "added": d.added, "removed": d.removed,
		})
	}
	sort.Slice(dayList, func(i, j int) bool {
		return dayList[i]["date"].(string) < dayList[j]["date"].(string)
	})
	return dayList, recent, commits, added, removed
}

// webSnapshots lists recent file snapshots, newest first. They are
// file-level captures, so the dashboard shows them as recent activity rather
// than per-session history.
func webSnapshots() ([]miniapp.SnapshotEntry, error) {
	dir := paths.SessionDir()
	store, err := snapshot.New(paths.SnapshotDir(dir))
	if err != nil {
		return nil, err
	}
	entries, err := store.Entries()
	if err != nil {
		return nil, err
	}
	out := make([]miniapp.SnapshotEntry, 0, len(entries))
	for i, entry := range entries {
		if i >= 20 {
			break
		}
		label := entry.Path
		if label == "" {
			label = entry.Hash
		}
		out = append(out, miniapp.SnapshotEntry{
			ID:    entry.Hash,
			Label: label,
			Time:  entry.Timestamp.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

// webRevertSnapshot restores the newest capture for one file, the page's
// equivalent of the chat's /revert: a relative path resolves against the
// project mounted on this surface, and an absolute one (the form the
// snapshot list shows) is used as is.
func webRevertSnapshot(path string) (miniapp.SnapshotEntry, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return miniapp.SnapshotEntry{}, fmt.Errorf("no path named")
	}
	if !filepath.IsAbs(path) {
		for _, part := range strings.Split(strings.ReplaceAll(path, "\\", "/"), "/") {
			if part == ".." {
				return miniapp.SnapshotEntry{}, fmt.Errorf("path escapes the project root")
			}
		}
		path = filepath.Join(webProjectRoot(), path)
	}
	cfg, err := config.Load()
	if err != nil {
		return miniapp.SnapshotEntry{}, err
	}
	store, err := snapshot.New(paths.SnapshotDir(cfg.SessionFile))
	if err != nil {
		return miniapp.SnapshotEntry{}, err
	}
	// RevertLatest writes only the content captured for that exact path, so
	// the path input selects a snapshot; it cannot write arbitrary content.
	entry, err := store.RevertLatest(path)
	if err != nil {
		return miniapp.SnapshotEntry{}, err
	}
	return miniapp.SnapshotEntry{
		ID:    entry.Hash,
		Label: entry.Path,
		Time:  entry.Timestamp.UTC().Format(time.RFC3339),
	}, nil
}

// webProjectRoot is the project mounted on the Mini App surface, falling
// back to the workspace root when none is selected.
func webProjectRoot() string {
	defaultState.mu.RLock()
	root := defaultState.SessionProjects[miniapp.WebSessionID]
	defaultState.mu.RUnlock()
	if root == "" {
		return configuredWorkspaceRoot()
	}
	return root
}

// webWorktrees lists the mounted project's git worktrees, the page's
// equivalent of the chat's worktree menu. git runs with -C so the answer is
// about the mounted root, not the daemon's cwd; a root that is not a
// repository answers Git false instead of an error, and a root that is
// itself a worktree (a .git file) is read like any other checkout.
func webWorktrees() (miniapp.WorktreeList, error) {
	root := webProjectRoot()
	out := miniapp.WorktreeList{Git: false, Root: root, Worktrees: []miniapp.WorktreeEntry{}}
	if !isGitRepo(root) {
		return out, nil
	}
	cmd := exec.Command("git", "-C", root, "worktree", "list", "--porcelain")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		logger.Warn("mini app git worktrees " + root + ": " + strings.TrimSpace(stderr.String()))
		return out, fmt.Errorf("I could not list the Git work folders in %s just now. Try again in a moment.", root)
	}
	out.Git = true
	out.Worktrees = parseGitWorktrees(stdout.String())
	return out, nil
}

// parseGitWorktrees folds `git worktree list --porcelain` records: each
// record starts with "worktree <path>" and carries "HEAD <sha>", optionally
// "branch <ref>", and bare/detached/prunable/locked flags. Unknown keys are
// skipped, never guessed into a field; a record without a path is dropped.
func parseGitWorktrees(out string) []miniapp.WorktreeEntry {
	entries := []miniapp.WorktreeEntry{}
	for _, record := range strings.Split(strings.TrimSpace(out), "\n\n") {
		var entry miniapp.WorktreeEntry
		for _, line := range strings.Split(record, "\n") {
			key, value, _ := strings.Cut(line, " ")
			switch key {
			case "worktree":
				entry.Path = value
			case "HEAD":
				entry.Head = value
			case "branch":
				entry.Branch = strings.TrimPrefix(value, "refs/heads/")
			case "detached":
				entry.Detached = true
			case "bare":
				entry.Bare = true
			case "prunable":
				entry.Prunable = true
			case "locked":
				entry.Locked = true
			}
		}
		if entry.Path != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func webTodos(sessionID string) ([]miniapp.TodoEntry, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("a session id is required")
	}
	// The plan is the session's own: goals are scoped per session, so the
	// dashboard shows the plan of the session it is opened against, the one
	// that session's runs continue from.
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	store, err := todo.New(cfg.SessionFile)
	if err != nil {
		return nil, err
	}
	todos, err := store.Load(goal.SessionKey(sessionID))
	if err != nil {
		return nil, err
	}
	out := make([]miniapp.TodoEntry, 0, len(todos))
	for i, item := range todos {
		out = append(out, miniapp.TodoEntry{
			ID:   fmt.Sprintf("td-%d", i+1),
			Text: item.Content,
			Done: item.Status == goal.TodoCompleted,
		})
	}
	return out, nil
}

func webGoal(sessionID string) (*miniapp.GoalEntry, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("a session id is required")
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	store, err := goal.New(cfg.SessionFile)
	if err != nil {
		return nil, err
	}
	current, exists, err := store.Load(goal.SessionKey(sessionID))
	if err != nil || !exists {
		return nil, err
	}
	current.MigratePlan()
	if strings.TrimSpace(current.Objective) == "" && strings.TrimSpace(current.Plan) == "" {
		return nil, nil
	}
	status := string(current.Status)
	if status == "" {
		status = "active"
	}
	return &miniapp.GoalEntry{Objective: current.Objective, Plan: current.Plan, Status: status, Reason: current.Reason}, nil
}

func webRenameSession(id, title string) error {
	store, err := configuredStore()
	if err != nil {
		return err
	}
	return store.Update(id, func(sess *sessionstore.Session) error {
		sess.Title = title
		sess.TitleSource = "dashboard"
		return nil
	})
}

func webDeleteSession(id string) error {
	return deleteSession(id)
}

// webFileEditLimit caps both directions of the dashboard editor. A file past
// 1 MiB does not read well on a phone screen anyway, and the cap keeps a
// write through the tunnel from becoming a storage exhaust.
const webFileEditLimit = 1 << 20

// webFileRoot resolves a browser path onto one of the two browsable roots and
// returns the root directory plus the relative remainder. The listing, the
// read and the write all share it, so the confinement has one copy: anything
// the browser cannot list, the editor can neither open nor save.
func webFileRoot(rel string) (base, rest string, err error) {
	slash := strings.ReplaceAll(rel, "\\", "/")
	// Dot-dot is refused as input even though Clean below would collapse it:
	// a browser path containing ".." is never legitimate, and refusing it
	// says so instead of silently aliasing it onto a root.
	for _, part := range strings.Split(slash, "/") {
		if part == ".." {
			return "", "", fmt.Errorf("path escapes the file roots")
		}
	}
	clean := filepath.Clean("/" + slash)
	// No ".." check here on purpose: clean is rooted, so it can never hold a
	// leading "..", and any check for one would be dead code pretending to be
	// load-bearing. The confinement is the switch below, which routes only the
	// collapsed files/ and workspace/ prefixes onto their roots and refuses
	// everything else, so no collapsed path can name anything outside them.
	rest = strings.TrimPrefix(clean, "/")
	switch {
	case rest == "" || rest == "files" || strings.HasPrefix(rest, "files/"):
		base = paths.FilesDir()
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, "files"), "/")
	case rest == "workspace" || strings.HasPrefix(rest, "workspace/"):
		base = configuredWorkspaceRoot()
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, "workspace"), "/")
	default:
		return "", "", fmt.Errorf("only files/ and workspace/ are browsable")
	}
	// Dotfiles are hidden from the listing, and hidden must mean
	// unreachable, not merely unlisted: a direct path to .env or .git
	// is exactly how a session holder would read what the listing
	// declined to show. Any dot component in the remainder refuses
	// the whole path, for list, read, write and delete alike, since
	// they all share this root resolution.
	for _, part := range strings.Split(rest, "/") {
		if strings.HasPrefix(part, ".") && part != "." {
			return "", "", fmt.Errorf("hidden files are not browsable")
		}
	}
	return base, rest, nil
}

// webResolveWithin resolves target's real path and refuses it unless it lies
// under base's real path. String comparison of the unresolved path is not
// confinement: a symlink inside a root can name anything outside it, and
// os.Stat/os.ReadFile would follow it. Missing path components are allowed -
// the deepest existing ancestor is resolved and the missing suffix appended
// unchanged - so a write can still create subdirectories without following a
// symlink out of the roots.
func webResolveWithin(base, target string) (string, error) {
	root, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	existing := target
	var suffix []string
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("no such path")
		}
		suffix = append([]string{filepath.Base(existing)}, suffix...)
		existing = parent
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes the file roots")
	}
	// The same dotfile rule on the resolved path: a symlink with an
	// innocent name pointing at .env inside the root must not become
	// the direct path the root check just refused.
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") && part != "." {
			return "", fmt.Errorf("hidden files are not browsable")
		}
	}
	for _, part := range suffix {
		real = filepath.Join(real, part)
	}
	return real, nil
}

// webFiles lists one directory for the file browser. Only the uploads dir and
// the workspace root are reachable: anything else, including ".." escapes and
// absolute paths, is refused. The browser shows user files, not a shell.
func webFiles(rel string) ([]miniapp.FileEntry, error) {
	base, rest, err := webFileRoot(rel)
	if err != nil {
		return nil, err
	}
	target := filepath.Join(base, filepath.FromSlash(rest))
	target, err = webResolveWithin(base, target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no such directory")
		}
		return nil, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return nil, fmt.Errorf("no such directory")
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a directory")
	}
	dir, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	entries := make([]miniapp.FileEntry, 0, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			continue
		}
		entryPath, err := webResolveWithin(base, filepath.Join(target, name))
		if err != nil {
			continue
		}
		stat, err := os.Stat(entryPath)
		if err != nil {
			continue
		}
		entries = append(entries, miniapp.FileEntry{
			Name:  name,
			Size:  stat.Size(),
			IsDir: stat.IsDir(),
		})
		if len(entries) >= 500 {
			break
		}
	}
	return entries, nil
}

// webReadFile returns one file's text for the dashboard editor. The same two
// roots as the listing apply: files/ and workspace/ and nothing else, with
// directories, oversized files and binaries refused with the reason.
func webReadFile(rel string) (string, error) {
	base, rest, err := webFileRoot(rel)
	if err != nil {
		return "", err
	}
	if rest == "" {
		return "", fmt.Errorf("not a file")
	}
	target := filepath.Join(base, filepath.FromSlash(rest))
	target, err = webResolveWithin(base, target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("no such file")
		}
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("no such file")
	}
	if info.IsDir() {
		return "", fmt.Errorf("not a file")
	}
	if info.Size() > webFileEditLimit {
		return "", fmt.Errorf("file is too large to open: %d bytes, limit %d", info.Size(), webFileEditLimit)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return "", err
	}
	if !looksLikeText(data) {
		return "", fmt.Errorf("binary file: the editor opens text only")
	}
	return string(data), nil
}

// webWriteFile stores one file's text. The write is the dashboard's only
// route into the workspace, so it keeps the listing's confinement, refuses to
// write through a symlink (a link inside a root can name anything outside
// it), and lands content through a temp file and rename, so a reader never
// sees a half-written file. New files land at 0644; existing files keep
// their mode.
// webDeleteFile removes one file under the same roots the editor reads and
// writes. The parent directory is resolved inside the root first, so a
// symlinked directory cannot walk the delete outside it; the last component is
// removed with os.Remove, which for a symlink removes the link itself, never
// its target. Directories are refused: this surface cleans up files, and a
// recursive delete is a far larger blast radius than a mistap deserves.
func webDeleteFile(rel string) error {
	base, rest, err := webFileRoot(rel)
	if err != nil {
		return err
	}
	if rest == "" {
		return fmt.Errorf("a file needs a name")
	}
	target := filepath.Join(base, filepath.FromSlash(rest))
	parent, err := webResolveWithin(base, filepath.Dir(target))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no such file")
		}
		return err
	}
	full := filepath.Join(parent, filepath.Base(target))
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no such file")
		}
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("not a file")
	}
	return os.Remove(full)
}

func webWriteFile(rel, content string) error {
	if len(content) > webFileEditLimit {
		return fmt.Errorf("content too large: %d bytes, limit %d", len(content), webFileEditLimit)
	}
	base, rest, err := webFileRoot(rel)
	if err != nil {
		return err
	}
	if rest == "" {
		return fmt.Errorf("a file needs a name")
	}
	target := filepath.Join(base, filepath.FromSlash(rest))
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through a symlink")
		}
		if info.IsDir() {
			return fmt.Errorf("not a file")
		}
	}
	target, err = webResolveWithin(base, target)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp := target + ".ceraa-edit"
	if err := os.WriteFile(tmp, []byte(content), mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// looksLikeText reports whether a file can open in the editor: any NUL byte
// in the leading sample marks it binary, and an empty file is text.
func looksLikeText(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return !bytes.Contains(data[:n], []byte{0})
}

// webStatus reports what the dashboard header shows. The active chat runs come
// from the bot's own registry; the tunnel address from the surface, which may
// not have one yet. Update state is the startup check's last answer, not a
// fresh probe: a status poll must never make a network call.
func webStatus(tunnelAddr func() string) func() (map[string]any, error) {
	return func() (map[string]any, error) {
		// Active run titles resolve through the session store, because a raw
		// session id is an implementation detail the dashboard must not show.
		// DisplayTitle redacts secrets, so it is safe to render.
		var store *sessionstore.Store
		runs := []map[string]any{}
		activeRuns.Range(func(key, value any) bool {
			chat, _ := key.(int64)
			run, _ := value.(*activeRun)
			if run == nil {
				return true
			}
			entry := map[string]any{
				"chat":  chat,
				"title": "Untitled session",
			}
			if store == nil {
				store, _ = configuredStore()
			}
			if store != nil {
				if sess, err := store.Load(run.sessionID); err == nil {
					entry["title"] = sess.DisplayTitle()
				}
			}
			runs = append(runs, entry)
			return true
		})
		queued := sessionRuns.queued()
		update, updateChecked := lastUpdateResult()
		return map[string]any{
			"running":          true,
			"version":          build.Version,
			"update_check":     updateCheckActive(),
			"dev_mode":         defaultState.devModeEnabled(),
			"update_check_pin": envs.Raw("CERAA_DISABLE_UPDATE_CHECK") != "",
			"update_available": updateChecked && update.Available,
			"update_latest":    update.Latest,
			"tunnel":           tunnelAddr(),
			"active_runs":      runs,
			"queued_prompts":   queued,
			"workspace":        configuredWorkspaceRoot(),
			"files":            paths.FilesDir(),
			"session":          miniapp.WebSessionID,
		}, nil
	}
}

func webSetTodo(sessionID, content, status string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := todo.New(cfg.SessionFile)
	if err != nil {
		return err
	}
	// Same plan as the reads above: a status change from the Mini App lands on
	// the record the opened session's runs continue from.
	return store.Update(goal.SessionKey(sessionID), content, goal.NormalizeTodoStatus(goal.TodoStatus(status)))
}

// webProjects lists the workspace's project directories with the current one,
// mirroring the project menu: subdirectories of the workspace root, never
// anything outside it, because a project outside the root is outside the
// session's reach.
func webProjects() (map[string]any, error) {
	root := configuredWorkspaceRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	entries := []string{}
	for _, name := range names {
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil || !info.IsDir() {
			continue
		}
		entries = append(entries, name)
		if len(entries) >= 50 {
			break
		}
	}
	sort.Strings(entries)
	// The current root is the one mounted for this surface, which is what
	// webSetProject writes. Reading the Telegram chat's selection instead made
	// the marker name a root the dashboard had not chosen.
	defaultState.mu.RLock()
	current := defaultState.SessionProjects[miniapp.WebSessionID]
	defaultState.mu.RUnlock()
	return map[string]any{
		"workspace": root,
		"current":   current,
		"entries":   entries,
	}, nil
}

// webSetProject mounts a project root for this surface's own session.
//
// It used to write under the authorised user's chat id, which set the Telegram
// chat's project rather than the dashboard's, and then read it back under the
// same key. That made the picker select a project the web session never used and
// the CURRENT marker name a root the surface was not running in. Keying both
// sides on the web session makes the control mean what the page says it does,
// and leaves the Telegram chat's own project selection alone.
func webSetProject(root string) error {
	abs, err := validateWorkspaceProject(root)
	if err != nil {
		return err
	}
	defaultState.mu.Lock()
	defaultState.SessionProjects[miniapp.WebSessionID] = abs
	defaultState.mu.Unlock()
	return defaultState.save()
}

// webSuggest predicts the next few lines at the dashboard editor's caret. It
// runs one streaming call against the active provider: the same provider and
// key the runs use, loaded fresh per request so a provider switched
// mid-session is the one the next suggestion rides. The prompt stays small
// on purpose: a line-aligned tail before the caret and a short head after
// it, a tight output cap, no reasoning, because a completion that thinks is
// a completion nobody waits for. A provider with no endpoint or key refuses
// instead of guessing, and a provider error surfaces as the page's cleared
// strip rather than an error card, which is what a best-effort affordance
// owes its user.
func webSuggest(path, before, after string) (string, error) {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("mini app suggestions settings: " + err.Error())
		return "", fmt.Errorf("I could not load my settings just now. Try again in a moment.")
	}
	provider := activeProviderConfig(cfg, cfg.EffectiveProviderID())
	if provider.URL == "" || provider.APIKey == "" {
		return "", errors.New("no provider is picked yet, so suggestions are off. Pick one under Provider.")
	}
	// The caret context is a line-aligned tail of the buffer and a short
	// head after the caret, so the model reads whole lines on either side.
	tail := before
	if len(tail) > 6000 {
		tail = tail[len(tail)-6000:]
		if nl := strings.IndexByte(tail, '\n'); nl >= 0 {
			tail = tail[nl+1:]
		}
	}
	head := after
	if len(head) > 600 {
		if nl := strings.LastIndexByte(head[:600], '\n'); nl >= 0 {
			head = head[:nl]
		} else {
			head = head[:600]
		}
	}
	reason := llm.ReasonLevel(provider.Reasoning)
	if reason == "" {
		reason = llm.ReasonOff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := llm.StreamRequest{
		Messages: []llm.Item{
			{Kind: "text", Role: llm.RoleSystem, Text: "You are a code completion engine. Predict the code that comes next at the caret in the named file. Reply with ONLY the code to insert, no explanations, no markdown fences."},
			{Kind: "text", Role: llm.RoleUser, Text: "File: " + path + "\n\nBefore the caret:\n" + tail + "\n\nAfter the caret:\n" + head + "\n\nReply with only the code to insert at the caret."},
		},
		Reason:    reason,
		MaxTokens: 160,
	}
	var out []byte
	client := llm.New(llm.FromProvider(provider.URL, provider.APIKey, provider.Model))
	if err := client.Stream(ctx, req, func(delta llm.ProviderResponse) {
		if len(out) < 1200 {
			out = append(out, delta.Content...)
		}
	}); err != nil {
		return "", err
	}
	suggestion := strings.TrimRight(string(out), "\n")
	// A model that answers in a code fence despite the instruction still
	// gets used: strip the fence rather than showing the markup as code.
	if strings.HasPrefix(suggestion, "```") {
		suggestion = strings.TrimPrefix(suggestion, "```")
		suggestion = strings.TrimPrefix(suggestion, "\n")
		if end := strings.Index(suggestion, "```"); end >= 0 {
			suggestion = suggestion[:end]
		}
		suggestion = strings.TrimRight(suggestion, "\n")
	}
	return suggestion, nil
}

// webGroups converts bridge group state to the dashboard shape.
func webGroups() ([]miniapp.GroupEntry, error) {
	entries := groupEntries()
	out := make([]miniapp.GroupEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, miniapp.GroupEntry{
			ChatID: e.ChatID, Title: e.Title, Enabled: e.Enabled,
			Approved: e.Approved, Present: e.Present, AnswerAll: e.AnswerAll,
			DailyCap: e.DailyCap, CapIsDefault: e.CapIsDefault,
			UsedToday: e.UsedToday, Sessions: e.Sessions, Topics: e.Topics,
		})
	}
	return out, nil
}

func webSetGroup(update miniapp.GroupUpdate) error {
	return applyGroupUpdate(GroupUpdate{
		ChatID: update.ChatID, Enabled: update.Enabled,
		AnswerAll: update.AnswerAll, DailyCap: update.DailyCap,
	})
}
