package menus

import (
	"ceraa/harness/llm"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
	"ceraa/harness/todo"
	"ceraa/harness/tool"
	"ceraa/internal/buddyauth"
	"ceraa/internal/claudeauth"
	"ceraa/internal/clineauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/config"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/geminiauth"
	"ceraa/internal/hermesauth"
	"ceraa/internal/logger"
	"ceraa/internal/minimaxauth"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
	"ceraa/internal/whatsapp"
	"ceraa/internal/xaiauth"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// All is every menu the hub can offer, in the order it walks them.
//
// "eval", "command_catalog" and "mcp_catalog" were removed rather than hidden.
// None was wanted: the evaluation screen was a dashboard nobody opened, the
// command catalog restated /help with buttons, and the MCP catalog had no servers
// to list and so only ever rendered its own empty state. Each is gone from All,
// from both resolvers, from the advertised command list, and from every dispatch
// site, so a stale keyboard carrying one of these names resolves through the
// default to a bare Close rather than opening something that no longer exists.
var All = []string{
	"status", "session", "provider", "model", "agent", "thinking", "project", "tools", "todos",
	"context", "compaction_level", "file_browser", "settings", "permission",
	"snapshots", "message_history", "worktree",
	"skill", "schedule", "secrets", "whatsapp",
	"codex", "hermes", "xai", "minimax", "cline", "opencode", "deepseek", "claude", "gemini", "workbuddy",
}

// runtimeState is the bot's own state, read from bridge-state.json.
//
// It holds no provider or model. Those live in config.json and come from
// config.LoadSelection, so a menu cannot describe a provider the run path is not
// using. Only the chat-keyed state the menus need — currently the project map —
// is read here.
type runtimeState struct {
	Projects map[string]string `json:"projects,omitempty"`
}

// runtimeStatePath is the file the hub reads its labels from.
//
// Indirected from the data dir so a test can point it at a temporary file without
// setting CERAA_HOME, which paths.DataDir caches and would then leak between tests.
var runtimeStatePath = ""

func runtimeStateFile() string {
	if runtimeStatePath != "" {
		return runtimeStatePath
	}
	return filepath.Join(paths.DataDir(), "bridge-state.json")
}

func runtimeValues() runtimeState {
	data, _ := os.ReadFile(runtimeStateFile())
	var state runtimeState
	_ = json.Unmarshal(data, &state)
	return state
}

// selection reads the model-facing choice from config.json.
//
// An unreadable config yields the zero value rather than a guess, so a screen that
// needs a model says it has none instead of naming a provider it cannot confirm.
func selection() config.Selection {
	state, err := config.LoadSelection()
	if err != nil {
		return config.Selection{}
	}
	return state
}

func projectForChat(chatID int64) string {
	state := runtimeValues()
	root := state.Projects[strconv.FormatInt(chatID, 10)]
	workspace := workspaceRootPath()
	if root == "" {
		return workspace
	}
	rel, err := filepath.Rel(workspace, root)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return workspace
	}
	return root
}

func workspaceRootPath() string {
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		return config.DefaultConfig().WorkspaceRootPath()
	}
	return cfg.WorkspaceRootPath()
}

func configuredStore() (*sessionstore.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return sessionstore.Shared(cfg.SessionFile)
}

func InlinePath(path string) map[string]any {
	return fileBrowserMenu(path)
}

func Inline(name string, page int) map[string]any {
	return InlineForSession(name, page, "")
}

func InlineForChat(name string, page int, chatID int64, sessionID string) map[string]any {
	root := projectForChat(chatID)
	switch name {
	case "project":
		return projectMenu(workspaceRootPath())
	case "file_browser":
		if root == "" {
			return simpleMenu("Files", "Choose a project before browsing files")
		}
		return fileBrowserMenu(root)
	case "provider":
		return ProviderMenu()
	case "model":
		return ModelMenu(0)
	case "model_catalog":
		return ModelCatalogForChat(chatID, "")
	case "title_settings":
		return titleSettingsMenu()
	case "schedule":
		return scheduleMenu()
	default:
		// The tiered catalog names the menus emit - menu:model_catalog:<tier>:<page>
		// - resolve here, the same shape the callback router parses, so a screen
		// naming a tier renders the tier's list rather than falling through to a
		// bare Close.
		if spec, ok := strings.CutPrefix(name, "model_catalog:"); ok {
			tier := spec
			pageNum := 0
			if head, rest, found := strings.Cut(spec, ":"); found {
				tier = head
				if n, err := strconv.Atoi(rest); err == nil {
					pageNum = n
				}
			}
			return ModelCatalogPaged(chatID, "", tier, pageNum)
		}
		return InlineForSession(name, page, sessionID)
	}
}

func InlineForSession(name string, page int, sessionID string) map[string]any {
	_ = page
	switch name {
	// The hub is deliberately absent from All: it is the screen the hub links to,
	// not one of the entries it lists, so listing it there would make it open
	// itself. It still needs a case, because four menus emit "menu:hub" as their
	// Back row - ProviderMenu, ModelMenu, subscriptionMenu and CodexMenu - and
	// with no case here that data resolved to the default closeMenu(). Back from
	// any provider or model screen therefore answered with a message reading
	// "📋 hub" carrying nothing but a Close button.
	//
	// The regression guard walks All, which is why it never caught this: the name
	// the buttons emit is not a name All contains.
	case "hub":
		return Hub()
	case "status", "context":
		return statusMenu(sessionID)
	case "provider":
		return ProviderMenu()
	case "model":
		return ModelMenu(0)
	case "agent":
		return agentMenu()
	case "thinking":
		return thinkingMenu()
	case "session":
		return sessionMenu(sessionID, page)
	case "file_browser":
		return fileBrowserMenu(".")
	case "project":
		return projectMenu()
	case "tools":
		return toolsMenu()
	case "skill":
		return skillsMenu()
	case "secrets":
		return SecretsMenu(storedUserSecrets())
	case "whatsapp":
		return WhatsAppMenu()
	case "todos":
		return todosMenu(sessionID)
	case "codex":
		return CodexMenu(codexauth.Authenticated(), selection().ActiveProvider)
	case "hermes":
		return subscriptionMenu("Hermes", hermesauth.SignedIn(), selection().ActiveProvider == llm.HermesSubscription, "provider:hermes")
	case "xai":
		return subscriptionMenu("xAI", xaiauth.SignedIn(), selection().ActiveProvider == llm.XAISubscription, "provider:xai")
	case "minimax":
		return subscriptionMenu("MiniMax", minimaxauth.SignedIn(minimaxauth.RegionGlobal), selection().ActiveProvider == llm.MiniMaxSubscription, "provider:minimax")
	case "cline":
		return subscriptionMenu("Cline", clineauth.SignedIn(), selection().ActiveProvider == llm.ClineSubscription, "provider:cline")
	case "opencode":
		return subscriptionAuthMenu("OpenCode Zen", opencodeauth.SignedIn(), selection().ActiveProvider == llm.OpenCodeSubscription, "provider:opencode", true)
	case "deepseek":
		return subscriptionMenu("DeepSeek", deepseekauth.SignedIn(), selection().ActiveProvider == llm.DeepSeekSubscription, "provider:deepseek")
	case "claude":
		return subscriptionMenu("Claude", claudeauth.SignedIn(), selection().ActiveProvider == llm.ClaudeSubscription, "provider:claude")
	case "gemini":
		return subscriptionMenu("Gemini", geminiauth.SignedIn(), selection().ActiveProvider == llm.GeminiSubscription, "provider:gemini")
	case "workbuddy":
		return subscriptionMenu("WorkBuddy", buddyauth.NewWorkBuddyManager().Authenticated(), selection().ActiveProvider == llm.WorkBuddySubscription, "provider:workbuddy")
	case "hermes:models", "xai:models", "minimax:models", "cline:models", "codex:models",
		"opencode:models", "deepseek:models", "claude:models",
		"gemini:models", "workbuddy:models",
		"provider:hermes:models", "provider:xai:models", "provider:minimax:models",
		"provider:cline:models", "provider:codex:models", "provider:opencode:models",
		"provider:deepseek:models", "provider:claude:models",
		"provider:gemini:models", "provider:workbuddy:models":
		// Both spellings. The bare "<id>:models" is the menu name, and the prefixed
		// form is the callback data subscriptionMenu emits. Only the menu name was
		// here, which is the same gap the callback had: the button's data resolved
		// to nothing and tapping Model did nothing.
		return SubscriptionModelMenu(strings.TrimSuffix(strings.TrimPrefix(name, "provider:"), ":models"))
	case "settings":
		return settingsMenu()
	case "title_settings":
		return titleSettingsMenu()
	case "permission":
		return permissionMenu()
	case "compaction_level":
		return compactionMenu()
	case "snapshots":
		return snapshotMenu()
	case "message_history":
		return historyMenu()
	case "worktree":
		return worktreeMenu()

	case "schedule":
		return scheduleMenu()
	default:
		// No fallback here on purpose. One was added while chasing this bug and a
		// test showed nothing reaches it, so it was untestable code wearing a
		// comment about dead ends. The regression guard is the test that walks All
		// and fails if any entry resolves to a bare Close, which is what would
		// catch the next provider added without a menu.
		return closeMenu()
	}
}

