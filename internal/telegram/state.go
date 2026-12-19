package telegram

import (
	"ceraa/harness/llm"
	"ceraa/harness/tool"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// bridgeState is the bot's own runtime state: who is allowed to talk to it, which
// chat is bound to which session, which project each session works in, and which
// tools are always allowed.
//
// It deliberately holds no provider, model, reasoning or agent selection. Those
// used to be fields here, duplicating config.json, and two files with two
// precedence rules is how the menu and the run path ended up disagreeing about
// which model was serving. They live in config.json and are reached through
// providerState.
type bridgeState struct {
	mu             sync.RWMutex
	writeMu        sync.Mutex
	path           string
	loadErr        error
	AllowedUserID  int64 `json:"allowed_user_id,omitempty"`
	answerRequests map[string]answerExpectation
	// pendingUploads holds files a user sent since their last run, oldest
	// first, keyed by chat, sender, and topic. Chat alone was not enough in
	// a group: one member's file rode into the next run whoever asked for
	// it, in whichever topic, which is both a disclosure and a prompt
	// injection surface. A save notice goes to the chat as a message, which
	// the next run never sees, so without this "check that file out" resolves
	// against stale conversation instead of the file that just arrived.
	// Runtime only, never persisted: a restart drops them, and the user can
	// simply name the file again.
	pendingUploads  map[uploadKey][]uploadNote
	ActiveSessions  map[string]string `json:"active_sessions,omitempty"`
	Projects        map[string]string `json:"projects,omitempty"`
	SessionProjects map[string]string `json:"session_projects,omitempty"`
	AlwaysAllow     map[string]bool   `json:"always_allow,omitempty"`
	// AlwaysAllowSeedReset marks that the one-time reset of the old
	// fresh-install always-allow seed has run. Older builds seeded every
	// registry tool allowed, indistinguishable from a user granting all
	// tools explicitly, so a seed-identical full set is reset once and
	// this marker keeps later explicit grants from being reset again.
	AlwaysAllowSeedReset bool `json:"always_allow_seed_reset,omitempty"`
	// Timezones is what the Mini App reported per chat. Telegram carries no
	// timezone, so this is the only place it exists until a message stamps
	// it on a session.
	Timezones map[string]string `json:"timezones,omitempty"`
	// UpdateCheck persists the release-check preference. Nil means enabled, so
	// an install that predates the setting behaves as it always did.
	UpdateCheck *bool `json:"update_check,omitempty"`
	// DevMode persists the Dev Mode preference. Nil means off: clean
	// rendering (model-written summaries, no thoughts) is the default
	// for every install, including ones that predate the setting.
	DevMode *bool `json:"dev_mode,omitempty"`
	// DevModeGeneration counts Dev Mode flips. It rides into each run so a
	// flip, and only a flip, unfreezes existing sessions' tool windows on
	// their next run: declarations rebuild once with the summary field
	// matching the new mode, then freeze again. No flip, no migration.
	DevModeGeneration int `json:"dev_mode_generation,omitempty"`
	// Groups is the per-group config, keyed by chat id. Additive: a state
	// file from before group support simply has no key, and private chat
	// state is untouched by its presence.
	Groups map[string]*groupConfig `json:"groups,omitempty"`
	// KeyboardRemoved marks the one-time ReplyKeyboardRemove migration:
	// older builds attached a persistent reply keyboard, and Telegram
	// keeps showing it until a message explicitly removes it.
	KeyboardRemoved bool `json:"keyboard_removed,omitempty"`
}

var defaultState = loadBridgeState()
var forcedCompactions sync.Map

func loadBridgeState() *bridgeState {
	return loadBridgeStateFromFile(filepath.Join(paths.DataDir(), "bridge-state.json"))
}

func loadBridgeStateFromFile(path string) *bridgeState {
	state := &bridgeState{path: path, ActiveSessions: make(map[string]string), Projects: make(map[string]string), SessionProjects: make(map[string]string), AlwaysAllow: make(map[string]bool), Timezones: make(map[string]string), Groups: make(map[string]*groupConfig)}
	data, err := os.ReadFile(path)
	if err == nil {
		if unmarshalErr := json.Unmarshal(data, state); unmarshalErr != nil {
			state.loadErr = fmt.Errorf("parse bridge state: %w", unmarshalErr)
		}
		// Fold a pre-consolidation selection into config.json before dropping it.
		// Migrating on read rather than at upgrade time means an install that was
		// last written by an older build is not stranded: whichever process starts
		// first performs the move, and it is idempotent.
		if legacy, found, migErr := readLegacySelection(data); found && migErr == nil {
			if err := adoptLegacySelection(legacy); err != nil {
				state.loadErr = fmt.Errorf("migrate bridge state: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		state.loadErr = fmt.Errorf("read bridge state: %w", err)
	}
	if state.AllowedUserID < 0 {
		state.loadErr = errors.New("bridge state allowed user ID must be positive")
	}
	if state.ActiveSessions == nil {
		state.ActiveSessions = make(map[string]string)
	}
	if state.Projects == nil {
		state.Projects = make(map[string]string)
	}
	if state.Groups == nil {
		state.Groups = make(map[string]*groupConfig)
	}
	if state.SessionProjects == nil {
		state.SessionProjects = make(map[string]string)
	}
	if state.AlwaysAllow == nil {
		state.AlwaysAllow = make(map[string]bool)
	}
	// No seeding: a fresh install starts with no always-allow grants, so
	// gated tools prompt by default. Read tools stay ungated by the
	// permission policy itself, not by a seeded grant.
	state.migrateAlwaysAllow()
	if state.loadErr == nil {
		state.path = path
		state.resetSeededAlwaysAllow()
	}
	state.path = path
	return state
}

// alwaysAllowScope names one actor in one chat. Allow-always grants are
// scoped to it: approving a tool as the owner in private chat says
// nothing about a group, and nothing about any member.
func alwaysAllowScope(userID, chatID int64) string {
	return fmt.Sprintf("u%d:c%d", userID, chatID)
}

// ownerPrivateScope is the scope legacy unscoped grants migrate to: the
// owner, in their private chat (whose id is the user id). Empty when no
// owner is known yet, which keeps plain legacy keys until claim.
func (s *bridgeState) ownerPrivateScope() string {
	if s.AllowedUserID <= 0 {
		return ""
	}
	return alwaysAllowScope(s.AllowedUserID, s.AllowedUserID)
}

func alwaysAllowKey(scope, toolName string) string {
	if scope == "" {
		return toolName
	}
	return scope + "|" + toolName
}

// splitAlwaysAllowKey parses a stored key into scope and tool. A plain
// key is a legacy unscoped grant.
func splitAlwaysAllowKey(key string) (scope, toolName string) {
	if i := strings.LastIndex(key, "|"); i >= 0 {
		return key[:i], key[i+1:]
	}
	return "", key
}

// migrateAlwaysAllow rewrites legacy plain grants to owner-private scope.
// Idempotent; a no-op until an owner is known.
func (s *bridgeState) migrateAlwaysAllow() {
	scope := s.ownerPrivateScope()
	if scope == "" || s.AlwaysAllow == nil {
		return
	}
	for key, allowed := range s.AlwaysAllow {
		if !allowed {
			continue
		}
		if existing, toolName := splitAlwaysAllowKey(key); existing == "" {
			s.AlwaysAllow[alwaysAllowKey(scope, toolName)] = true
			delete(s.AlwaysAllow, key)
		}
	}
}

// resetSeededAlwaysAllow removes the old fresh-install seed once. Older
// builds granted every registry tool in owner-private scope (plain keys
// before an owner was known), which silently disabled permission prompts
// and is indistinguishable from a user explicitly granting every tool.
// A seed-identical full set is therefore reset with a log notice; the
// user can re-grant explicitly and the marker keeps that choice. A
// partial set is left alone: the user has interacted with the list, and
// revoking possibly explicit grants would be worse than the remainder.
// Grants in other scopes are never touched.
func (s *bridgeState) resetSeededAlwaysAllow() {
	if s.AlwaysAllowSeedReset {
		return
	}
	s.AlwaysAllowSeedReset = true
	scope := s.ownerPrivateScope()
	tools := tool.DefaultRegistry().All()
	seeded := len(tools) > 0
	for _, t := range tools {
		if !s.AlwaysAllow[alwaysAllowKey(scope, t.Name())] {
			seeded = false
			break
		}
	}
	if seeded {
		for _, t := range tools {
			delete(s.AlwaysAllow, alwaysAllowKey(scope, t.Name()))
		}
		logger.Warn("always-allow grants reset: this install carried the old fresh-install seed that pre-approved every tool; gated tools will prompt until re-granted explicitly")
	}
	if err := s.save(); err != nil {
		logger.Warn("always-allow seed reset not persisted: " + err.Error())
	}
}

// legacySelection is the provider and model state an older bridge-state.json held.
type legacySelection struct {
	Provider         string                            `json:"provider"`
	Model            string                            `json:"model"`
	Agent            string                            `json:"agent"`
	Reasoning        string                            `json:"reasoning"`
	ProviderProfiles map[string]config.ProviderProfile `json:"provider_profiles"`
}

// readLegacySelection reports whether an old bridge-state.json carried a selection
// this build should adopt.
//
// The test is the identifying key, not the full retired set. An install only ever
// wrote the fields the user had actually set, so requiring all seven rejected the
// exact file this migration exists for: a live bridge-state holding only
// `provider`, `provider_profiles` and `agent` looked like a new file and the
// selection was silently dropped, leaving the bot on the default provider.
func readLegacySelection(data []byte) (legacySelection, bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return legacySelection{}, false, err
	}
	_, hasProvider := raw["provider"]
	_, hasProfiles := raw["provider_profiles"]
	if !hasProvider && !hasProfiles {
		return legacySelection{}, false, nil
	}
	var legacy legacySelection
	if err := json.Unmarshal(data, &legacy); err != nil {
		return legacySelection{}, false, err
	}
	return legacy, true, nil
}

// adoptLegacySelection writes a pre-consolidation selection into config.json.
//
// It only fills values config does not already have, so re-running it can never
// clobber a choice the user has since made through the consolidated path.
func adoptLegacySelection(legacy legacySelection) error {
	return providers.store.Update(func(cfg *config.Config) error {
		if cfg.ProviderProfiles == nil {
			cfg.ProviderProfiles = map[string]config.ProviderProfile{}
		}
		// A legacy profile literally named "default" is preserved under a named
		// id; there is no default profile in the consolidated config.
		legacyDefaultID := ""
		if profile, ok := legacy.ProviderProfiles["default"]; ok {
			for name, existing := range cfg.ProviderProfiles {
				if existing.URL == profile.URL && existing.Model == profile.Model && existing.APIKey == profile.APIKey && existing.Subscription == profile.Subscription {
					legacyDefaultID = name
					break
				}
			}
			if legacyDefaultID == "" {
				if _, exists := cfg.ProviderProfiles["config"]; !exists {
					legacyDefaultID = "config"
				} else {
					for i := 2; ; i++ {
						candidate := "config-" + strconv.Itoa(i)
						if _, exists := cfg.ProviderProfiles[candidate]; !exists {
							legacyDefaultID = candidate
							break
						}
					}
				}
				cfg.ProviderProfiles[legacyDefaultID] = profile
			}
		}
		if strings.TrimSpace(cfg.ActiveProvider) == "" || strings.TrimSpace(cfg.ActiveProvider) == "default" {
			if strings.TrimSpace(legacy.Provider) == "default" && legacyDefaultID != "" {
				cfg.ActiveProvider = legacyDefaultID
			} else if strings.TrimSpace(legacy.Provider) != "" && strings.TrimSpace(legacy.Provider) != "default" {
				cfg.ActiveProvider = strings.TrimSpace(legacy.Provider)
			} else if strings.TrimSpace(cfg.ActiveProvider) == "default" {
				cfg.ActiveProvider = legacyDefaultID
			}
		}
		if strings.TrimSpace(cfg.Model) == "" && strings.TrimSpace(legacy.Model) != "" {
			cfg.Model = strings.TrimSpace(legacy.Model)
		}
		if strings.TrimSpace(cfg.Agent) == "" && strings.TrimSpace(legacy.Agent) != "" {
			cfg.Agent = strings.TrimSpace(legacy.Agent)
		}
		if strings.TrimSpace(cfg.Reasoning) == "" && strings.TrimSpace(legacy.Reasoning) != "" {
			cfg.Reasoning = strings.TrimSpace(legacy.Reasoning)
		}
		for name, profile := range legacy.ProviderProfiles {
			if name == "default" {
				continue
			}
			if _, exists := cfg.ProviderProfiles[name]; !exists {
				cfg.ProviderProfiles[name] = profile
			}
		}
		return nil
	})
}

func (s *bridgeState) save() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.RLock()
	data, err := json.MarshalIndent(s, "", "  ")
	path := s.path
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bridge-state-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (s *bridgeState) sessionID(chatID int64) string {
	key := strconv.FormatInt(chatID, 10)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id := s.ActiveSessions[key]; id != "" {
		return id
	}
	return key
}

// activeSessionIDs snapshots the chat to session binding for background
// sweeps. A copy rather than the live map, so a sweep never holds the state
// lock across session I/O and a /new mid-sweep is picked up next pass.
func (s *bridgeState) activeSessionIDs() map[int64]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[int64]string, len(s.ActiveSessions))
	for key, sessionID := range s.ActiveSessions {
		chatID, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			continue
		}
		out[chatID] = sessionID
	}
	return out
}

func (s *bridgeState) setSession(chatID int64, sessionID string) error {
	key := strconv.FormatInt(chatID, 10)
	s.mu.Lock()
	s.ActiveSessions[key] = sessionID
	if root := s.Projects[key]; root != "" {
		s.SessionProjects[sessionID] = root
	}
	s.mu.Unlock()
	return s.save()
}

// forgetSessions drops every binding to a deleted session: private
// chats get a fresh session id so the deleted id is never reused, group
// topics lose their binding so the next message creates a fresh group
// session, and per-session project pins go with the session.
func (s *bridgeState) forgetSessions(ids []string) error {
	deleted := map[string]bool{}
	for _, id := range ids {
		deleted[id] = true
	}
	s.mu.Lock()
	changed := false
	for chat, id := range s.ActiveSessions {
		if deleted[id] {
			s.ActiveSessions[chat] = fmt.Sprintf("tg-%d", time.Now().UnixNano())
			changed = true
		}
	}
	for id := range s.SessionProjects {
		if deleted[id] {
			delete(s.SessionProjects, id)
			changed = true
		}
	}
	for _, group := range s.Groups {
		if group == nil {
			continue
		}
		for topic, id := range group.Sessions {
			if deleted[id] {
				delete(group.Sessions, topic)
				changed = true
			}
		}
	}
	s.mu.Unlock()
	if !changed {
		return nil
	}
	return s.save()
}