func closeMenu() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "✕ Close", "callback_data": "close"}}}}
}

// ProviderEntry is one provider as the menus see it.
//
// The stores disagree about where a provider lives, and that disagreement is why
// removal appeared not to work: the select menu merged config.json with
// bridge-state.json, while the remove menu listed only bridge-state.json and
// removal deleted only from bridge-state.json. A provider in both was listed once,
// removed from one store, and then still on screen; a provider in config.json alone
// was selectable but had nothing to tap to remove it.
type ProviderEntry struct {
	ID      string
	Profile config.ProviderProfile
	// InConfig and InState record which stores hold this id, so a caller removing it
	// knows where to look.
	InConfig bool
	InState  bool
	// Removable is false for the base configuration, which is not a stored profile.
	Removable bool
}

// ProviderEntries returns every provider the menus can show, sorted by id.
//
// One definition, used by both the select menu and the remove menu, so the two
// cannot drift apart again.
func ProviderEntries() ([]ProviderEntry, string) {
	cfg, _ := config.Load()
	merged := map[string]*ProviderEntry{}
	// One store. This used to merge config.json with bridge-state.json and flag
	// each entry with which file held it, because a provider recorded in one was
	// invisible to the menu reading the other — the split that let a screen and the
	// run path disagree. Both flags are now set together for the same reason: a
	// caller that asks "is this removable" must get the same answer whichever
	// question it is asking.
	add := func(id string, profile config.ProviderProfile) {
		entry, ok := merged[id]
		if !ok {
			entry = &ProviderEntry{ID: id, Removable: id != "default"}
			merged[id] = entry
		}
		entry.Profile = profile
		entry.InConfig = true
		entry.InState = true
	}
	if cfg != nil {
		for id, profile := range cfg.ProviderProfiles {
			add(id, profile)
		}
		add("default", config.ProviderProfile{URL: cfg.LLM.URL, Model: cfg.LLM.Model})
	}
	entries := make([]ProviderEntry, 0, len(merged))
	for _, entry := range merged {
		entries = append(entries, *entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	active := selection().ActiveProvider
	if active == "" {
		active = "default"
	}
	return entries, active
}

// ModelMenuForTest exposes ModelMenu for tests in another package.
func ModelMenuForTest() map[string]any { return ModelMenu(0) }

// ProviderMenu lists providers, and only providers.
//
// It used to be one menu called "Provider / Model" that listed a provider per row
// with the model appended to the label, which made both halves harder to read: the
// model was repeated on every provider row while being separately choosable, and
// "remove provider" sat in the middle of it. Provider identity and model choice
// are separate decisions and now have separate screens.
func ProviderMenu() map[string]any {
	entries, active := ProviderEntries()
	rows := make([][]map[string]string, 0, len(entries)+4)
	for _, entry := range entries {
		label := entry.ID
		if entry.ID == active {
			label = "✓ " + label
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": "select_provider:" + entry.ID}})
	}
	// Codex is a row rather than only a profile, because a profile row cannot exist
	// until the profile does, and leaving it solely in onboarding meant a configured
	// user had no way to reach it from here.
	codexLabel := "Codex (ChatGPT)"
	switch {
	case active == llm.CodexSubscription:
		codexLabel = "✓ " + codexLabel
	case codexauth.Authenticated():
		codexLabel += " · switch to it"
	default:
		codexLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": codexLabel, "callback_data": "provider:codex"}})
	// Hermes is a row for the same reason as Codex. It existed only in onboarding,
	// so a user who had already signed in had no way to reach it from here.
	hermesLabel := "Hermes (Nous Portal)"
	switch {
	case active == llm.HermesSubscription:
		hermesLabel = "✓ " + hermesLabel
	case hermesauth.SignedIn():
		hermesLabel += " · switch to it"
	default:
		hermesLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": hermesLabel, "callback_data": "provider:hermes"}})
	// xAI is a row for the same reason: a subscription profile cannot appear as a
	// profile row until it exists, so without this a signed-in user could not
	// reach it from here.
	xaiLabel := "xAI (Grok)"
	switch {
	case active == llm.XAISubscription:
		xaiLabel = "✓ " + xaiLabel
	case xaiauth.SignedIn():
		xaiLabel += " · switch to it"
	default:
		xaiLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": xaiLabel, "callback_data": "provider:xai"}})
	// MiniMax is a row for the same reason as the other subscription providers.
	minimaxLabel := "MiniMax"
	switch {
	case active == llm.MiniMaxSubscription:
		minimaxLabel = "✓ " + minimaxLabel
	case minimaxauth.SignedIn(minimaxauth.RegionGlobal):
		minimaxLabel += " · switch to it"
	default:
		minimaxLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": minimaxLabel, "callback_data": "provider:minimax"}})
	// Cline is a row for the same reason as the other subscription providers.
	clineLabel := "Cline Account"
	switch {
	case active == llm.ClineSubscription:
		clineLabel = "✓ " + clineLabel
	case clineauth.SignedIn():
		clineLabel += " · switch to it"
	default:
		clineLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": clineLabel, "callback_data": "provider:cline"}})
	// OpenCode Zen is a row for the same reason as the others: it is an API key
	// rather than an account login, but it is still a first-class provider.
	openCodeLabel := "OpenCode Zen"
	switch {
	case active == llm.OpenCodeSubscription:
		openCodeLabel = "✓ " + openCodeLabel
	case opencodeauth.SignedIn():
		openCodeLabel += " · switch to it"
	default:
		openCodeLabel += " · add key"
	}
	rows = append(rows, []map[string]string{{"text": openCodeLabel, "callback_data": "provider:opencode"}})
	// DeepSeek is a row for the same reason as the others: a subscription
	// profile cannot appear as a profile row until it exists, so without this
	// a signed-in user could not reach it from here.
	deepseekLabel := "DeepSeek Account"
	switch {
	case active == llm.DeepSeekSubscription:
		deepseekLabel = "✓ " + deepseekLabel
	case deepseekauth.SignedIn():
		deepseekLabel += " · switch to it"
	default:
		deepseekLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": deepseekLabel, "callback_data": "provider:deepseek"}})
	// Claude is a row for the same reason: a subscription profile cannot
	// appear as a profile row until it exists.
	claudeLabel := "Claude Account"
	switch {
	case active == llm.ClaudeSubscription:
		claudeLabel = "✓ " + claudeLabel
	case claudeauth.SignedIn():
		claudeLabel += " · switch to it"
	default:
		claudeLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": claudeLabel, "callback_data": "provider:claude"}})
	// Gemini is a row for the same reason: a subscription profile cannot
	// appear as a profile row until it exists.
	geminiLabel := "Gemini Account"
	switch {
	case active == llm.GeminiSubscription:
		geminiLabel = "✓ " + geminiLabel
	case geminiauth.SignedIn():
		geminiLabel += " · switch to it"
	default:
		geminiLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": geminiLabel, "callback_data": "provider:gemini"}})
	// WorkBuddy is the international Tencent account; the domestic CodeBuddy
	// login is China-gated (WeChat/phone/SSO), so only WorkBuddy is offered.
	workbuddyLabel := "WorkBuddy Account"
	switch {
	case active == llm.WorkBuddySubscription:
		workbuddyLabel = "✓ " + workbuddyLabel
	case buddyauth.NewWorkBuddyManager().Authenticated():
		workbuddyLabel += " · switch to it"
	default:
		workbuddyLabel += " · sign in"
	}
	rows = append(rows, []map[string]string{{"text": workbuddyLabel, "callback_data": "provider:workbuddy"}})
	rows = append(rows, []map[string]string{{"text": "Custom provider", "callback_data": "provider:custom"}})
	rows = append(rows, []map[string]string{{"text": "Remove provider", "callback_data": "provider:remove_menu"}})
	rows = append(rows, []map[string]string{{"text": "Back", "callback_data": "menu:hub"}, {"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// ModelMenu shows the model that is answering and the settings that shape how it is
// called, so the two can be judged together instead of inferred.
// genericCatalogEntries builds the model list the shared remote catalog
// offers for the active provider when that provider has no list of its own:
// the catalog, filtered for the host's namespace prefix when it needs one.
// This is the same source ModelCatalogPaged falls back to, so the counts the
// Model menu shows and the list the tier screens render agree.
// CatalogSource is the seam tests pin, so a menu's shape does not depend on
// the shared catalog being reachable: when set, it replaces the catalog read
// in genericCatalogEntries. Nil in production.
var CatalogSource func() []llm.ModelMetadata

func genericCatalogEntries() []llm.ModelMetadata {
	if CatalogSource != nil {
		return CatalogSource()
	}
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		return nil
	}
	state := selection()
	active := state.ActiveProvider
	if active == "" {
		active = "default"
	}
	profileURL := ""
	if profile, ok := state.Profiles[active]; ok {
		profileURL = profile.URL
	}
	if profileURL == "" {
		profileURL = cfg.LLM.URL
	}
	catalog := llm.NewCatalogClient(cfg.ModelCatalogURL, cfg.ModelCatalogCache, time.Duration(cfg.ModelCatalogRefreshHours)*time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	models, _ := catalog.List(ctx)
	prefix := ""
	if strings.Contains(profileURL, "poolside") {
		prefix = "poolside/"
	}
	filtered := make([]llm.ModelMetadata, 0, len(models))
	for _, model := range models {
		if prefix != "" && !strings.HasPrefix(strings.ToLower(model.ID), prefix) {
			continue
		}
		filtered = append(filtered, model)
	}
	return filtered
}

func ModelMenu(chatID int64) map[string]any {
	entries, active := ProviderEntries()
	var profile config.ProviderProfile
	found := false
	for _, entry := range entries {
		if entry.ID == active {
			profile, found = entry.Profile, true
			break
		}
	}
	rows := make([][]map[string]string, 0, 4)
	if found && strings.TrimSpace(profile.Model) != "" {
		rows = append(rows, []map[string]string{{"text": profile.Model, "callback_data": "noop"}})
	}
	rows = append(rows, []map[string]string{{"text": detailsText(active, found, profile), "callback_data": "noop"}})
	// A subscription provider's own list splits into free (the ":free"
	// suffix) and premium tiers, each opening the paged catalog directly. A
	// provider with no free ids gets one entry point; one with no list keeps
	// the generic catalog, which still knows how to search and take manual ids.
	if own := subscriptionCatalogEntries(active); len(own) > 0 {
		freeCount := 0
		for _, entry := range own {
			if freeModelID(entry.ID) {
				freeCount++
			}
		}
		if freeCount > 0 {
			rows = append(rows, []map[string]string{
				{"text": fmt.Sprintf("Free models (%d)", freeCount), "callback_data": "menu:model_catalog:free:0"},
				{"text": fmt.Sprintf("Premium models (%d)", len(own)-freeCount), "callback_data": "menu:model_catalog:premium:0"},
			})
		} else {
			rows = append(rows, []map[string]string{{"text": fmt.Sprintf("All models (%d)", len(own)), "callback_data": "menu:model_catalog:all:0"}})
		}
	} else if generic := genericCatalogEntries(); len(generic) > 0 {
		// A provider with no list of its own gets the same arrangement from
		// the shared catalog: free and premium tiers when the catalog marks
		// any ids free, one entry point otherwise.
		freeCount := 0
		for _, entry := range generic {
			if freeModelID(entry.ID) {
				freeCount++
			}
		}
		if freeCount > 0 {
			rows = append(rows, []map[string]string{
				{"text": fmt.Sprintf("Free models (%d)", freeCount), "callback_data": "menu:model_catalog:free:0"},
				{"text": fmt.Sprintf("Premium models (%d)", len(generic)-freeCount), "callback_data": "menu:model_catalog:premium:0"},
			})
		} else {
			rows = append(rows, []map[string]string{{"text": fmt.Sprintf("All models (%d)", len(generic)), "callback_data": "menu:model_catalog:all:0"}})
		}
	} else {
		rows = append(rows, []map[string]string{{"text": "Choose model", "callback_data": "menu:model_catalog"}})
	}
	rows = append(rows, []map[string]string{{"text": "Back", "callback_data": "menu:hub"}, {"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// detailsText renders the settings attached to the active model.
//
// Telegram truncates button text, so the detail is split across several buttons
// rather than crammed into one. Every line is a fact read from the active profile
// rather than a restatement of the model name.
func detailsText(active string, found bool, profile config.ProviderProfile) string {
	if !found || strings.TrimSpace(profile.Model) == "" {
		return "No model is active yet.\nPick one below."
	}
	lines := []string{"Provider: " + active}
	if host := endpointHost(profile.URL); host != "" {
		lines = append(lines, "Endpoint: "+host)
	}
	if profile.ContextLimit > 0 {
		lines = append(lines, "Context: "+humanTokens(profile.ContextLimit))
	} else {
		lines = append(lines, "Context: from catalog")
	}
	if profile.MaxOutputTokens > 0 {
		lines = append(lines, "Max output: "+humanTokens(profile.MaxOutputTokens))
	}
	if llm.IsSubscription(profile.Subscription) {
		lines = append(lines, "Auth: "+profile.Subscription+" subscription")
	} else if profile.APIKey != "" {
		lines = append(lines, "Auth: API key")
	}
	cache := strings.TrimSpace(profile.PromptCacheMode)
	if cache == "" {
		cache = "auto"
	}
	lines = append(lines, "Cache: "+cache)
	if ttl := strings.TrimSpace(profile.PromptCacheTTL); ttl != "" {
		lines = append(lines, "Cache TTL: "+ttl)
	}
	return strings.Join(lines, "\n")
}

// endpointHost reduces a base URL to a host for display.
func endpointHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return trimmed
	}
	return parsed.Host
}

// humanTokens renders a token count compactly.
func humanTokens(n int) string {
	if n >= 1000 {
		return strconv.Itoa(n/1000) + "k"
	}
	return strconv.Itoa(n)
}

var modelChoices []llm.ModelMetadata

// modelPageSize caps one page of a model picker at eight rows, with
// Previous and Next underneath.
const modelPageSize = 8

// freeModelID reports whether a catalog id is a free-tier model. Hermes-style
// gateways mark free variants with a ":free" suffix; everything else is
// premium.
func freeModelID(id string) bool {
	lower := strings.ToLower(strings.TrimSpace(id))
	if strings.HasSuffix(lower, ":free") || strings.HasSuffix(lower, "-free") {
		return true
	}
	// A whole namespace can be the free tier: Cline's gateway lists its free
	// models under "cline-free/...", and the "-free" on the namespace, not the
	// id, is what marks them.
	if namespace, _, ok := strings.Cut(lower, "/"); ok && strings.HasSuffix(namespace, "-free") {
		return true
	}
	return false
}

// pageSlice clamps a page window over n items of the given size. It returns
// the [start,end) bounds, the effective page (clamped into range) and the
// total page count.
func pageSlice(n, page, size int) (start, end, effective, pageCount int) {
	if page < 0 {
		page = 0
	}
	pageCount = (n + size - 1) / size
	if pageCount < 1 {
		pageCount = 1
	}
	if page > pageCount-1 {
		page = pageCount - 1
	}
	start = page * size
	if start > n {
		start = n
	}
	end = start + size
	if end > n {
		end = n
	}
	return start, end, page, pageCount
}

// pagerNav renders the Previous / page counter / Next row for a list whose
// navigation callbacks are built by navFmt. At either end the button stays
// visible but goes no-op, so the row keeps its shape on every page.
func pagerNav(page, pageCount int, navFmt func(page int) string) []map[string]string {
	nav := []map[string]string{
		{"text": "Prev", "callback_data": "noop"},
		{"text": fmt.Sprintf("Page %d/%d", page+1, pageCount), "callback_data": "noop"},
		{"text": "Next", "callback_data": "noop"},
	}
	if page > 0 {
		nav[0]["callback_data"] = navFmt(page - 1)
	}
	if page < pageCount-1 {
		nav[2]["callback_data"] = navFmt(page + 1)
	}
	return nav
}

// modelTierName names a catalog tier for the heading.
func modelTierName(tier string) string {
	switch tier {
	case "free":
		return "free models"
	case "premium":
		return "premium models"
	default:
		return "all models"
	}
}

// modelCatalogKeyboard renders one page of the catalog keyboard over an
// already-built, already-sorted list. tier filters free ids, premium ids, or
// all; the buttons carry absolute indexes into the list so a stale screen
// still selects the model it names. The returned map carries a "text"
// heading beside the keyboard.
func modelCatalogKeyboard(entries []llm.ModelMetadata, tier string, page int) map[string]any {
	heading := "Model catalog — " + modelTierName(tier)
	if tier == "s" {
		heading = "🔎 Model search"
	}
	idxs := make([]int, 0, len(entries))
	for i, model := range entries {
		switch tier {
		case "free":
			if !freeModelID(model.ID) {
				continue
			}
		case "premium":
			if freeModelID(model.ID) {
				continue
			}
		}
		idxs = append(idxs, i)
	}
	start, end, page, pageCount := pageSlice(len(idxs), page, modelPageSize)
	if len(idxs) == 0 {
		if tier == "s" {
			heading = "🔎 Model search — no matches"
		}
		return map[string]any{"text": heading, "inline_keyboard": [][]map[string]string{
			{{"text": "🔍 Search models", "callback_data": "model_catalog_search"}, {"text": "⌨ Enter model ID", "callback_data": "provider:model_manual"}},
			{{"text": "Back", "callback_data": "menu:model"}, {"text": "✕ Close", "callback_data": "close"}},
		}}
	}
	rows := make([][]map[string]string, 0, modelPageSize+3)
	for _, idx := range idxs[start:end] {
		model := entries[idx]
		label := model.Name
		if strings.TrimSpace(label) == "" {
			label = model.ID
		}
		if len(label) > 44 {
			label = label[:44] + "..."
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": fmt.Sprintf("model:%d", idx)}})
	}
	rows = append(rows, pagerNav(page, pageCount, func(next int) string {
		return fmt.Sprintf("menu:model_catalog:%s:%d", tier, next)
	}))
	rows = append(rows, []map[string]string{{"text": "🔍 Search models", "callback_data": "model_catalog_search"}, {"text": "⌨ Enter model ID", "callback_data": "provider:model_manual"}})
	rows = append(rows, []map[string]string{{"text": "Back", "callback_data": "menu:model"}, {"text": "✕ Close", "callback_data": "close"}})
	heading += fmt.Sprintf(" · page %d of %d", page+1, pageCount)
	return map[string]any{"text": heading, "inline_keyboard": rows}
}

func ModelCatalogForChat(chatID int64, query string) map[string]any {
	return ModelCatalogPaged(chatID, query, "all", 0)
}

// ModelCatalogPaged renders one page of the model catalog, tier-filtered.
// tier is "free" (":free" ids), "premium" (everything else), or "all"/"s".
// Exported because the pager's navigation callbacks re-enter it with the
// tier and page they move to.
func ModelCatalogPaged(chatID int64, query, tier string, page int) map[string]any {
	cfg, _ := config.Load()
	state := selection()
	active := state.ActiveProvider
	if active == "" {
		active = "default"
	}
	profileURL := ""
	if profile, ok := state.Profiles[active]; ok {
		profileURL = profile.URL
	}
	if profileURL == "" && cfg != nil {
		profileURL = cfg.LLM.URL
	}
	// A subscription provider is served its own gateway, and the remote catalog is
	// a list of namespaced ids for OpenAI-compatible hosts that it does not
	// serve. Asking it for one of those models produces a request the endpoint
	// cannot answer, so the active provider's own list is used instead.
	// No IsSubscription guard: a provider with no subscription has no models here
	// anyway, so the empty check is the one that decides. An earlier version had
	// both, and a mutation flipping the guard changed nothing, which is what made
	// it untestable code rather than a condition.
	var filtered []llm.ModelMetadata
	if own := subscriptionCatalogEntries(active); len(own) > 0 {
		filtered = own
	} else {
		filtered = genericCatalogEntries()
	}
	// The search query filters both paths; the subscription list used to
	// ignore it, which made Search a no-op on subscription providers.
	if query != "" {
		q := strings.ToLower(query)
		matched := make([]llm.ModelMetadata, 0, len(filtered))
		for _, model := range filtered {
			if strings.Contains(strings.ToLower(model.ID+" "+model.Name), q) {
				matched = append(matched, model)
			}
		}
		filtered = matched
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].ID < filtered[j].ID })
	modelChoices = filtered
	return modelCatalogKeyboard(filtered, tier, page)
}

func ModelChoice(index int) (llm.ModelMetadata, bool) {
	if index < 0 || index >= len(modelChoices) {
		return llm.ModelMetadata{}, false
	}
	return modelChoices[index], true
}

func agentMenu() map[string]any {
	agent := selection().Agent
	if agent == "" {
		agent = "build"
	}
	rows := [][]map[string]string{}
	for _, value := range []string{"build", "plan"} {
		label := value
		if value == agent {
			label = "✓ " + value
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": "select_agent:" + value}})
	}
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// thinkingMenu exposes the reasoning level. It is separate from Mode because Mode
// changes what the agent is allowed to do, while this changes how much the
// model thinks before producing one.
func thinkingMenu() map[string]any {
	current := selection().Reasoning
	rows := [][]map[string]string{}
	row := []map[string]string{}
	for _, value := range []string{"off", "minimal", "low", "medium", "high", "max"} {
		label := value
		if value == current {
			label = "✓ " + value
		}
		row = append(row, map[string]string{"text": label, "callback_data": "select_reasoning:" + value})
		if len(row) == 3 {
			rows = append(rows, row)
			row = []map[string]string{}
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	// Default clears the runtime override so the provider's own default applies.
	defaultLabel := "default"
	if current == "" {
		defaultLabel = "✓ " + defaultLabel
	}
	rows = append(rows, []map[string]string{{"text": defaultLabel, "callback_data": "select_reasoning:default"}})
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// sessionPageSize bounds how many sessions one page of the switcher shows.
// The same budget the model pager uses: eight results at a time, Prev and
// Next between them, so a store with dozens of sessions still renders a
// screen a thumb can read.
const sessionPageSize = 8

// sessionMenu is the switcher: every stored session is one tap from here, and
// the tap rebinds the chat live. The binding lives in bridge state, which the
// run path reads per message, so a switch takes effect on the next message
// without a restart.
//
// Ordering: the active session leads the list, because the screen answers
// "what else is there" and the conversation you are in is the one worth seeing
// first. Everything else sorts by descending id; tg ids carry a nano
// timestamp in their name, so a descending sort is newest first. Only the
// records on the shown page are loaded, so paging through a store of large
// old sessions reads eight of them, not all of them.
func sessionMenu(active string, page int) map[string]any {
	store, err := configuredStore()
	if err != nil {
		return simpleMenu("Sessions", "Session store unavailable")
	}
	ids, _ := store.List()
	sort.Slice(ids, func(i, j int) bool {
		if ids[i] == active {
			return true
		}
		if ids[j] == active {
			return false
		}
		return ids[i] > ids[j]
	})
	start, end, _, pageCount := pageSlice(len(ids), page, sessionPageSize)
	var rows [][]map[string]string
	for _, id := range ids[start:end] {
		sess, err := store.Load(id)
		if err != nil || sess.ID != id || id == "inbox" {
			continue
		}
		label := fmt.Sprintf("%s · %d msgs", sess.DisplayTitle(), len(sess.Messages))
		if id == active {
			label = "✓ " + label
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": "attach_session:" + id}})
		rows = append(rows, []map[string]string{
			{"text": "Rename", "callback_data": "session_rename:" + id},
			{"text": "Regenerate title", "callback_data": "session_regenerate:" + id},
			{"text": "Delete", "callback_data": "session_delete:" + id},
		})
	}
	if len(rows) == 0 {
		return simpleMenu("Sessions", "No sessions yet")
	}
	if pageCount > 1 {
		rows = append(rows, pagerNav(page, pageCount, func(p int) string { return fmt.Sprintf("menu:session:%d", p) }))
	}
	rows = append(rows, []map[string]string{{"text": "New session", "callback_data": "new_session"}, {"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

func fileBrowserMenu(path string) map[string]any {
	if strings.TrimSpace(path) == "" {
		return simpleMenu("Files", "Choose a project before browsing files")
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return simpleMenu("Files", "Cannot read "+path)
	}
	rows := [][]map[string]string{}
	for i, entry := range entries {
		if i >= 10 {
			break
		}
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		rows = append(rows, []map[string]string{{"text": name, "callback_data": "browse:" + filepath.Join(path, entry.Name())}})
	}
	if path != "." {
		rows = append(rows, []map[string]string{{"text": "Up", "callback_data": "browse:" + filepath.Dir(path)}})
	}
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

func projectMenu(roots ...string) map[string]any {
	root := workspaceRootPath()
	if len(roots) > 0 && roots[0] != "" {
		root = roots[0]
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return simpleMenu("Projects", "Workspace root unavailable: "+err.Error())
	}
	rows := [][]map[string]string{}
	entries, _ := os.ReadDir(root)
	shown := 0
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || shown >= 8 {
			continue
		}
		rows = append(rows, []map[string]string{{"text": entry.Name(), "callback_data": "project:" + filepath.Join(root, entry.Name())}})
		shown++
	}
	if len(rows) == 0 {
		return simpleMenu("Projects", "Workspace root: "+root)
	}
	rows = append(rows, []map[string]string{{"text": "Workspace root", "callback_data": "project:" + root}, {"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

func settingsMenu() map[string]any {
	cfg, _ := config.Load()
	model, url, limit := "unknown", "", 0
	if cfg != nil {
		model, url, limit = cfg.LLM.Model, cfg.LLM.URL, cfg.LLM.ContextLimit
	}
	rows := [][]map[string]string{
		{{"text": model, "callback_data": "menu:provider"}},
		{{"text": "Session title settings", "callback_data": "menu:title_settings"}},
		{{"text": "Context: " + strconv.Itoa(limit), "callback_data": "menu:context"}},
		{{"text": url, "callback_data": "noop"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}
	return map[string]any{"inline_keyboard": rows}
}

func titleSettingsMenu() map[string]any {
	cfg, _ := config.Load()
	model := "gemini-3.5-flash-lite"
	if cfg != nil && cfg.TitleModel != "" {
		model = cfg.TitleModel
	}
	defaultLabel := "Gemini 3.5 Flash Lite"
	if model == "gemini-3.5-flash-lite" {
		defaultLabel = "✓ " + defaultLabel
	}
	customLabel := "Custom model: " + model
	if model == "gemini-3.5-flash-lite" {
		customLabel = "Enter custom model ID"
	}
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Current: " + model, "callback_data": "noop"}},
		{{"text": defaultLabel, "callback_data": "title_model:default"}},
		{{"text": customLabel, "callback_data": "title_model:custom"}},
		{{"text": "Set Gemini API key", "callback_data": "title_key:set"}, {"text": "Test title model", "callback_data": "title_test"}},
		{{"text": "Settings", "callback_data": "menu:settings"}, {"text": "✕ Close", "callback_data": "close"}},
	}}
}

func statusMenu(sessionID string) map[string]any {
	_ = sessionID
	rows := [][]map[string]string{
		{{"text": "Compact now", "callback_data": "compact:now"}},
		{{"text": "Recent messages", "callback_data": "menu:message_history"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}
	return map[string]any{"inline_keyboard": rows}
}

func toolsMenu() map[string]any {
	rows := [][]map[string]string{}
	for _, registered := range tool.DefaultRegistry().All() {
		rows = append(rows, []map[string]string{{"text": registered.Name(), "callback_data": "tool:" + registered.Name()}})
		if len(rows) >= 12 {
			break
		}
	}
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

func todosMenu(sessionID string) map[string]any {
	if sessionID == "" {
		return simpleMenu("Todos", "No active session")
	}
	cfg, _ := config.Load()
	if cfg == nil {
		return simpleMenu("Todos", "Config unavailable")
	}
	store, err := todo.New(cfg.SessionFile)
	if err != nil {
		return simpleMenu("Todos", err.Error())
	}
	items, _ := store.Load(sessionID)
	rows := [][]map[string]string{}
	for i, item := range items {
		if i >= 10 {
			break
		}
		label := item.Status + " · " + item.Content
		rows = append(rows, []map[string]string{{"text": label, "callback_data": fmt.Sprintf("todo:%d:%s", i, item.Status)}})
	}
	if len(rows) == 0 {
		return simpleMenu("Todos", "No todos in this session")
	}
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

func compactionMenu() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Compact now", "callback_data": "compact:now"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}}
}

func permissionMenu() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Risky tool approvals", "callback_data": "permission:policy"}},
		{{"text": "Always allow read/search", "callback_data": "permission:allow_read"}},
		{{"text": "Reset policy", "callback_data": "permission:reset"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}}
}

func snapshotMenu() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Revert latest file", "callback_data": "revert:prompt"}},
		{{"text": "List snapshots", "callback_data": "snapshots:list"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}}
}

func historyMenu() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Last 5", "callback_data": "show_messages:5"}},
		{{"text": "Last 20", "callback_data": "show_messages:20"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}}
}

func worktreeMenu() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Git worktrees", "callback_data": "worktree:list"}},
		{{"text": "✕ Close", "callback_data": "close"}},
	}}
}

func skillsMenu() map[string]any {
	skills, err := config.ListSkills()
	if err != nil {
		return simpleMenu("Skills", "Skills unavailable: "+err.Error())
	}
	if len(skills) == 0 {
		return simpleMenu("Skills", "No skills saved yet. Skills live in "+config.SkillsDir()+": one folder per skill with a SKILL.md inside.")
	}
	rows := make([][]map[string]string, 0, len(skills)+1)
	for _, sk := range skills {
		label := sk.Name
		if sk.Description != "" {
			label += ": " + sk.Description
		}
		if len(label) > 60 {
			label = label[:57] + "..."
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": "skill:show:" + sk.Name}})
	}
	rows = append(rows, []map[string]string{{"text": "Refresh", "callback_data": "skill:view"}, {"text": "\u2715 Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

func scheduleMenu() map[string]any {
	cfg, _ := config.Load()
	store, err := scheduler.New(cfg.SchedulerFile)
	if err != nil {
		return simpleMenu("Schedule", "Scheduler store unavailable")
	}
	jobs, _ := store.List()
	rows := make([][]map[string]string, 0, len(jobs)+5)
	for _, job := range jobs {
		label := job.Name
		if label == "" {
			label = job.Prompt
		}
		if len(label) > 32 {
			label = label[:32] + "..."
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": "schedule:remove:" + job.ID}})
	}
	rows = append(rows,
		[]map[string]string{{"text": "Every 30m", "callback_data": "schedule:preset:30m"}, {"text": "Every 1h", "callback_data": "schedule:preset:1h"}},
		[]map[string]string{{"text": "Every 24h", "callback_data": "schedule:preset:24h"}},
		[]map[string]string{{"text": "Refresh", "callback_data": "schedule:view"}, {"text": "✕ Close", "callback_data": "close"}},
	)
	return map[string]any{"inline_keyboard": rows}
}

func simpleMenu(name, msg string) map[string]any {
	if msg == "" {
		msg = name
	}
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": msg, "callback_data": "noop"}, {"text": "✕ Close", "callback_data": "close"}},
	}}
}

func Onboarding() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "OpenRouter", "callback_data": "onboarding:provider:openrouter"}, {"text": "Poolside", "callback_data": "onboarding:provider:poolside"}},
		{{"text": "Hermes subscription", "callback_data": "onboarding:provider:hermes"}, {"text": "Codex (ChatGPT)", "callback_data": "onboarding:provider:codex"}},
		{{"text": "Custom provider", "callback_data": "onboarding:provider:custom"}},
		{{"text": "Lock bot to this account", "callback_data": "onboarding:claim"}, {"text": "✕ Close", "callback_data": "close"}},
	}}
}

func Root() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Status", "callback_data": "menu:status"}, {"text": "Sessions", "callback_data": "menu:session"}},
		{{"text": "Provider", "callback_data": "menu:provider"}, {"text": "Model", "callback_data": "menu:model"}},
		{{"text": "Mode", "callback_data": "menu:agent"}},
		{{"text": "Thinking", "callback_data": "menu:thinking"}},
		{{"text": "Project", "callback_data": "menu:project"}},
		{{"text": "Tools", "callback_data": "menu:tools"}, {"text": "Todos", "callback_data": "menu:todos"}, {"text": "✕ Close", "callback_data": "close"}},
	}}
}

// hubHidden lists entries the hub does not show.
//
// "tools" resolves to toolsMenu(), and the thing behind it is the agent's tool
// registry, not something a person administers. A second button for the same
// registry reads as a mistake rather than an extra entry.
//
// It stays in All and keeps dispatching, so a hub keyboard sent before this
// change still opens a real menu instead of a dead button.
var hubHidden = map[string]bool{
	"tools": true,
}

// SecretsMenu lists stored secrets and offers to add one.
//
// Names and lengths only. The value is never rendered, because a menu is the one
// surface most likely to be screenshotted.
func SecretsMenu(stored []StoredSecret) map[string]any {
	rows := [][]map[string]string{}
	for _, entry := range stored {
		rows = append(rows, []map[string]string{{
			"text":          entry.Name + " · " + entry.Length,
			"callback_data": "delsecret:" + entry.Name,
		}})
	}
	if len(rows) == 0 {
		rows = append(rows, []map[string]string{{"text": "— none stored —", "callback_data": "noop"}})
	}
	rows = append(rows, []map[string]string{{"text": "Add Secret", "callback_data": "setsecret:"}})
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// StoredSecret is one row in the secrets menu: a name and how long its value is.
type StoredSecret struct {
	Name   string
	Length string
}

// StoredUserSecrets is the exported view the bot renders from.
func StoredUserSecrets() []StoredSecret { return storedUserSecrets() }

// storedUserSecrets describes what is stored without decrypting anything into a
// view: the name, and the length, which is enough to tell a truncated paste from a
// complete one and useless for reconstructing the value.
func storedUserSecrets() []StoredSecret {
	names := secret.ListUser()
	out := make([]StoredSecret, 0, len(names))
	for _, name := range names {
		length := "?"
		if value, err := secret.Get(name); err == nil {
			length = fmt.Sprintf("%d chars", len([]rune(value)))
		}
		out = append(out, StoredSecret{Name: name, Length: length})
	}
	return out
}

// whatsAppHubLabel names the WhatsApp entry by state, so the hub answers
// "is WhatsApp linked" without the user opening the menu.
func whatsAppHubLabel() string {
	if !whatsapp.LoadConfig().Enabled {
		return "WhatsApp · off"
	}
	if whatsapp.LoadStatus().Linked {
		return "WhatsApp · linked"
	}
	return "WhatsApp · not linked"
}

// WhatsAppMenu is the pairing screen: the one place a phone user can link
// or unlink the WhatsApp account without reading a log or editing an env
// file. State comes from the environment (enabled) and the daemon-written
// status file (linked, jid), because this package has no live client and
// must not open the session database the daemon holds open.
func WhatsAppMenu() map[string]any {
	row := func(text, data string) map[string]string {
		return map[string]string{"text": text, "callback_data": data}
	}
	enabled := whatsapp.LoadConfig().Enabled
	status := whatsapp.LoadStatus()
	var rows [][]map[string]string
	switch {
	case !enabled:
		rows = append(rows,
			[]map[string]string{row("WhatsApp bridge is off", "noop")},
			[]map[string]string{row("Set CERAA_WHATSAPP_ENABLED=true, then restart", "noop")},
		)
	case status.Linked:
		label := "✅ Linked"
		if status.JID != "" {
			label = "✅ Linked as " + status.JID
		}
		rows = append(rows,
			[]map[string]string{row(label, "noop")},
			[]map[string]string{row("Unlink device", "wa:unlink")},
		)
	default:
		rows = append(rows,
			[]map[string]string{row("Not linked yet", "noop")},
			[]map[string]string{row("Link with QR code", "wa:link")},
			[]map[string]string{row("Link with phone number", "wa:phone")},
		)
	}
	if enabled {
		rows = append(rows, whatsAppAllowRows(row)...)
	}
	rows = append(rows, []map[string]string{
		row("Refresh", "wa:refresh"),
		row("Back", "menu:hub"),
	})
	return map[string]any{"inline_keyboard": rows}
}

// whatsAppAllowRows lists who may use the bridge and offers to add or remove a
// number. This is the fix for the silent-nobody state: an empty allow-list
// means owner-only, and the owner's own messages are skipped as FromMe, so the
// screen has to say the list is empty rather than let a person pair a phone and
// wonder why nothing answers.
//
// The two halves are shown apart on purpose. Environment entries are read-only
// here (the hub never edits the operator's variable) and carry no remove
// button; stored entries are removable. Showing them together with a remove
// button would offer an action that silently does nothing.
func whatsAppAllowRows(row func(text, data string) map[string]string) [][]map[string]string {
	env := whatsapp.EnvAllowList()
	stored := whatsapp.LoadAllowList()
	const limit = 8
	var rows [][]map[string]string
	for i, entry := range env {
		if i >= limit {
			break
		}
		rows = append(rows, []map[string]string{row(""+entry+" · env", "noop")})
	}
	for i, entry := range stored {
		if i >= limit {
			break
		}
		rows = append(rows, []map[string]string{row(""+entry, "wa:allowrm:"+entry)})
	}
	if len(env) == 0 && len(stored) == 0 {
		rows = append(rows, []map[string]string{row("Allow-list empty - only the linked account, whose own messages are skipped", "noop")})
	}
	rows = append(rows, []map[string]string{row("Allow a number", "wa:allow")})
	return rows
}

func Hub() map[string]any {
	labels := map[string]string{
		"status": "Status", "session": "Sessions", "provider": "Provider", "model": "Model", "agent": "Mode",
		"thinking": "Thinking", "project": "Project", "tools": "Tools", "todos": "Todos",
		"context": "Context", "compaction_level": "Compact", "file_browser": "Files",
		"settings": "Settings", "permission": "Permissions",
		"message_history": "History", "snapshots": "Snapshots",
		"worktree": "Worktree", "skill": "Skills", "schedule": "Schedule",
		"secrets":  "Secrets",
		"whatsapp": whatsAppHubLabel(),
		"codex":    codexHubLabel(), "hermes": hermesHubLabel(), "xai": xaiHubLabel(), "minimax": minimaxHubLabel(), "cline": clineHubLabel(),
		"opencode": openCodeHubLabel(), "deepseek": deepseekHubLabel(), "claude": claudeHubLabel(),
		"gemini": geminiHubLabel(), "workbuddy": workbuddyHubLabel(),
	}
	rows := [][]map[string]string{}
	placed := 0
	for _, name := range All {
		if hubHidden[name] {
			continue
		}
		if placed%2 == 0 {
			rows = append(rows, []map[string]string{{"text": labels[name], "callback_data": "menu:" + name}})
		} else {
			rows[len(rows)-1] = append(rows[len(rows)-1], map[string]string{"text": labels[name], "callback_data": "menu:" + name})
		}
		placed++
	}
	rows = append(rows, []map[string]string{{"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// codexHubLabel names the Codex entry by state, so the hub answers "is Codex
// ready" without being opened.
// hermesHubLabel names the Hermes entry by state, so the hub answers "is Hermes
// signed in" without the user having to open the provider menu.
func hermesHubLabel() string {
	switch {
	case hermesauth.SignedIn() && selection().ActiveProvider == llm.HermesSubscription:
		return "Hermes · active"
	case hermesauth.SignedIn():
		return "Hermes · signed in"
	default:
		return "Hermes · sign in"
	}
}

// xaiHubLabel names the xAI entry by state.
func xaiHubLabel() string {
	switch {
	case xaiauth.SignedIn() && selection().ActiveProvider == llm.XAISubscription:
		return "xAI · active"
	case xaiauth.SignedIn():
		return "xAI · signed in"
	default:
		return "xAI · sign in"
	}
}

// minimaxHubLabel names the MiniMax entry by state.
//
// The active/signed-in split is decided by selection(), which re-reads
// config.json on every call. A hub that rendered the wrong provider as active
// while the file said otherwise would mean the read is stale, and nothing else in
// the process could say so, so the value that decided it is logged. A hub render
// that cannot explain itself is how this looked like a caching bug for a while.
func minimaxHubLabel() string {
	logger.Info(fmt.Sprintf("hub label minimax: active_provider=%q minimax_subscription=%q",
		selection().ActiveProvider, llm.MiniMaxSubscription))
	switch {
	case minimaxauth.SignedIn(minimaxauth.RegionGlobal) && selection().ActiveProvider == llm.MiniMaxSubscription:
		return "MiniMax · active"
	case minimaxauth.SignedIn(minimaxauth.RegionGlobal):
		return "MiniMax · signed in"
	default:
		return "MiniMax · sign in"
	}
}

// clineHubLabel names the Cline entry by state.
func clineHubLabel() string {
	switch {
	case clineauth.SignedIn() && selection().ActiveProvider == llm.ClineSubscription:
		return "Cline · active"
	case clineauth.SignedIn():
		return "Cline · signed in"
	default:
		return "Cline · sign in"
	}
}

// deepseekHubLabel names the DeepSeek entry by state.
func deepseekHubLabel() string {
	switch {
	case deepseekauth.SignedIn() && selection().ActiveProvider == llm.DeepSeekSubscription:
		return "DeepSeek · active"
	case deepseekauth.SignedIn():
		return "DeepSeek · signed in"
	default:
		return "DeepSeek · sign in"
	}
}

// geminiHubLabel names the Gemini entry by state.
func geminiHubLabel() string {
	switch {
	case geminiauth.SignedIn() && selection().ActiveProvider == llm.GeminiSubscription:
		return "Gemini · active"
	case geminiauth.SignedIn():
		return "Gemini · signed in"
	default:
		return "Gemini · sign in"
	}
}

// workbuddyHubLabel names the WorkBuddy entry by state.
func workbuddyHubLabel() string {
	switch {
	case buddyauth.NewWorkBuddyManager().Authenticated() && selection().ActiveProvider == llm.WorkBuddySubscription:
		return "WorkBuddy · active"
	case buddyauth.NewWorkBuddyManager().Authenticated():
		return "WorkBuddy · signed in"
	default:
		return "WorkBuddy · sign in"
	}
}

// claudeHubLabel names the Claude entry by state.
func claudeHubLabel() string {
	switch {
	case claudeauth.SignedIn() && selection().ActiveProvider == llm.ClaudeSubscription:
		return "Claude · active"
	case claudeauth.SignedIn():
		return "Claude · signed in"
	default:
		return "Claude · sign in"
	}
}

// openCodeHubLabel names the OpenCode Zen entry by state.
//
// The third state says "add key" rather than "sign in", because there is no
// login flow: the credential is an API key the user pastes. Calling it a
// sign-in would promise a flow that does not exist. The new fourth naming is
// the keyless grant: the tier works without any credential at all, so "add
// key" as the resting label claimed a requirement the provider does not have,
// and a keyless user reading "add key" over an entry that already talks to the
// gateway could not tell the tier was the reason it worked.
// openCodeHubLabel names the OpenCode entry by state, in the same shape as the
// other provider rows. OpenCode is the one keyBased subscription that also
// serves a keyless tier, so active-without-a-key stays marked "(free)"; the
// free-tier offer itself lives in its provider menu, not in the hub row.
func openCodeHubLabel() string {
	switch {
	case opencodeauth.SignedIn() && selection().ActiveProvider == llm.OpenCodeSubscription:
		return "OpenCode Zen · active"
	case opencodeauth.SignedIn():
		return "OpenCode Zen · signed in"
	case selection().ActiveProvider == llm.OpenCodeSubscription:
		return "OpenCode Zen · active (free)"
	default:
		return "OpenCode Zen · sign in"
	}
}

// openCodeKeyless reports whether the OpenCode Zen grant in force is the
// keyless public tier.
//
// Mirrors opencodeauth.CredentialFor from the UI side: a stored key or a
// profile api_key means the keyed catalog, and an absent one means the
// free-tier list the origin serves with the "public" bearer.
func openCodeKeyless() bool {
	if opencodeauth.SignedIn() {
		return false
	}
	if cfg, _ := config.Load(); cfg != nil {
		if profile, ok := cfg.ProviderProfile("opencode"); ok && strings.TrimSpace(profile.APIKey) != "" {
			return false
		}
	}
	return true
}

// subscriptionModelChoices is the model list a provider's grants actually serve.
//
// Identical to llm.SubscriptionModels except for OpenCode Zen's keyless grant,
// where the served set is the free whitelist and the keyed list would offer
// models the route answers 401 with. Kept as a filter rather than spread
// through the three renderers so the list and the validation cannot drift.
func subscriptionModelChoices(subscription string) []string {
	if subscription == llm.OpenCodeSubscription && openCodeKeyless() {
		return llm.OpenCodePublicFreeModels
	}
	return llm.SubscriptionModels(subscription)
}

func codexHubLabel() string {
	switch {
	case codexauth.Authenticated() && selection().ActiveProvider == llm.CodexSubscription:
		return "Codex · active"
	case codexauth.Authenticated():
		return "Codex · signed in"
	default:
		return "Codex · sign in"
	}
}

// CodexMenu is the Codex management screen: the button that does whatever the
// current state calls for.
//
// The authenticated flag is a parameter rather than read here, so the state to
// button mapping can be tested without arranging a real credential.
//
// Codex status used to be reachable only by typing /codex-status, which made the
// whole auth flow unusable from the menus, since a phone user has no reason to
// know a command exists.
// subscriptionMenu is the menu for a subscription provider.
//
// These three were listed in the hub and had no case in the menu resolver, so both
// the hub row and the typed command fell through to a bare Close button. Codex was
// the only one that ever worked, and the same shape is what makes the others
// consistent with it.
func subscriptionMenu(label string, signedIn, active bool, entry string) map[string]any {
	return subscriptionAuthMenu(label, signedIn, active, entry, false)
}

// subscriptionAuthMenu builds the subscription screen, wording the credential
// buttons for how that credential is actually obtained.
//
// keyBased separates a pasted API key from an OAuth login. Both are "you are not
// signed in yet", but only one of them can be told to go sign in: offering
// "Sign in" for a provider whose whole flow is paste a key promises a login
// screen that does not exist, and offering "Add key" for a device login would
// hide the browser step behind the phrase it needs.
func subscriptionAuthMenu(label string, signedIn, active bool, entry string, keyBased bool) map[string]any {
	row := func(text, data string) map[string]string {
		return map[string]string{"text": text, "callback_data": data}
	}
	addKey, rekey := "Sign in to "+label, "Sign in again"
	if keyBased {
		addKey, rekey = "Add "+label+" key", "Replace key"
	}
	// Re-authentication gets its own callback. It used to be the same entry as
	// "Switch to", and the entry point activates when a credential exists, so the
	// button re-activated the provider instead of signing in again — and removing
	// the provider did not help, because removal clears the profile while the
	// credential stays in the encrypted store. The two intents need two routes.
	relogin := strings.TrimSuffix(entry, ":models") + ":relogin"
	var rows [][]map[string]string
	switch {
	case active:
		rows = append(rows, []map[string]string{
			row(""+label+" is active", "noop"),
			row("Model", entry+":models"),
			row(rekey, relogin),
		})
	case signedIn:
		rows = append(rows, []map[string]string{
			row("Switch to "+label, entry),
			row("Model", entry+":models"),
			row(rekey, relogin),
		})
	case keyBased:
		// The only keyBased provider also serves a keyless tier the origin
		// knows, so the "nothing here yet" state is not a dead end: this row
		// switches the provider on with no key at all (the keyless tier
		// activates as it is), and pasting a key trades the whitelist for the
		// full catalog. The row reads like every other provider's switch row.
		// Reaching onboarding from here is the same startOpenCodeOnboarding
		// the other rows reach.
		rows = append(rows, []map[string]string{
			row("Switch to "+label, entry),
			row("Model", entry+":models"),
			row(addKey, relogin),
		})
	default:
		rows = append(rows, []map[string]string{row(addKey, entry)})
	}
	rows = append(rows, []map[string]string{row("Back", "menu:hub")})
	return map[string]any{"inline_keyboard": rows}
}

// subscriptionCatalogEntries renders a subscription provider's models as catalog
// entries, labelled provider/model so it reads as belonging to the signed-in
// account rather than as a global list.
//
// The stored id stays exactly what the gateway expects. Only the label is
// qualified, because the provider rejects an id it does not serve and a display
// name is never sent.
func subscriptionCatalogEntries(providerID string) []llm.ModelMetadata {
	subscription := subscriptionForProvider(providerID)
	label := subscriptionLabel(providerID)
	models := subscriptionModelChoices(subscription)
	if len(models) == 0 {
		return nil
	}
	current := currentModel()
	entries := make([]llm.ModelMetadata, 0, len(models))
	for _, model := range models {
		name := label + "/" + model
		if active := selection().ActiveProvider; active == providerID && current == model {
			name = "✓ " + name
		}
		entries = append(entries, llm.ModelMetadata{ID: model, Name: name})
	}
	return entries
}

// subscriptionModelMenu lists the models a subscription provider is known to
// serve, so the model can be chosen rather than left at a hardcoded default.
// SubscriptionLabel is the display name for a subscription provider id.
func SubscriptionLabel(providerID string) string { return subscriptionLabel(providerID) }

// SubscriptionModelMenu lists one provider's models, scoped to that provider.
//
// Exported because the callback that opens it has to be answered here, and a menu
// reached from a provider's own screen has to show that provider's models rather
// than the active provider's. Those come apart the moment someone reads the model
// list of a provider they are not currently on, which is the normal way to decide
// before switching.
func SubscriptionModelMenu(providerID string) map[string]any {
	return subscriptionModelMenu(providerID, "", 0)
}

// SubscriptionModelMenuPage is SubscriptionModelMenu at a chosen page of
// eight models, with Previous and Next underneath. Exported because the
// pager's navigation buttons re-enter it through the provider route with a
// page.
func SubscriptionModelMenuPage(providerID string, page int) map[string]any {
	return subscriptionModelMenu(providerID, "", page)
}

// SubscriptionModelMenuTier is SubscriptionModelMenuPage filtered to a tier:
// free (":free" ids) or premium. Exported for the same reason as the pager:
// the tier buttons and their navigation re-enter through the provider route.
func SubscriptionModelMenuTier(providerID string, tier string, page int) map[string]any {
	return subscriptionModelMenu(providerID, tier, page)
}

// tierFilter narrows a provider's model ids to one tier, or returns the list
// unchanged for any other tier key.
func tierFilter(models []string, tier string) []string {
	if tier != "free" && tier != "premium" {
		return models
	}
	out := make([]string, 0, len(models))
	for _, model := range models {
		if (tier == "free") == freeModelID(model) {
			out = append(out, model)
		}
	}
	return out
}

func subscriptionModelMenu(providerID string, tier string, page int) map[string]any {
	subscription := subscriptionForProvider(providerID)
	models := subscriptionModelChoices(subscription)
	if len(models) == 0 {
		return map[string]any{"inline_keyboard": [][]map[string]string{
			{{"text": "Back", "callback_data": "menu:" + providerID}},
		}}
	}
	active := selection().ActiveProvider
	tiered := tier == "free" || tier == "premium"
	view := tierFilter(models, tier)
	rows := make([][]map[string]string, 0, modelPageSize+4)
	// The tier sorter sits above the unfiltered list: free ids carry the
	// ":free" suffix, everything else is premium. A tier with no members
	// keeps the buttons off instead of offering empty pages.
	freeCount := 0
	for _, model := range models {
		if freeModelID(model) {
			freeCount++
		}
	}
	if !tiered && freeCount > 0 {
		rows = append(rows, []map[string]string{
			{"text": fmt.Sprintf("Free models (%d)", freeCount), "callback_data": "provider:" + providerID + ":models:free:0"},
			{"text": fmt.Sprintf("Premium models (%d)", len(models)-freeCount), "callback_data": "provider:" + providerID + ":models:premium:0"},
		})
	}
	start, end, page, pageCount := pageSlice(len(view), page, modelPageSize)
	for _, model := range view[start:end] {
		text := model
		if active == subscription && currentModel() == model {
			text = "✓ " + model
		}
		rows = append(rows, []map[string]string{{"text": text, "callback_data": "provider:" + providerID + ":model:" + model}})
	}
	tierKey := tier
	if tierKey == "" {
		tierKey = "all"
	}
	rows = append(rows, pagerNav(page, pageCount, func(next int) string {
		return fmt.Sprintf("provider:%s:models:%s:%d", providerID, tierKey, next)
	}))
	if tiered {
		rows = append(rows, []map[string]string{{"text": fmt.Sprintf("All models (%d)", len(models)), "callback_data": "provider:" + providerID + ":models:0"}})
	}
	rows = append(rows, []map[string]string{{"text": "Back", "callback_data": "menu:" + providerID}})
	return map[string]any{"inline_keyboard": rows}
}

// subscriptionForProvider maps a profile id to its subscription marker.
func subscriptionForProvider(providerID string) string {
	switch providerID {
	case "codex":
		return llm.CodexSubscription
	case "hermes":
		return llm.HermesSubscription
	case "xai":
		return llm.XAISubscription
	case "minimax":
		return llm.MiniMaxSubscription
	case "cline":
		return llm.ClineSubscription
	case "opencode":
		return llm.OpenCodeSubscription
	case "deepseek":
		return llm.DeepSeekSubscription
	case "claude":
		return llm.ClaudeSubscription
	case "gemini":
		return llm.GeminiSubscription
	case "workbuddy":
		return llm.WorkBuddySubscription
	default:
		return ""
	}
}

func subscriptionLabel(providerID string) string {
	switch providerID {
	case "codex":
		return "Codex"
	case "hermes":
		return "Hermes"
	case "xai":
		return "xAI"
	case "minimax":
		return "MiniMax"
	case "cline":
		return "Cline"
	case "opencode":
		return "OpenCode Zen"
	case "deepseek":
		return "DeepSeek"
	case "claude":
		return "Claude"
	case "gemini":
		return "Gemini"
	case "workbuddy":
		return "WorkBuddy"
	default:
		return providerID
	}
}

func currentModel() string { return selection().Model }

func CodexMenu(authenticated bool, active string) map[string]any {
	isActive := active == llm.CodexSubscription
	var rows [][]map[string]string
	switch {
	case !authenticated:
		rows = append(rows, []map[string]string{{"text": "Sign in to ChatGPT", "callback_data": "codex:login"}})
	case !isActive:
		rows = append(rows, []map[string]string{
			{"text": "Switch to Codex", "callback_data": "codex:activate"},
			{"text": "Model", "callback_data": "provider:codex:models"},
			{"text": "Sign in again", "callback_data": "codex:login"},
		})
	default:
		rows = append(rows, []map[string]string{
			{"text": "Model", "callback_data": "provider:codex:models"},
			{"text": "Sign in again", "callback_data": "codex:login"},
		})
	}
	rows = append(rows, []map[string]string{{"text": "Back", "callback_data": "menu:hub"}})
	return map[string]any{"inline_keyboard": rows}
}

// RemoveProviderMenu lists the providers that can actually be deleted.
//
// "default" is excluded because it is the base configuration rather than a
// stored profile, and sessions may still be running against the active provider,
// so the active one is marked rather than hidden.
func RemoveProviderMenu(active string) map[string]any {
	// The same merged view the select menu uses. It listed only the runtime store
	// before, so a provider held in config.json was selectable but had no row here
	// to tap, which is the other half of removal looking broken.
	entries, current := ProviderEntries()
	rows := make([][]map[string]string, 0, len(entries)+1)
	for _, entry := range entries {
		if !entry.Removable {
			continue
		}
		label := entry.ID
		if entry.ID == current || (active != "" && entry.ID == active) {
			label = label + " (active)"
		}
		rows = append(rows, []map[string]string{{"text": label, "callback_data": "provider:remove:" + entry.ID}})
	}
	if len(rows) == 0 {
		rows = append(rows, []map[string]string{{"text": "Nothing to remove", "callback_data": "noop"}})
	}
	rows = append(rows, []map[string]string{{"text": "Provider", "callback_data": "menu:provider"}, {"text": "✕ Close", "callback_data": "close"}})
	return map[string]any{"inline_keyboard": rows}
}

// CodexMenuForTest exposes a provider screen for routing tests.
func CodexMenuForTest(authenticated bool) map[string]any { return CodexMenu(authenticated, "") }

// SubscriptionMenuForTest exposes subscriptionMenu to tests in another package.
//
// signedIn and active are passed rather than probed, because the interesting
// branches are the ones a signed-out environment never renders and a test that
// probed the real stores could only ever see the sign-in prompt.
func SubscriptionMenuForTest(label, providerID string, signedIn, active bool) map[string]any {
	return subscriptionMenu(label, signedIn, active, "provider:"+providerID)
}