func configuredWorkspaceRoot() string {
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		return config.DefaultConfig().WorkspaceRootPath()
	}
	return cfg.WorkspaceRootPath()
}

func validateWorkspaceProject(root string) (string, error) {
	workspace := configuredWorkspaceRoot()
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return "", fmt.Errorf("create workspace root: %w", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", errors.New("project must be an existing directory")
	}
	workspaceReal, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	projectReal, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve project: %w", err)
	}
	rel, err := filepath.Rel(workspaceReal, projectReal)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("project must be inside workspace root %s", workspace)
	}
	return abs, nil
}

func (s *bridgeState) project(chatID int64) string {
	key := strconv.FormatInt(chatID, 10)
	s.mu.RLock()
	value := s.Projects[key]
	s.mu.RUnlock()
	if value == "" {
		return configuredWorkspaceRoot()
	}
	valid, err := validateWorkspaceProject(value)
	if err != nil {
		return configuredWorkspaceRoot()
	}
	return valid
}

func (s *bridgeState) setProject(chatID int64, root string) error {
	abs, err := validateWorkspaceProject(root)
	if err != nil {
		return err
	}
	key := strconv.FormatInt(chatID, 10)
	s.mu.Lock()
	s.Projects[key] = abs
	sessionID := s.ActiveSessions[key]
	if sessionID == "" {
		sessionID = key
	}
	s.SessionProjects[sessionID] = abs
	s.mu.Unlock()
	return s.save()
}

func (s *bridgeState) projectForSession(sessionID string) string {
	s.mu.RLock()
	root := s.SessionProjects[sessionID]
	s.mu.RUnlock()
	if root == "" {
		return configuredWorkspaceRoot()
	}
	valid, err := validateWorkspaceProject(root)
	if err != nil {
		return configuredWorkspaceRoot()
	}
	return valid
}

func (s *bridgeState) timezone(chatID int64) string {
	key := strconv.FormatInt(chatID, 10)
	s.mu.RLock()
	value := s.Timezones[key]
	s.mu.RUnlock()
	return value
}

// chatIDForSession finds the chat bound to a session, the reverse of
// sessionID. A tg-<timestamp> id carries no chat, so this binding is
// the only place the association exists; 0 means unbound or unknown,
// and callers must treat that as no scope rather than guessing one.
func (s *bridgeState) chatIDForSession(sessionID string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, id := range s.ActiveSessions {
		if id == sessionID {
			chatID, err := strconv.ParseInt(key, 10, 64)
			if err == nil {
				return chatID
			}
			return 0
		}
	}
	if chatID, err := strconv.ParseInt(sessionID, 10, 64); err == nil {
		return chatID
	}
	return 0
}

// timezoneForSession finds the zone reported for whichever chat is bound to
// the session, since a run only knows its session id.
func (s *bridgeState) timezoneForSession(sessionID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, id := range s.ActiveSessions {
		if id == sessionID {
			return s.Timezones[key]
		}
	}
	return ""
}

func (s *bridgeState) setTimezone(chatID int64, tz string) error {
	key := strconv.FormatInt(chatID, 10)
	s.mu.Lock()
	s.Timezones[key] = tz
	s.mu.Unlock()
	return s.save()
}

// setAlwaysAllow records a grant in owner-private scope. Surfaces that
// know a narrower actor+chat scope use setAlwaysAllowScoped.
func (s *bridgeState) setAlwaysAllow(toolName string, allowed bool) error {
	return s.setAlwaysAllowScoped(s.ownerPrivateScope(), toolName, allowed)
}

func (s *bridgeState) setAlwaysAllowScoped(scope, toolName string, allowed bool) error {
	s.mu.Lock()
	if s.AlwaysAllow == nil {
		s.AlwaysAllow = make(map[string]bool)
	}
	if allowed {
		s.AlwaysAllow[alwaysAllowKey(scope, toolName)] = true
	} else {
		delete(s.AlwaysAllow, alwaysAllowKey(scope, toolName))
	}
	s.mu.Unlock()
	return s.save()
}

func (s *bridgeState) alwaysAllowed(toolName string) bool {
	return s.alwaysAllowedScoped(s.ownerPrivateScope(), toolName)
}

func (s *bridgeState) alwaysAllowedScoped(scope, toolName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.AlwaysAllow[alwaysAllowKey(scope, toolName)]
}

// updateCheckEnabled reports whether the startup release check may run. The
// environment override is consulted by the caller, not here: this answers
// what the file says, and the caller layers the machine policy over it.
func (s *bridgeState) updateCheckEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.UpdateCheck == nil || *s.UpdateCheck
}

// devModeEnabled reports the persisted Dev Mode preference, nil meaning off.
func (s *bridgeState) devModeEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.DevMode != nil && *s.DevMode
}

func (s *bridgeState) setDevMode(enabled bool) error {
	s.mu.Lock()
	changed := (s.DevMode == nil && enabled) || (s.DevMode != nil && *s.DevMode != enabled)
	s.DevMode = &enabled
	if changed {
		s.DevModeGeneration++
	}
	s.mu.Unlock()
	return s.save()
}

// devModeGeneration reports the flip counter runs carry into the coordinator.
func (s *bridgeState) devModeGeneration() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.DevModeGeneration
}

func (s *bridgeState) setUpdateCheck(enabled bool) error {
	s.mu.Lock()
	s.UpdateCheck = &enabled
	s.mu.Unlock()
	return s.save()
}

// values reports the runtime model and agent mode.
//
// Two values rather than three: the third used to be the response variant, a
// compaction tuning knob presented as a writing style, and it was removed.
func (s *bridgeState) values() (string, string) {
	return providers.modelAndAgent()
}

// reasoning returns the runtime reasoning level, empty when the provider's own
// default should apply.
func (s *bridgeState) reasoning() string {
	return providers.reasoning()
}

// setReasoning records the runtime reasoning level. An empty value clears it and
// restores the provider default.
func (s *bridgeState) setReasoning(level string) error {
	level = strings.TrimSpace(level)
	if level != "" && !llm.ReasonLevel(level).Valid() {
		return errors.New("unknown reasoning level " + level)
	}
	return providers.setReasoning(level)
}

func (s *bridgeState) provider() string {
	return providers.active()
}

func (s *bridgeState) allowedUserID() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.AllowedUserID
}

func (s *bridgeState) claimAllowedUserID(id int64) (bool, error) {
	if id <= 0 {
		return false, errors.New("Telegram user ID must be positive")
	}
	s.mu.Lock()
	if s.AllowedUserID != 0 && s.AllowedUserID != id {
		s.mu.Unlock()
		return false, nil
	}
	s.AllowedUserID = id
	s.migrateAlwaysAllow()
	s.mu.Unlock()
	s.resetSeededAlwaysAllow()
	if err := s.save(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *bridgeState) providerProfiles() map[string]config.ProviderProfile {
	return providers.profiles()
}

func (s *bridgeState) setProvider(provider string) error {
	return providers.setActive(provider)
}

func (s *bridgeState) setProviderProfile(name string, profile config.ProviderProfile) error {
	return providers.setProfile(name, profile)
}

// removeProviderProfile deletes a stored profile.
func (s *bridgeState) removeProviderProfile(name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, errors.New("provider name is empty")
	}
	return providers.removeProfile(name)
}

// activeProviderProfile returns the profile backing the active provider, and
// whether one was found.
//
// The runtime model override is deliberately not consulted here: it is empty
// unless the user set one, so reading it alone reports a blank model and hides
// which model is actually answering.
func (s *bridgeState) activeProviderProfile() (string, config.ProviderProfile, bool) {
	return providers.activeProfile()
}

func (s *bridgeState) setModel(model string) error {
	return providers.setModel(model)
}

func (s *bridgeState) setAgent(agent string) error {
	return providers.setAgent(agent)
}

func requestForcedCompaction(sessionID string) {
	forcedCompactions.Store(sessionID, true)
}

func consumeForcedCompaction(sessionID string) bool {
	_, loaded := forcedCompactions.LoadAndDelete(sessionID)
	return loaded
}

// answerExpectation is where a typed answer is expected, and which session
// asked. The session matters now that a group run's question is answered in
// the owner's private chat: the chat that types the answer is not the chat
// whose session is waiting.
type answerExpectation struct {
	chatID int64
	// userID is who may answer. A question for a group run is answered in
	// the owner's private chat, so chat alone would let any sender who can
	// reach that chat answer it; zero means a legacy expectation with no
	// recorded answerer, matched on chat only.
	userID    int64
	sessionID string
}

// awaitingAnswer records that the user's next plain message answers a question
// rather than starting a new task. Without this, a typed answer would be run as
// if it were a prompt.
func (s *bridgeState) expectAnswer(requestID string, chatID int64) {
	s.expectAnswerForSession(requestID, chatID, 0, "")
}

func (s *bridgeState) expectAnswerForSession(requestID string, chatID, userID int64, sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answerRequests == nil {
		s.answerRequests = make(map[string]answerExpectation)
	}
	s.answerRequests[requestID] = answerExpectation{chatID: chatID, userID: userID, sessionID: sessionID}
}

// clearAnswer forgets the typed-answer expectation for one request. A
// question can be resolved without a typed reply - a button tap, a timeout,
// /stop - and the expectation would otherwise linger and eat the next plain
// message as a stale answer.
func (s *bridgeState) clearAnswer(requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.answerRequests, requestID)
}

// takeAnswer returns the chat a typed answer belongs to, and clears it so a
// second message is treated as a task again.
func (s *bridgeState) takeAnswer(chatID int64) (string, bool) {
	requestID, _, ok := s.takeAnswerSession(chatID, 0)
	return requestID, ok
}

// takeAnswerSession also returns the asking session, empty when the
// expectation predates session recording and the chat's own session applies.
// A recorded answerer must match: another sender's message in the same chat
// is a task, not the answer, and the expectation stays armed for its owner.
func (s *bridgeState) takeAnswerSession(chatID, userID int64) (string, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for requestID, want := range s.answerRequests {
		if want.chatID == chatID && (want.userID == 0 || want.userID == userID) {
			delete(s.answerRequests, requestID)
			return requestID, want.sessionID, true
		}
	}
	return "", "", false
}

// uploadContext renders waiting uploads as a prompt prefix. It names the
// saved path every time, because the run needs something it can hand to read,
// not just the knowledge that a file exists.
// uploadKey binds a pending upload to the chat, sender, and topic it
// arrived in. Only that sender's next run in that topic sees the file.
type uploadKey struct {
	chatID   int64
	userID   int64
	threadID int
}

func uploadContext(key uploadKey) string {
	notes := defaultState.takeUploads(key)
	if len(notes) == 0 {
		return ""
	}
	var lines []string
	for _, note := range notes {
		line := note.kind + " " + note.path
		if note.name != "" {
			line = note.kind + " " + note.name + " saved at " + note.path
		}
		if note.kind == "photo" {
			line += " (read the file to see it)"
		}
		if note.kind == "voice" || note.kind == "audio" {
			line += " (transcription is not available; ask the user for text if you need its content)"
		}
		if note.kind == "video" || note.kind == "animation" {
			line += " (this run cannot watch it; process it with shell tools like ffmpeg if you need its content)"
		}
		lines = append(lines, "- "+line)
	}
	context := "[Files the user sent since your last reply, oldest first. " +
		"The last one is the most recent, and a bare \"that file\" or \"it\" " +
		"in the message below most plausibly means it unless the user names " +
		"something else.]\n" + strings.Join(lines, "\n")
	return context
}

// withUploadContext prefixes a prompt with the sender's waiting uploads
// in this chat and topic, if any.
func withUploadContext(key uploadKey, prompt string) string {
	if context := uploadContext(key); context != "" {
		return context + "\n\n" + prompt
	}
	return prompt
}

// uploadNote is one file the user sent that no run has seen yet.
type uploadNote struct {
	// kind is photo, document or voice, the words the save notice used.
	kind string
	// path is where the file was saved on disk.
	path string
	// name is the sender's filename, empty for photos and voice notes.
	name string
}

// maxPendingUploads bounds the notes kept per sender and topic. Uploads
// without a following prompt are abandoned, and an unbounded list would let
// them pile up across a session of pure file drops.
const maxPendingUploads = 5

// noteUpload records that a file arrived and is waiting for its sender's
// next prompt in the same chat and topic.
func (s *bridgeState) noteUpload(key uploadKey, kind, path, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingUploads == nil {
		s.pendingUploads = make(map[uploadKey][]uploadNote)
	}
	notes := append(s.pendingUploads[key], uploadNote{kind: kind, path: path, name: name})
	if len(notes) > maxPendingUploads {
		notes = notes[len(notes)-maxPendingUploads:]
	}
	s.pendingUploads[key] = notes
}

// takeUploads returns the waiting files, oldest first, and clears them so the
// next prompt is not told about the same upload twice.
func (s *bridgeState) takeUploads(key uploadKey) []uploadNote {
	s.mu.Lock()
	defer s.mu.Unlock()
	notes := s.pendingUploads[key]
	delete(s.pendingUploads, key)
	return notes
}

// claimKeyboardRemoval reports true exactly once per install: the first
// authorised private message after the keyboard was retired sends the
// removal, and the persisted marker keeps it from repeating.
func (s *bridgeState) claimKeyboardRemoval() bool {
	s.mu.Lock()
	if s.KeyboardRemoved {
		s.mu.Unlock()
		return false
	}
	s.KeyboardRemoved = true
	s.mu.Unlock()
	_ = s.save()
	return true
}
