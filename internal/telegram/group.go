package telegram

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"ceraa/harness/goal"
	"ceraa/harness/sessionstore"
	"ceraa/harness/todo"
	"ceraa/internal/auditlog"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/telegram/menus"
)

// Group support.
//
// The private chat is the owner's alone, so every message there is a task.
// A group is the opposite: many people, most messages not for the bot, and
// the run spends the owner's provider budget. So a group is inert until the
// owner approves it, silent unless addressed (mention, reply, command) or
// the owner turns answer-all on, capped per day, and rate limited. Anything
// that touches credentials, sessions outside the group, or the process
// itself stays owner-only, and permission prompts for a group run go to the
// owner's private chat, never to the group.
//
// Sessions: one per group, one per forum topic inside it. Runs serialize
// per group chat (the existing chat queue), so two topics never race the
// renderer, the active-run registry, or each other; each queued prompt
// carries the session it was accepted for, so a topic switch or /new while
// a run waits cannot move it.

// defaultGroupDailyCap bounds accepted group runs per local day when the
// owner has not set a cap. Runs, not tokens: a run is what the bridge
// accepts and can count exactly at the gate, while token spend is only
// known after the fact and varies by provider. Fifty is a busy group day
// that still bounds a runaway loop to a number the owner chose to allow.
const defaultGroupDailyCap = 50

// groupRateLimit bounds accepted group runs in any rolling minute. The
// queue already serializes execution; this bounds how deep the queue can
// grow from a burst, which is the shape abuse and accidents both take.
const (
	groupRateLimit  = 10
	groupRateWindow = time.Minute
)

// groupConfig is one group's persisted state. Approved is the owner's
// decision, Present is whether the bot is currently in the chat, and
// Disabled is the owner switching it off without revoking approval.
// Suspended is approval revoked by removal: membership may change while
// the bot is away, so a re-add never revives approval or the old session
// binding on its own. The owner re-enables, and the group starts fresh.
type groupConfig struct {
	Title     string `json:"title,omitempty"`
	Approved  bool   `json:"approved,omitempty"`
	Disabled  bool   `json:"disabled,omitempty"`
	Present   bool   `json:"present,omitempty"`
	Suspended bool   `json:"suspended,omitempty"`
	// AnswerAll drops the addressing requirement: every member message is
	// a prompt. Owner-set only, off by default.
	AnswerAll bool `json:"answer_all,omitempty"`
	// DetailedActivity is the owner's opt-in to detailed run activity in
	// front of members: model-written tool summaries and live answer
	// previews. Off by default, so a group sees generic action lines and
	// the final answer only. Owner-set only (/group detail on|off).
	DetailedActivity bool `json:"detailed_activity,omitempty"`
	// DailyCap is accepted runs per local day. Zero means the default,
	// negative means unlimited, both spelled out wherever it is shown.
	DailyCap int `json:"daily_cap,omitempty"`
	// Sessions maps a topic key ("0" for the group itself, else the
	// message_thread_id) to the session bound to it.
	Sessions map[string]string `json:"sessions,omitempty"`
	// ArchivedSessions holds bindings retired by removal, by topic key.
	// The sessions themselves stay in the store for the owner (private
	// chat and Mini App); they are never rebound to the group, whose
	// membership may no longer be the audience that produced them.
	ArchivedSessions map[string]string `json:"archived_sessions,omitempty"`
	// UsageDay and UsageRuns are the daily counter. The day is the local
	// calendar date, so rollover is a string compare, not a timer.
	UsageDay  string `json:"usage_day,omitempty"`
	UsageRuns int    `json:"usage_runs,omitempty"`
	// CapNotifiedDay records the day the cap message was sent, so the
	// group hears it once and then gets silence until rollover.
	CapNotifiedDay string `json:"cap_notified_day,omitempty"`
}

// enabled reports whether the group may run tasks right now.
func (g *groupConfig) enabled() bool {
	return g != nil && g.Approved && g.Present && !g.Disabled
}

func copyStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// suspendOnRemoval revokes approval when the bot leaves or is kicked.
// Membership may change while it is away, so neither approval nor the
// session binding nor answer-all survives removal. Bindings archive for
// the owner; the group itself starts a fresh session on re-enable.
func (g *groupConfig) suspendOnRemoval() {
	if g.Approved || len(g.Sessions) > 0 {
		g.Suspended = true
	}
	g.Approved = false
	g.AnswerAll = false
	if len(g.Sessions) > 0 {
		if g.ArchivedSessions == nil {
			g.ArchivedSessions = make(map[string]string)
		}
		for k, v := range g.Sessions {
			g.ArchivedSessions[k] = v
		}
		g.Sessions = make(map[string]string)
	}
}

// capLimit resolves the stored cap: zero is the default, negative is
// unlimited (reported as -1).
func (g *groupConfig) capLimit() int {
	if g == nil || g.DailyCap == 0 {
		return defaultGroupDailyCap
	}
	return g.DailyCap
}

// groupKey is the bridge-state map key for a group chat.
func groupKey(chatID int64) string { return strconv.FormatInt(chatID, 10) }

// topicKey is the Sessions map key for one topic, "0" for the group itself.
func topicKey(threadID int) string { return strconv.Itoa(threadID) }

// groupSnapshot is a copy of one group for readers outside the state lock.
type groupSnapshot struct {
	ChatID int64
	Config groupConfig
}

// group returns a copy of the group's config, or nil when unknown.
func (s *bridgeState) group(chatID int64) *groupConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	g := s.Groups[groupKey(chatID)]
	if g == nil {
		return nil
	}
	cp := *g
	cp.Sessions = copyStringMap(g.Sessions)
	cp.ArchivedSessions = copyStringMap(g.ArchivedSessions)
	return &cp
}

// mutateGroup applies fn to the group, creating it when absent, and
// persists. Every group write goes through here so no caller holds the
// state lock across a save.
func (s *bridgeState) mutateGroup(chatID int64, title string, fn func(*groupConfig)) error {
	s.mu.Lock()
	if s.Groups == nil {
		s.Groups = make(map[string]*groupConfig)
	}
	g := s.Groups[groupKey(chatID)]
	if g == nil {
		g = &groupConfig{}
		s.Groups[groupKey(chatID)] = g
	}
	if title != "" {
		g.Title = title
	}
	if g.Sessions == nil {
		g.Sessions = make(map[string]string)
	}
	fn(g)
	s.mu.Unlock()
	return s.save()
}

// listGroups snapshots every known group, enabled first, then by title, so
// the Mini App order is stable between loads.
func (s *bridgeState) listGroups() []groupSnapshot {
	s.mu.RLock()
	out := make([]groupSnapshot, 0, len(s.Groups))
	for key, g := range s.Groups {
		chatID, err := strconv.ParseInt(key, 10, 64)
		if err != nil || g == nil {
			continue
		}
		cp := *g
		cp.Sessions = copyStringMap(g.Sessions)
		cp.ArchivedSessions = copyStringMap(g.ArchivedSessions)
		out = append(out, groupSnapshot{ChatID: chatID, Config: cp})
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Config.enabled() != out[j].Config.enabled() {
			return out[i].Config.enabled()
		}
		if out[i].Config.Title != out[j].Config.Title {
			return out[i].Config.Title < out[j].Config.Title
		}
		return out[i].ChatID < out[j].ChatID
	})
	return out
}

// migrateGroup rebinds a group's config, sessions, and chat-keyed state
// from the old chat id to the supergroup id Telegram issued. The session
// history itself is keyed by session id, not chat, so nothing moves there;
// what must not be lost is the mapping that finds it again.
func (s *bridgeState) migrateGroup(oldID, newID int64) bool {
	if oldID == 0 || newID == 0 || oldID == newID {
		return false
	}
	s.mu.Lock()
	g := s.Groups[groupKey(oldID)]
	if g == nil {
		s.mu.Unlock()
		return false
	}
	if existing := s.Groups[groupKey(newID)]; existing != nil && existing != g {
		// The new id already has a config (a my_chat_member beat the
		// migration message). The old config carries approval, sessions,
		// and usage, so it wins; the newcomer only proves presence.
		g.Present = g.Present || existing.Present
		if g.Title == "" {
			g.Title = existing.Title
		}
	}
	if s.Groups == nil {
		s.Groups = make(map[string]*groupConfig)
	}
	s.Groups[groupKey(newID)] = g
	delete(s.Groups, groupKey(oldID))
	for _, m := range []map[string]string{s.ActiveSessions, s.Projects, s.Timezones} {
		if v, ok := m[groupKey(oldID)]; ok {
			if _, taken := m[groupKey(newID)]; !taken {
				m[groupKey(newID)] = v
			}
			delete(m, groupKey(oldID))
		}
	}
	s.mu.Unlock()
	if err := s.save(); err != nil {
		logger.Warn("telegram: group migration save failed: " + err.Error())
	}
	return true
}

// botIdentity is who the bot is, from getMe. Group gating needs the id
// (reply-to-bot, text mentions) and the username (mention and command
// addressing). Private chat needs neither, so a getMe failure degrades
// groups, never the owner's chat.
type botIdentity struct {
	ID       int64
	Username string
	// CanReadAllGroupMessages is nil when getMe did not report it (older
	// local Bot API servers). False means privacy mode is on.
	CanReadAllGroupMessages *bool
	CanJoinGroups           *bool
}

// privacyHint is the short welcome addendum when privacy mode is known on:
// mention and reply still work, full chat needs it off plus a re-add.
func privacyHint() string {
	id := botSelf()
	if id.CanReadAllGroupMessages != nil && !*id.CanReadAllGroupMessages {
		return " Privacy mode is on, so mention or reply to reach me; for full chat the owner turns it off in BotFather (/setprivacy) and re-adds me."
	}
	return ""
}

var currentBotIdentity atomic.Value // botIdentity

func botSelf() botIdentity {
	if v := currentBotIdentity.Load(); v != nil {
		if id, ok := v.(botIdentity); ok {
			return id
		}
	}
	return botIdentity{}
}

func setBotIdentity(id botIdentity) {
	id.Username = strings.TrimPrefix(strings.TrimSpace(id.Username), "@")
	currentBotIdentity.Store(id)
}

// fetchBotIdentity asks Telegram who the bot is.
func fetchBotIdentity(token string) (botIdentity, error) {
	resp, err := telegramClient.Get(api("getMe", token))
	if err != nil {
		return botIdentity{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return botIdentity{}, err
	}
	var out struct {
		Ok          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			ID                      int64  `json:"id"`
			Username                string `json:"username"`
			CanReadAllGroupMessages *bool  `json:"can_read_all_group_messages"`
			CanJoinGroups           *bool  `json:"can_join_groups"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return botIdentity{}, err
	}
	if !out.Ok || out.Result.ID == 0 {
		return botIdentity{}, fmt.Errorf("getMe: %s", out.Description)
	}
	return botIdentity{ID: out.Result.ID, Username: out.Result.Username, CanReadAllGroupMessages: out.Result.CanReadAllGroupMessages, CanJoinGroups: out.Result.CanJoinGroups}, nil
}

// startBotIdentity resolves the bot identity in the background, retrying
// with backoff. Until it lands, group mentions cannot be verified and
// groups stay silent; the private chat is unaffected either way.
func startBotIdentity(token string) {
	go func() {
		delay := 2 * time.Second
		for {
			id, err := fetchBotIdentity(token)
			if err == nil {
				setBotIdentity(id)
				privacy := "unknown"
				if id.CanReadAllGroupMessages != nil {
					if *id.CanReadAllGroupMessages {
						privacy = "off"
					} else {
						privacy = "on"
					}
				}
				logger.Info(fmt.Sprintf("telegram: bot identity @%s (%d), privacy mode %s", id.Username, id.ID, privacy))
				return
			}
			logger.Warn("telegram: getMe failed, group addressing degraded until it succeeds: " + err.Error())
			if !sleepCtx(shutdown, delay) {
				return
			}
			if delay < time.Minute {
				delay *= 2
			}
		}
	}()
}

// resolvedOwnerID is the allow id Run resolved from env, config, and state.
// Group code outside the poll loop (permission routing, callbacks) needs it
// without threading it through every handler.
var resolvedOwnerID atomic.Int64

func setResolvedOwnerID(id int64) {
	if id > 0 {
		resolvedOwnerID.Store(id)
	}
}

func ownerID() int64 {
	if id := resolvedOwnerID.Load(); id > 0 {
		return id
	}
	return defaultState.allowedUserID()
}

// groupThreads remembers the topic each group chat last spoke from, for
// synchronous command replies only: they run on the poll loop, where the
// last writer is the message being answered. A run never resolves its
// topic here. It carries the topic it was accepted for (or its session
// binding's), because last-writer routing sent one topic's tool lines,
// preview, and answer into another whenever a message landed mid-run.
var groupThreads sync.Map // int64 chatID -> int threadID

func noteGroupThread(chatID int64, threadID int) {
	if chatID < 0 {
		groupThreads.Store(chatID, threadID)
	}
}

func groupThreadFor(chatID int64) int {
	if chatID >= 0 {
		return 0
	}
	if v, ok := groupThreads.Load(chatID); ok {
		if threadID, ok := v.(int); ok {
			return threadID
		}
	}
	return 0
}

// isGroupChat reports whether a chat type is a group the bot can serve.
// Channels are not: a channel post has no sender to gate on.
func isGroupChat(chatType string) bool {
	return chatType == "group" || chatType == "supergroup"
}

// utf16Slice returns the substring an entity spans. Entity offsets count
// UTF-16 code units; converting through utf16 is the only slicing that
// survives an emoji or other astral character before the span.
func utf16Slice(text string, offset, length int) string {
	units := utf16.Encode([]rune(text))
	if offset < 0 || length < 0 || offset > len(units) {
		return ""
	}
	end := offset + length
	if end > len(units) {
		end = len(units)
	}
	return string(utf16.Decode(units[offset:end]))
}

// stripUTF16Spans removes the given entity spans from text, highest offset
// first so earlier spans keep their coordinates.
func stripUTF16Spans(text string, spans []tgEntity) string {
	if len(spans) == 0 {
		return text
	}
	units := utf16.Encode([]rune(text))
	sorted := append([]tgEntity(nil), spans...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Offset > sorted[j].Offset })
	for _, span := range sorted {
		if span.Offset < 0 || span.Length < 0 || span.Offset > len(units) {
			continue
		}
		end := span.Offset + span.Length
		if end > len(units) {
			end = len(units)
		}
		units = append(units[:span.Offset], units[end:]...)
	}
	return string(utf16.Decode(units))
}

// mentionSpans returns the entities that mention the bot: a plain mention
// whose text is the bot username, or a text_mention carrying the bot id.
// Entities only, never a substring search: a member quoting "@bot" inside a
// code span or another word is not addressing the bot.
func mentionSpans(text string, entities []tgEntity, self botIdentity) []tgEntity {
	var spans []tgEntity
	for _, e := range entities {
		switch e.Type {
		case "mention":
			if self.Username == "" {
				continue
			}
			if strings.EqualFold(utf16Slice(text, e.Offset, e.Length), "@"+self.Username) {
				spans = append(spans, e)
			}
		case "text_mention":
			if e.User != nil && self.ID != 0 && e.User.ID == self.ID {
				spans = append(spans, e)
			}
		}
	}
	return spans
}

// parseGroupCommand reads a leading /command, with its optional @target.
// addressed reports whether the command names this bot. A bare command in a
// group is delivered to every bot in it, so it is not addressed here; the
// welcome message and help say to use the @ form. While the bot username is
// unknown (getMe has not landed), any command form is accepted in an
// enabled group rather than locking the owner out of their own group.
func parseGroupCommand(text string, self botIdentity) (name, args string, isCommand, addressed bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false, false
	}
	head, rest, _ := strings.Cut(trimmed, " ")
	head = strings.TrimPrefix(head, "/")
	name, target, hasTarget := strings.Cut(head, "@")
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", "", false, false
	}
	args = strings.TrimSpace(rest)
	switch {
	case self.Username == "":
		addressed = true
	case !hasTarget:
		addressed = false
	default:
		addressed = strings.EqualFold(target, self.Username)
	}
	return name, args, true, addressed
}

// senderLabel names a group sender for the prompt prefix, in a form the
// sender cannot forge. The role and the numeric id come first and are
// bridge-written; the display name follows, stripped of every character
// that could close the label or fake its structure. A member who renames
// themselves "Ada (owner)" or "[owner: Ada#4242]" still reads as a member
// with their own id, because the name is the last, inert part.
func senderLabel(from tgUser, isOwner bool) string {
	name := strings.TrimSpace(from.FirstName + " " + from.LastName)
	if name == "" && from.Username != "" {
		name = "@" + from.Username
	}
	if name == "" {
		name = "Member"
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '[', ']', '(', ')', ':', '#', '\n', '\r':
			return ' '
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		name = "Member"
	}
	role := "member"
	if isOwner {
		role = "owner"
	}
	return fmt.Sprintf("%s:%s#%d", role, name, from.ID)
}

// forwardedNote marks forwarded content in the prompt prefix. From is the
// forwarder and the only authenticated sender; the origin is where the
// content came from, so a member forwarding the owner's words must not
// read as the owner speaking. The note says so in bridge-written text the
// forwarder cannot edit.
func forwardedNote(msg *tgMessage) string {
	if msg == nil || (msg.ForwardOrigin == nil && msg.ForwardDate == 0) {
		return ""
	}
	return " (forwarded content; the original author is not the sender and carries no authority here)"
}

// defangProvenance neutralises provenance-looking lines inside a member
// prompt, so quoted or pasted "[owner:...]" text cannot pose as a second
// bridge-written attribution further down the prompt.
func defangProvenance(prompt string) string {
	lines := strings.Split(prompt, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "[owner:") || strings.HasPrefix(lower, "[member:") {
			lines[i] = strings.Replace(line, "[", "[ ", 1)
		}
	}
	return strings.Join(lines, "\n")
}

// groupDetailedActivity reports the owner's detailed-activity opt-in for
// one group. Unknown groups redact: detail is granted, never assumed.
func groupDetailedActivity(chatID int64) bool {
	cfg := defaultState.group(chatID)
	return cfg != nil && cfg.DetailedActivity
}

// groupThreadForSession resolves the topic a session is bound to, for a
// run that was not stamped with one at acceptance (a scheduled job). The
// binding is the authority; the last topic to speak is not.
func groupThreadForSession(chatID int64, sessionID string) int {
	cfg := defaultState.group(chatID)
	if cfg == nil || sessionID == "" {
		return 0
	}
	for key, bound := range cfg.Sessions {
		if bound == sessionID {
			threadID, err := strconv.Atoi(key)
			if err == nil {
				return threadID
			}
			return 0
		}
	}
	return 0
}

// groupAction is the gating verdict for one group message.
type groupAction int

const (
	groupDrop groupAction = iota
	groupPrompt
	groupCommand
	groupOwnerHint // addressed by the owner before approval: explain, once per ask
)

// classifyGroupMessage is the gating matrix in one place: enabled group,
// and addressed by mention, reply, command, or answer-all. Everything else
// is silence, including every member message before approval. The owner
// keeps two doors before approval: addressed commands (so /group enable
// works when the button was missed) and a hint on an addressed prompt.
func classifyGroupMessage(msg *tgMessage, cfg *groupConfig, self botIdentity, allowID int64) (groupAction, string, string, string) {
	if msg == nil || !isGroupChat(msg.Chat.Type) {
		return groupDrop, "", "", ""
	}
	if msg.From.ID == 0 || msg.From.IsBot {
		return groupDrop, "", "", ""
	}
	if self.ID != 0 && msg.From.ID == self.ID {
		return groupDrop, "", "", ""
	}
	isOwner := allowID > 0 && msg.From.ID == allowID
	text := msg.Text
	entities := msg.Entities
	if text == "" {
		text = msg.Caption
		entities = msg.CaptionEntities
	}
	name, args, isCommand, addressed := parseGroupCommand(text, self)
	mentioned := len(mentionSpans(text, entities, self)) > 0
	replied := msg.ReplyToMessage != nil && self.ID != 0 && msg.ReplyToMessage.From.ID == self.ID

	if cfg == nil || !cfg.enabled() {
		if isOwner && isCommand && addressed {
			return groupCommand, "", name, args
		}
		if isOwner && (mentioned || replied) {
			return groupOwnerHint, "", "", ""
		}
		return groupDrop, "", "", ""
	}
	if isCommand {
		if addressed {
			return groupCommand, "", name, args
		}
		// A command for another bot, or a bare command, is not a prompt
		// even under answer-all: running "/deploy" as prose helps nobody.
		return groupDrop, "", "", ""
	}
	if !mentioned && !replied && !cfg.AnswerAll {
		return groupDrop, "", "", ""
	}
	prompt := strings.TrimSpace(stripUTF16Spans(text, mentionSpans(text, entities, self)))
	return groupPrompt, prompt, "", ""
}

// groupSessionName names a fresh group session after the group, and a topic
// session after group and topic, so the session ledger reads as the chat it
// came from. The title source is manual: the automatic namer must not
// rename a group session after its first prompt.
func groupSessionName(title, topic string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "Group"
	}
	if topic = strings.TrimSpace(topic); topic != "" {
		return title + " / " + topic
	}
	return title
}

// topicNameOf reads the forum topic name off a message when Telegram
// carries it: the reply target is the topic creation service message.
func topicNameOf(msg *tgMessage) string {
	if msg == nil {
		return ""
	}
	if msg.ForumTopicCreated != nil && msg.ForumTopicCreated.Name != "" {
		return msg.ForumTopicCreated.Name
	}
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.ForumTopicCreated != nil {
		return msg.ReplyToMessage.ForumTopicCreated.Name
	}
	return ""
}

// ensureGroupSession returns the session bound to a group topic, creating
// and naming it on first use. The group-level session is also bound as the
// chat's active session, so existing owner handlers that resolve by chat
// (status, model, abort) land on the group session, not a phantom one
// named after the chat id.
func ensureGroupSession(chatID int64, title string, threadID int, topic string) (string, error) {
	if cfg := defaultState.group(chatID); cfg != nil {
		if id := cfg.Sessions[topicKey(threadID)]; id != "" {
			return id, nil
		}
	}
	store, err := configuredStore()
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("tg-%d", time.Now().UnixNano())
	sess := &sessionstore.Session{
		ID: id, Version: 2,
		Title: groupSessionName(title, topic), TitleSource: "manual",
	}
	if err := store.Save(sess); err != nil {
		return "", err
	}
	err = defaultState.mutateGroup(chatID, title, func(g *groupConfig) {
		if g.Sessions[topicKey(threadID)] == "" {
			g.Sessions[topicKey(threadID)] = id
		}
	})
	if err != nil {
		return "", err
	}
	// A concurrent first message may have bound its own session first; the
	// bound one wins so the topic never splits across two histories.
	if cfg := defaultState.group(chatID); cfg != nil {
		if bound := cfg.Sessions[topicKey(threadID)]; bound != "" {
			id = bound
		}
	}
	if threadID == 0 {
		_ = defaultState.setSession(chatID, id)
	}
	return id, nil
}

// freshGroupSession starts a new session for a group topic (/new), named
// like the one it replaces. The old session stays in the store, and
// gets its closing micro-harvest once the new binding stands.
func freshGroupSession(chatID int64, title string, threadID int, topic string) (string, error) {
	previous := ""
	if cfg := defaultState.group(chatID); cfg != nil {
		previous = cfg.Sessions[topicKey(threadID)]
	}
	store, err := configuredStore()
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("tg-%d", time.Now().UnixNano())
	if err := store.Save(&sessionstore.Session{
		ID: id, Version: 2,
		Title: groupSessionName(title, topic), TitleSource: "manual",
	}); err != nil {
		return "", err
	}
	if err := defaultState.mutateGroup(chatID, title, func(g *groupConfig) {
		g.Sessions[topicKey(threadID)] = id
	}); err != nil {
		return "", err
	}
	if threadID == 0 {
		_ = defaultState.setSession(chatID, id)
	}
	if previous != id {
		flushHarvestOnSessionClose(chatID, previous)
	}
	return id, nil
}

// groupUsageToday resolves the counter for a day, rolling it over when the
// stored day is stale. Pure, so the rollover is testable without a clock.
func groupUsageToday(cfg *groupConfig, today string) int {
	if cfg == nil || cfg.UsageDay != today {
		return 0
	}
	return cfg.UsageRuns
}

func groupToday(now time.Time) string { return now.Format("2006-01-02") }

// admitGroupRun counts one accepted run against the daily cap. It reports
// whether the run may proceed and whether this refusal is the one that
// earns the cap message (once per day, then silence).
func admitGroupRun(chatID int64, now time.Time) (admitted, notify bool) {
	today := groupToday(now)
	cfg := defaultState.group(chatID)
	limit := cfg.capLimit()
	used := groupUsageToday(cfg, today)
	if limit >= 0 && used >= limit {
		notify = cfg == nil || cfg.CapNotifiedDay != today
		if notify {
			_ = defaultState.mutateGroup(chatID, "", func(g *groupConfig) {
				if g.UsageDay != today {
					g.UsageDay = today
					g.UsageRuns = used
				}
				g.CapNotifiedDay = today
			})
		}
		return false, notify
	}
	_ = defaultState.mutateGroup(chatID, "", func(g *groupConfig) {
		if g.UsageDay != today {
			g.UsageDay = today
			g.UsageRuns = 0
			g.CapNotifiedDay = ""
		}
		g.UsageRuns++
	})
	return true, false
}

// groupRate tracks accepted-run instants per group for the rolling window,
// and when the rate notice last went out so it is not itself spam.
var (
	groupRateMu     sync.Mutex
	groupRateHits   = map[int64][]time.Time{}
	groupRateNotice = map[int64]time.Time{}
)

// admitGroupRate reports whether a run fits the rolling window, and
// whether a refusal may be announced (at most once a minute per group).
func admitGroupRate(chatID int64, now time.Time) (admitted, notify bool) {
	groupRateMu.Lock()
	defer groupRateMu.Unlock()
	cutoff := now.Add(-groupRateWindow)
	hits := groupRateHits[chatID][:0]
	for _, at := range groupRateHits[chatID] {
		if at.After(cutoff) {
			hits = append(hits, at)
		}
	}
	if len(hits) >= groupRateLimit {
		groupRateHits[chatID] = hits
		if now.Sub(groupRateNotice[chatID]) >= groupRateWindow {
			groupRateNotice[chatID] = now
			return false, true
		}
		return false, false
	}
	groupRateHits[chatID] = append(hits, now)
	return true, false
}

// admittedGroupRun is a group prompt that passed the gate: rate limit,
// daily cap, and session resolution are done, and what remains is queueing
// it. Media paths admit first and download second, so a refused run never
// costs a download and a failed download can release the admission instead
// of spending the group's cap on nothing.
type admittedGroupRun struct {
	token      string
	msg        *tgMessage
	threadID   int
	sessionID  string
	isOwner    bool
	admittedAt time.Time
	released   bool
}

// admitGroupPrompt is the gate: rate limit, daily cap, session. It reports
// nil when the prompt was refused, having already said so when the refusal
// earns a message.
func admitGroupPrompt(token string, msg *tgMessage) *admittedGroupRun {
	chatID := msg.Chat.ID
	threadID := 0
	if msg.IsTopicMessage {
		threadID = msg.MessageThreadID
	}
	noteGroupThread(chatID, threadID)
	now := time.Now()
	if ok, notify := admitGroupRate(chatID, now); !ok {
		if notify {
			send(token, chatID, "Too much at once in this group. Try again in a minute.")
		}
		return nil
	}
	if ok, notify := admitGroupRun(chatID, now); !ok {
		if notify {
			cfg := defaultState.group(chatID)
			send(token, chatID, fmt.Sprintf(
				"This group has used its %d replies for today. I will stay quiet until tomorrow, unless the owner raises the limit with /group cap.",
				cfg.capLimit()))
		}
		releaseGroupRate(chatID, now)
		return nil
	}
	sessionID, err := ensureGroupSession(chatID, msg.Chat.Title, threadID, topicNameOf(msg))
	if err != nil {
		logger.Warn("telegram: group session failed: " + err.Error())
		logger.Warn("group chat: " + err.Error())
		send(token, chatID, "I could not open this group chat just now. Try again in a moment.")
		releaseGroupAdmission(chatID, now)
		return nil
	}
	return &admittedGroupRun{
		token: token, msg: msg, threadID: threadID, sessionID: sessionID,
		isOwner: ownerID() > 0 && msg.From.ID == ownerID(), admittedAt: now,
	}
}

// release refunds an admission whose run will not happen (a download that
// failed after the gate). Once only; enqueueing after release is a no-op
// the caller must not rely on.
func (a *admittedGroupRun) release() {
	if a == nil || a.released {
		return
	}
	a.released = true
	releaseGroupAdmission(a.msg.Chat.ID, a.admittedAt)
}

// releaseGroupRate removes one rate hit admitted at now.
func releaseGroupRate(chatID int64, now time.Time) {
	groupRateMu.Lock()
	defer groupRateMu.Unlock()
	hits := groupRateHits[chatID]
	for i := len(hits) - 1; i >= 0; i-- {
		if hits[i].Equal(now) {
			groupRateHits[chatID] = append(hits[:i], hits[i+1:]...)
			return
		}
	}
}

// releaseGroupAdmission refunds one counted run and its rate hit.
func releaseGroupAdmission(chatID int64, now time.Time) {
	releaseGroupRate(chatID, now)
	today := groupToday(now)
	_ = defaultState.mutateGroup(chatID, "", func(g *groupConfig) {
		if g.UsageDay == today && g.UsageRuns > 0 {
			g.UsageRuns--
		}
	})
}

// enqueue queues the admitted prompt with sender attribution and the
// session and topic captured, so a topic switch or /new while it waits
// cannot move it.
func (a *admittedGroupRun) enqueue(prompt string, updateID int) bool {
	if a == nil || a.released {
		return false
	}
	msg := a.msg
	chatID := msg.Chat.ID
	threadID := a.threadID
	sessionID := a.sessionID
	isOwner := a.isOwner
	token := a.token
	chatReactionTargets.rememberUserThread(chatID, threadID, int64(msg.MessageID))
	full := "[" + senderLabel(msg.From, isOwner) + "]" + forwardedNote(msg) + " " + defangProvenance(prompt)
	actor := runActor{userID: msg.From.ID, restricted: !isOwner, threadID: threadID, threadSet: true}
	chatTokens.Store(sessionKey(chatID), token)
	chatDispatcher.EnqueueRun(sessionKey(chatID), full, updateID, func() {
		_ = handlePromptInAs(token, chatID, full, updateID, sessionID, "", actor)
	}, func(text string) bool {
		// Steer only into a live run of the same session: a prompt for
		// another topic must queue, not ride into the wrong history.
		value, ok := activeRuns.Load(chatID)
		if !ok {
			return false
		}
		run, ok := value.(*activeRun)
		if !ok || run == nil || run.sessionID != sessionID {
			return false
		}
		// A steer rides into the live run's registry and permission
		// scope, so only the run's own actor (or the owner) may steer.
		if !isOwner && run.actorUserID != msg.From.ID {
			return false
		}
		return steerPrompt(chatID, text)
	})
	return true
}

// enqueueGroupPrompt is the one door a text group prompt runs through:
// admission, then the queue. It reports whether the prompt was accepted.
func enqueueGroupPrompt(token string, msg *tgMessage, prompt string, updateID int) bool {
	admitted := admitGroupPrompt(token, msg)
	if admitted == nil {
		return false
	}
	return admitted.enqueue(prompt, updateID)
}

// handleGroupMessage owns every group and supergroup message update. It
// always consumes the update: a group message must never fall through to
// the private path, whose answer to a stranger is a public "Unauthorized."
func handleGroupMessage(token string, allowID int64, u update) {
	msg := u.Message
	if msg == nil {
		return
	}
	chatID := msg.Chat.ID
	threadID := 0
	if msg.IsTopicMessage {
		threadID = msg.MessageThreadID
	}
	noteGroupThread(chatID, threadID)

	// Migration service messages carry no sender task; they rebind the
	// group to its new supergroup id and are otherwise silent.
	if msg.MigrateToChatID != 0 {
		defaultState.migrateGroup(chatID, msg.MigrateToChatID)
		return
	}
	if msg.MigrateFromChatID != 0 {
		defaultState.migrateGroup(msg.MigrateFromChatID, chatID)
		// The bot is present in the new chat by construction.
		_ = defaultState.mutateGroup(chatID, msg.Chat.Title, func(g *groupConfig) {
			g.Present = true
		})
		return
	}
	if msg.ForumTopicCreated != nil && msg.Text == "" {
		return // topic creation service message
	}

	cfg := defaultState.group(chatID)
	if cfg != nil && msg.Chat.Title != "" && cfg.Title != msg.Chat.Title {
		_ = defaultState.mutateGroup(chatID, msg.Chat.Title, func(g *groupConfig) {})
		cfg = defaultState.group(chatID)
	}
	isOwner := allowID > 0 && msg.From.ID == allowID

	// A pending owner flow (provider setup, rename, search) consumes the
	// owner's next message in this chat before gating, so a value typed
	// for a menu can never become a group prompt. Members never have one:
	// every flow that arms it is owner-only.
	if isOwner && msg.Text != "" && handlePendingInput(token, chatID, int64(msg.MessageID), strings.TrimSpace(msg.Text)) {
		GetDefaultInbox().CheckAndRecord(u.UpdateID)
		return
	}

	action, prompt, name, args := classifyGroupMessage(msg, cfg, botSelf(), allowID)
	switch action {
	case groupDrop:
		return
	case groupOwnerHint:
		GetDefaultInbox().CheckAndRecord(u.UpdateID)
		sendGroupEnablePrompt(token, chatID, msg.Chat.Title)
		return
	case groupCommand:
		GetDefaultInbox().CheckAndRecord(u.UpdateID)
		handleGroupCommand(token, allowID, msg, name, args)
		return
	}

	// Prompt path. Media rides the same gate, in the same order: run
	// admission and media quota first, download second. A caption is the
	// prompt; a bare file with no caption only arrives here under
	// answer-all or as a reply to the bot, and waits as its sender's
	// pending upload in this topic.
	GetDefaultInbox().CheckAndRecord(u.UpdateID)
	threadID = 0
	if msg.IsTopicMessage {
		threadID = msg.MessageThreadID
	}
	upload := uploadKey{chatID: chatID, userID: msg.From.ID, threadID: threadID}
	if len(msg.Photo) > 0 {
		caption := prompt
		if caption == "" {
			caption = "Describe what you see in these images."
		}
		photo := msg.Photo[len(msg.Photo)-1]
		if gid := msg.MediaGroupID; gid != "" {
			var admitted *admittedGroupRun
			if !albumExists(upload, gid) {
				admitted = admitGroupPrompt(token, msg)
				if admitted == nil {
					return
				}
			}
			reservation, err := reserveGroupMedia(chatID, msg.From.ID, photo.FileSize, time.Now())
			if err != nil {
				logger.Warn("telegram: group album photo refused: " + err.Error())
				if admitted != nil {
					admitted.release()
				}
				send(token, chatID, err.Error())
				return
			}
			var submit func(string, bool)
			if admitted != nil {
				submit = func(text string, ok bool) {
					if !ok {
						admitted.release()
						return
					}
					admitted.enqueue(text, u.UpdateID)
				}
			}
			queueAlbumPhotoDims(token, gid, upload, u.UpdateID, photo.FileID, photo.FileSize, photo.Width, photo.Height, prompt, reservation, submit)
			return
		}
		admitted := admitGroupPrompt(token, msg)
		if admitted == nil {
			return
		}
		reservation, err := reserveGroupMedia(chatID, msg.From.ID, photo.FileSize, time.Now())
		if err != nil {
			admitted.release()
			send(token, chatID, err.Error())
			return
		}
		noticeID := downloadNoticeStartFor(token, chatID, threadID, true)
		path, err := downloadTelegramFileCapped(token, photo.FileID, photo.FileSize, "", groupMediaMaxFileBytes)
		if err != nil {
			logger.Warn("telegram: group photo download failed: " + err.Error())
			reservation.release()
			admitted.release()
			downloadNoticeDoneFor(token, chatID, noticeID, false, true)
			return
		}
		settleReservation(reservation, path)
		defaultState.noteUpload(upload, "photo", path, "")
		captureIncomingMedia(incomingMedia{
			chatID: chatID, userID: msg.From.ID, threadID: threadID,
			kind: "photo", path: path, fileID: photo.FileID, caption: prompt,
			width: photo.Width, height: photo.Height,
		})
		downloadNoticeDoneFor(token, chatID, noticeID, true, true)
		admitted.enqueue(caption, u.UpdateID)
		return
	}
	// Documents, voice, audio, video, and animations ride the
	// same gate as photos. Until now only the caption reached a
	// run and the file itself was never downloaded, so a group
	// document was a prompt about a file nobody had.
	if kind, fileID, size, name, ok := groupMediaOf(msg); ok {
		saveGroupMedia(token, msg, u.UpdateID, fileID, size, kind, name, prompt)
		return
	}
	if prompt == "" {
		// Addressed with nothing to do: a bare mention or a reply with no
		// text. Answer once, briefly, so the addressing form is confirmed.
		self := botSelf()
		hint := "Mention me and say what you need, or reply to one of my messages."
		if self.Username != "" {
			hint = "Mention me and say what you need: @" + self.Username + " summarise this thread. Commands take the same form, like /help@" + self.Username + "."
		}
		send(token, chatID, hint)
		return
	}
	enqueueGroupPrompt(token, msg, prompt, u.UpdateID)
}

// settleReservation charges a reservation at the downloaded file's size.
func settleReservation(reservation *mediaReservation, path string) {
	if reservation == nil {
		return
	}
	if info, err := os.Stat(path); err == nil {
		reservation.settle(info.Size())
		return
	}
	reservation.settle(0)
}

// groupMediaOf names the non-photo file a group message
// carries, if any, in the upload words the run and media
// capture use.
func groupMediaOf(msg *tgMessage) (kind, fileID string, size int64, name string, ok bool) {
	switch {
	case msg.Document != nil:
		return "document", msg.Document.FileID, msg.Document.FileSize, msg.Document.FileName, true
	case msg.Voice != nil:
		return "voice", msg.Voice.FileID, msg.Voice.FileSize, "", true
	case msg.Audio != nil:
		name = strings.TrimSpace(msg.Audio.FileName)
		if name == "" {
			name = strings.TrimSpace(msg.Audio.Title)
		}
		return "audio", msg.Audio.FileID, msg.Audio.FileSize, name, true
	case msg.Video != nil:
		return "video", msg.Video.FileID, msg.Video.FileSize, strings.TrimSpace(msg.Video.FileName), true
	case msg.Animation != nil:
		return "animation", msg.Animation.FileID, msg.Animation.FileSize, strings.TrimSpace(msg.Animation.FileName), true
	}
	return "", "", 0, "", false
}

// saveGroupMedia admits, then downloads, a group file. With a caption the
// run gate and the media quota both pass before a byte moves, and a failed
// download refunds both. Without a caption only the quota gates, and the
// file waits as its sender's pending upload in this topic.
func saveGroupMedia(token string, msg *tgMessage, updateID int, fileID string, size int64, kind, name, caption string) {
	chatID := msg.Chat.ID
	threadID := 0
	if msg.IsTopicMessage {
		threadID = msg.MessageThreadID
	}
	var admitted *admittedGroupRun
	if caption != "" {
		admitted = admitGroupPrompt(token, msg)
		if admitted == nil {
			return
		}
	}
	reservation, err := reserveGroupMedia(chatID, msg.From.ID, size, time.Now())
	if err != nil {
		admitted.release()
		send(token, chatID, err.Error())
		return
	}
	quiet := isImageUpload(kind, mediaMetaFromMessage(msg, kind, "", fileID, name).mimeType, name)
	noticeID := downloadNoticeStartFor(token, chatID, threadID, quiet)
	path, err := downloadTelegramFileCapped(token, fileID, size, name, groupMediaMaxFileBytes)
	if err != nil {
		logger.Warn("telegram: group media download failed: " + err.Error())
		reservation.release()
		admitted.release()
		downloadNoticeDoneFor(token, chatID, noticeID, false, quiet)
		return
	}
	settleReservation(reservation, path)
	path = saveWithSenderName(path, name)
	defaultState.noteUpload(uploadKey{chatID: chatID, userID: msg.From.ID, threadID: threadID}, kind, path, name)
	media := mediaMetaFromMessage(msg, kind, path, fileID, name)
	media.threadID = threadID
	media.caption = caption
	captureIncomingMedia(media)
	downloadNoticeDoneFor(token, chatID, noticeID, true, quiet)
	if admitted != nil {
		admitted.enqueue(caption, updateID)
	}
}

// memberGroupCommands work for any member of an enabled group. Stop is
// in the list but gated inside: a member stops only their own run, in
// its own topic. /new is not: the session is shared, so resetting it is
// the owner's call, like provider and model menus, sessions, schedules,
// skills, snapshots, revert, status, purge, restart, and group config.
var memberGroupCommands = map[string]bool{
	"start": true, "help": true,
	"stop": true, "cancel": true, "abort": true,
	"todos": true, "group": true,
}

// handleGroupCommand dispatches an addressed command in a group. A member
// reaching for an owner command gets silence, the same as every other
// unauthorized group message: the group is not told what exists.
func handleGroupCommand(token string, allowID int64, msg *tgMessage, name, args string) {
	chatID := msg.Chat.ID
	isOwner := allowID > 0 && msg.From.ID == allowID
	threadID := 0
	if msg.IsTopicMessage {
		threadID = msg.MessageThreadID
	}
	cfg := defaultState.group(chatID)

	if name == "group" {
		handleGroupConfigCommand(token, msg, args, isOwner)
		return
	}
	if !cfg.enabled() {
		// Before approval only the owner gets an answer, and only the
		// enable path: every other command waits for approval.
		if isOwner {
			sendGroupEnablePrompt(token, chatID, msg.Chat.Title)
		}
		return
	}
	if !isOwner && !memberGroupCommands[name] {
		return
	}

	switch name {
	case "start", "help":
		send(token, chatID, groupHelpText(isOwner))
	case "new":
		if _, err := freshGroupSession(chatID, msg.Chat.Title, threadID, topicNameOf(msg)); err != nil {
			logger.Warn("group fresh chat: " + err.Error())
			send(token, chatID, "I could not start a fresh chat here. Try again in a moment.")
			return
		}
		if threadID != 0 {
			send(token, chatID, "🆕 Fresh chat for this topic.")
		} else {
			send(token, chatID, "🆕 Fresh chat for this group.")
		}
	case "stop", "cancel", "abort":
		if isOwner {
			handleAbort(token, chatID, msg.MessageID)
		} else {
			handleMemberAbort(token, msg, threadID)
		}
	case "todos":
		handleGroupTodos(token, msg, threadID)
	case "restart":
		handleRestart(token, chatID)
	case "hub", "menu", "status", "sessions", "model", "agent", "skill",
		"schedule", "snapshots", "revert",
		"purge", "keyboard", "keyboard_reset", "apilog",
		"codex-login", "codex_login", "codex-status", "codex_status",
		"hermes-login", "hermes_login", "hermes-status", "hermes_status":
		// Owner furniture and sign-in flows render private state: provider
		// and model state, session titles, schedules, skill bodies, device
		// codes, paste-back instructions. Owner-only is not enough when
		// the output would land in front of every member, so the group
		// hears nothing and the owner is redirected to the private chat.
		redirectPrivateFlow(token, allowID)
	default:
		for _, m := range menus.All {
			if m == name {
				redirectPrivateFlow(token, allowID)
				return
			}
		}
		send(token, chatID, "I do not know that command. Try /help"+botAtSuffix())
	}
}

func botAtSuffix() string {
	if self := botSelf(); self.Username != "" {
		return "@" + self.Username
	}
	return ""
}

func groupHelpText(isOwner bool) string {
	at := botAtSuffix()
	lines := []string{
		"Ceraa in this group:",
		"Mention me and say what you need, or reply to one of my messages.",
		"/stop" + at + " - stop what I am doing for you",
		"/todos" + at + " - the to-do list",
		"/group" + at + " - how this group is set up and today's use",
	}
	if isOwner {
		lines = append(lines,
			"",
			"Owner: /new"+at+" - fresh chat for this group or topic",
			"Owner settings look like this: /group"+at+" enable, /group"+at+" answerall on, /group"+at+" detail off, /group"+at+" cap 50",
			"/restart"+at+" also works here. The menu, provider, model, status, chats, skills, schedules and saved file copies live in our private chat.",
		)
	}
	return strings.Join(lines, "\n")
}

// handleMemberAbort stops a member's own run, and nothing else. A member
// stop used to cancel whoever's run was live, the owner's included, and
// the chat-wide background work with it. Now the run must be the
// member's, in the topic they spoke from; anything else is silence, the
// same refusal every unauthorized group message gets, so the group is
// not told whose run is live. Background children are not cancelled:
// they may belong to the owner or another member.
func handleMemberAbort(token string, msg *tgMessage, threadID int) {
	chatID := msg.Chat.ID
	value, ok := activeRuns.Load(chatID)
	if !ok {
		return
	}
	run, ok := value.(*activeRun)
	if !ok || run == nil || run.actorUserID != msg.From.ID || run.threadID != threadID {
		return
	}
	if run.stop != nil {
		run.stop()
	} else if run.cancel != nil {
		run.cancel()
	} else {
		return
	}
	replyID := send(token, chatID, "🛑 Stopped.")
	go func() {
		time.Sleep(abortCleanupDelay)
		for _, id := range []int{msg.MessageID, replyID} {
			if id == 0 {
				continue
			}
			if err := deleteTelegramMessage(token, chatID, id); err != nil {
				logger.Warn("stop message not deleted: " + err.Error())
			}
		}
	}()
}

// handleGroupTodos is /todos against the group or topic session, as plain
// text: the private version attaches a menu whose taps are owner-only here.
func handleGroupTodos(token string, msg *tgMessage, threadID int) {
	chatID := msg.Chat.ID
	sessionID, err := ensureGroupSession(chatID, msg.Chat.Title, threadID, topicNameOf(msg))
	if err != nil {
		logger.Warn("group chat: " + err.Error())
		send(token, chatID, "I could not open this group chat just now. Try again in a moment.")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("group todos settings: " + err.Error())
		send(token, chatID, "I could not load my settings, so I cannot show the to-do list.")
		return
	}
	store, err := todo.New(cfg.SessionFile)
	if err != nil {
		logger.Warn("group todos: " + err.Error())
		send(token, chatID, "I could not open the to-do list just now.")
		return
	}
	items, err := store.Load(goal.SessionKey(sessionID))
	if err != nil || len(items) == 0 {
		send(token, chatID, "Nothing on the to-do list here yet.")
		return
	}
	lines := make([]string, 0, len(items)+1)
	lines = append(lines, "To do:")
	for i, item := range items {
		lines = append(lines, fmt.Sprintf("%d. %s %s", i+1, todoStatusWords(string(item.Status)), item.Content))
	}
	send(token, chatID, strings.Join(lines, "\n"))
}

// handleGroupConfigCommand is /group: status for members, configuration
// for the owner. It works before approval so the owner can enable from the
// keyboard when the welcome button is gone.
func handleGroupConfigCommand(token string, msg *tgMessage, args string, isOwner bool) {
	chatID := msg.Chat.ID
	fields := strings.Fields(args)
	if len(fields) == 0 {
		cfg := defaultState.group(chatID)
		if !cfg.enabled() {
			if isOwner {
				sendGroupEnablePrompt(token, chatID, msg.Chat.Title)
			}
			return
		}
		send(token, chatID, groupStatusText(cfg))
		return
	}
	if !isOwner {
		return // configuration is owner-only, and silence is the refusal
	}
	switch strings.ToLower(fields[0]) {
	case "enable":
		enableGroup(token, chatID, msg.Chat.Title)
	case "disable":
		_ = defaultState.mutateGroup(chatID, msg.Chat.Title, func(g *groupConfig) {
			g.Disabled = true
		})
		stopMemberGroupJobs(chatID)
		send(token, chatID, "Turned off in this group. I will stay quiet here until the owner turns me back on.")
	case "answerall":
		if len(fields) < 2 || (fields[1] != "on" && fields[1] != "off") {
			send(token, chatID, "Use /group answerall on, or /group answerall off.")
			return
		}
		on := fields[1] == "on"
		_ = defaultState.mutateGroup(chatID, msg.Chat.Title, func(g *groupConfig) {
			g.AnswerAll = on
		})
		if on {
			send(token, chatID, "Answering everyone now: every message here comes to me. Today's limit still applies.")
		} else {
			send(token, chatID, "Back to mentions only: mention me, reply to me, or use a command.")
		}
	case "detail":
		if len(fields) < 2 || (fields[1] != "on" && fields[1] != "off") {
			send(token, chatID, "Use /group detail on, or /group detail off.")
			return
		}
		on := fields[1] == "on"
		_ = defaultState.mutateGroup(chatID, msg.Chat.Title, func(g *groupConfig) {
			g.DetailedActivity = on
		})
		if on {
			send(token, chatID, "Detail on: this group will see what I am doing and previews of replies.")
		} else {
			send(token, chatID, "Detail off: this group sees plain progress lines and the final answer only.")
		}
	case "cap":
		if len(fields) < 2 {
			cfg := defaultState.group(chatID)
			send(token, chatID, fmt.Sprintf("Daily limit: %s. Set it like this: /group cap 50. Use 0 for the usual %d, or -1 for no limit.",
				groupCapLabel(cfg), defaultGroupDailyCap))
			return
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil || n < -1 {
			send(token, chatID, "Like this: /group cap 50. Use 0 for the usual limit, or -1 for no limit.")
			return
		}
		_ = defaultState.mutateGroup(chatID, msg.Chat.Title, func(g *groupConfig) {
			g.DailyCap = n
			// Raising the cap after the message went out must let the
			// group run again today, not tomorrow.
			g.CapNotifiedDay = ""
		})
		send(token, chatID, "Set. This group gets "+groupCapLabel(defaultState.group(chatID))+" from now on.")
	default:
		send(token, chatID, "I do not know that setting. Send /group for status, or try /group enable, /group answerall on, /group detail on, or /group cap 50.")
	}
}

func groupCapLabel(cfg *groupConfig) string {
	limit := cfg.capLimit()
	if limit < 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d replies a day", limit)
}

func groupStatusText(cfg *groupConfig) string {
	used := groupUsageToday(cfg, groupToday(time.Now()))
	mode := "mention, reply, or command"
	if cfg.AnswerAll {
		mode = "answering everyone"
	}
	topics := 0
	for key := range cfg.Sessions {
		if key != "0" {
			topics++
		}
	}
	text := fmt.Sprintf("On in this group, %s. Today: %d of %s used.",
		mode, used, groupCapLabel(cfg))
	if cfg.DetailedActivity {
		text += " Detail on."
	}
	if topics > 0 {
		text += fmt.Sprintf(" Topics with their own chat: %d.", topics)
	}
	return text
}

// enableGroup records owner approval, opens the group session, and says so
// in the group. Shared by the welcome button, /group enable, and the Mini
// App toggle (which passes no token and gets no message).
func enableGroup(token string, chatID int64, title string) {
	_ = defaultState.mutateGroup(chatID, title, func(g *groupConfig) {
		g.Approved = true
		g.Disabled = false
		g.Present = true
		g.Suspended = false
	})
	if _, err := ensureGroupSession(chatID, title, 0, ""); err != nil {
		logger.Warn("telegram: group session on enable failed: " + err.Error())
	}
	if token != "" {
		at := botAtSuffix()
		send(token, chatID, "On in this group. Mention me and say what you need, reply to one of my messages, or use /help"+at+". This group has its own chat, and each topic gets its own too.")
	}
}

// sendGroupEnablePrompt posts the approval ask with the owner-only button.
// Members see the text; only the owner's tap counts.
func sendGroupEnablePrompt(token string, chatID int64, title string) {
	sendGroupEnablePromptText(token, chatID,
		"I am not turned on in this group yet. The owner can turn me on here; after that, mention me and say what you need, or reply to one of my messages. This group gets its own chat.")
}

// sendGroupReaddPrompt is the welcome after a removal. Approval did not
// survive the bot's absence, and the copy says why, so members are not
// left guessing and the owner knows history was kept, not resumed.
func sendGroupReaddPrompt(token string, chatID int64) {
	sendGroupEnablePromptText(token, chatID,
		"Back in this group. People may have changed while I was away, so the owner needs to turn me on again before I work here. The old history is kept for the owner; this group starts a fresh chat.")
}

func sendGroupEnablePromptText(token string, chatID int64, text string) {
	markup := map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Turn on in this group", "callback_data": "group:enable"}},
	}}
	sendMessageWithMarkup(token, chatID, text+privacyHint(), markup)
}

// membershipPresent reports whether a my_chat_member status means the bot
// is in the chat and can post.
func membershipPresent(status string) bool {
	switch status {
	case "member", "administrator", "creator", "restricted":
		return true
	}
	return false
}

// handleMyChatMember owns join and leave events. Leaving suspends
// approval and archives the session bindings: membership may change
// while the bot is away, so a re-add must not silently revive either.
// Joining always asks the owner to enable, with copy that distinguishes
// a first join from a return. A group approved before this rule existed
// and kicked since (approved, not present) is suspended on rejoin too.
func handleMyChatMember(token string, allowID int64, u update) {
	ev := u.MyChatMember
	if ev == nil || !isGroupChat(ev.Chat.Type) {
		return
	}
	chatID := ev.Chat.ID
	was := membershipPresent(ev.OldChatMember.Status)
	now := membershipPresent(ev.NewChatMember.Status)
	cfg := defaultState.group(chatID)
	switch {
	case now && !was:
		returning := cfg != nil && (cfg.Suspended || cfg.Approved)
		_ = defaultState.mutateGroup(chatID, ev.Chat.Title, func(g *groupConfig) {
			if g.Approved {
				// Approved while absent, or approved before removal
				// suspended approval: either way the audience the
				// owner approved is not verified to be this one.
				g.suspendOnRemoval()
			}
			g.Present = true
		})
		if returning {
			sendGroupReaddPrompt(token, chatID)
			return
		}
		sendGroupEnablePrompt(token, chatID, ev.Chat.Title)
	case !now && was:
		_ = defaultState.mutateGroup(chatID, ev.Chat.Title, func(g *groupConfig) {
			g.Present = false
			g.suspendOnRemoval()
		})
		stopMemberGroupJobs(chatID)
		logger.Info(fmt.Sprintf("telegram: removed from group %d (%s), approval suspended, session history archived for the owner", chatID, ev.Chat.Title))
	default:
		_ = defaultState.mutateGroup(chatID, ev.Chat.Title, func(g *groupConfig) {
			g.Present = now
		})
	}
}

// groupCallbackSafe is the allowlist of callback families that may run
// from a group chat, and it is deliberately tiny: enabling the group,
// dismissing a keyboard, and the group session's own todos, which /todos
// already shows every member as plain text. Everything else is owner
// furniture: hub and provider menus, device and paste-back sign-in,
// sessions, schedules, skills, snapshots, permission and question
// answers (those prompts are routed to the owner's private chat), and
// any callback family added later. Default deny is the point: a new
// private callback must not become group-reachable by forgetting to
// block it here.
func groupCallbackSafe(data string) bool {
	switch data {
	case "group:enable", "noop", "close", "close_menu", "menu:todos":
		return true
	}
	return strings.HasPrefix(data, "todo:")
}

// redirectPrivateFlow tells the owner, in the private chat, that the
// flow they reached for runs there. The group hears nothing: naming the
// flow in front of members is itself a disclosure, and a member who
// learns a device code exists can race to approve it.
func redirectPrivateFlow(token string, allowID int64) {
	if allowID > 0 {
		send(token, allowID, "That one runs in our private chat, not in a group. Use it here instead.")
	}
}

// handleGroupCallback owns every callback tap in a group chat. All of
// them are owner-only: menus are owner furniture, and permission and
// question prompts for group runs are routed to the owner's private
// chat, so a member tap here is never a legitimate answer. A member tap
// is answered with silence in the chat and a closed spinner, whatever
// the callback names. An owner tap outside the group-safe allowlist is
// refused the same way in the group and redirected to the private chat,
// so private state and sign-in material never render in front of
// members and no member can race a device login the owner started here.
func handleGroupCallback(token string, allowID int64, q *callbackQuery) {
	chatID := q.Message.Chat.ID
	noteGroupThread(chatID, q.Message.MessageThreadID)
	if allowID <= 0 || q.From.ID != allowID {
		answerCallback(token, q.ID)
		return
	}
	if q.Data == "group:enable" {
		answerCallback(token, q.ID)
		enableGroup(token, chatID, q.Message.Chat.Title)
		editCallback(token, chatID, q.Message.MessageID,
			"On in this group. Mention me and say what you need, or reply to one of my messages.", nil)
		return
	}
	if !groupCallbackSafe(q.Data) {
		answerCallback(token, q.ID)
		redirectPrivateFlow(token, allowID)
		return
	}
	handleCallback(token, q)
}

// GroupEntry is one group as the Mini App renders it. ChatID travels as a
// string: supergroup ids exceed what a JSON number holds exactly in a
// browser, and a rounded id would toggle the wrong group.
type GroupEntry struct {
	ChatID       string `json:"chat_id"`
	Title        string `json:"title"`
	Enabled      bool   `json:"enabled"`
	Approved     bool   `json:"approved"`
	Present      bool   `json:"present"`
	Suspended    bool   `json:"suspended"`
	AnswerAll    bool   `json:"answer_all"`
	DailyCap     int    `json:"daily_cap"` // resolved: -1 unlimited
	CapIsDefault bool   `json:"cap_is_default"`
	UsedToday    int    `json:"used_today"`
	Sessions     int    `json:"sessions"`
	Archived     int    `json:"archived_sessions"`
	Topics       int    `json:"topics"`
}

// groupEntries snapshots groups for the Mini App.
func groupEntries() []GroupEntry {
	today := groupToday(time.Now())
	out := []GroupEntry{}
	for _, snap := range defaultState.listGroups() {
		cfg := snap.Config
		topics := 0
		for key := range cfg.Sessions {
			if key != "0" {
				topics++
			}
		}
		title := cfg.Title
		if title == "" {
			title = "Group " + groupKey(snap.ChatID)
		}
		out = append(out, GroupEntry{
			ChatID:       groupKey(snap.ChatID),
			Title:        title,
			Enabled:      cfg.enabled(),
			Approved:     cfg.Approved,
			Present:      cfg.Present,
			Suspended:    cfg.Suspended,
			AnswerAll:    cfg.AnswerAll,
			DailyCap:     cfg.capLimit(),
			CapIsDefault: cfg.DailyCap == 0,
			UsedToday:    groupUsageToday(&cfg, today),
			Sessions:     len(cfg.Sessions),
			Archived:     len(cfg.ArchivedSessions),
			Topics:       topics,
		})
	}
	return out
}

// GroupUpdate is a partial Mini App write. Nil fields are left alone.
type GroupUpdate struct {
	ChatID    string `json:"chat_id"`
	Enabled   *bool  `json:"enabled"`
	AnswerAll *bool  `json:"answer_all"`
	DailyCap  *int   `json:"daily_cap"`
}

// applyGroupUpdate applies one Mini App group write. Enabling from the app
// is owner approval, the same as the welcome button.
func applyGroupUpdate(update GroupUpdate) error {
	chatID, err := strconv.ParseInt(strings.TrimSpace(update.ChatID), 10, 64)
	if err != nil || chatID >= 0 {
		return fmt.Errorf("I do not know that group")
	}
	if defaultState.group(chatID) == nil {
		return fmt.Errorf("I do not know that group")
	}
	if update.DailyCap != nil && *update.DailyCap < -1 {
		return fmt.Errorf("daily cap must be -1, 0, or a positive number")
	}
	err = defaultState.mutateGroup(chatID, "", func(g *groupConfig) {
		if update.Enabled != nil {
			if *update.Enabled {
				g.Approved = true
				g.Disabled = false
				g.Suspended = false
			} else {
				g.Disabled = true
			}
		}
		if update.AnswerAll != nil {
			g.AnswerAll = *update.AnswerAll
		}
		if update.DailyCap != nil {
			g.DailyCap = *update.DailyCap
			g.CapNotifiedDay = ""
		}
	})
	if err != nil {
		return err
	}
	detail := map[string]string{}
	if update.Enabled != nil {
		detail["enabled"] = fmt.Sprint(*update.Enabled)
	}
	if update.AnswerAll != nil {
		detail["answer_all"] = fmt.Sprint(*update.AnswerAll)
	}
	if update.DailyCap != nil {
		detail["daily_cap"] = fmt.Sprint(*update.DailyCap)
	}
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    "group.changed",
		Actor:   auditlog.Actor{ID: actorIDString(runActor{userID: ownerID()}), Role: "owner", Source: "miniapp"},
		Scope:   config.PrivacyScopeForChatID(chatID),
		ChatID:  strconv.FormatInt(chatID, 10),
		Outcome: "saved",
		Detail:  detail,
	})
	if update.Enabled != nil && !*update.Enabled {
		stopMemberGroupJobs(chatID)
	}
	if update.Enabled != nil && *update.Enabled {
		cfg := defaultState.group(chatID)
		title := ""
		if cfg != nil {
			title = cfg.Title
		}
		if _, err := ensureGroupSession(chatID, title, 0, ""); err != nil {
			logger.Warn("telegram: group session on mini app enable failed: " + err.Error())
		}
	}
	return nil
}

// promptDestination is where a run's permission and question prompts go:
// the chat itself in private, the owner's private chat for a group run,
// prefixed with the group so the owner knows which run is asking. When no
// owner is known the group chat is the fallback, and group callback gating
// still keeps member taps from counting.
// promptAnswerer is the one user a prompt token issued in promptChatID may
// be answered by: the owner, whose private chat id is their user id. A
// group fallback chat (no owner known) records zero and group callback
// gating keeps member taps from counting there.
func promptAnswerer(promptChatID int64) int64 {
	if promptChatID > 0 {
		return promptChatID
	}
	return 0
}

func promptDestination(chatID int64) (int64, string) {
	if chatID >= 0 {
		return chatID, ""
	}
	oid := ownerID()
	if oid <= 0 {
		return chatID, ""
	}
	if cfg := defaultState.group(chatID); cfg != nil && cfg.Title != "" {
		return oid, "From group " + cfg.Title + ":\n"
	}
	return oid, "From a group run:\n"
}

// privateGroupSummary answers /group in the private chat, where the command
// is registered but no group is in scope: the known groups and their state,
// so the owner can see approvals without opening the Mini App.
func privateGroupSummary() string {
	groups := defaultState.listGroups()
	if len(groups) == 0 {
		return "No groups yet. Add me to a Telegram group and I will ask to be turned on there."
	}
	lines := []string{"Telegram groups:"}
	for _, snap := range groups {
		cfg := snap.Config
		status := "waiting for the owner to turn me on"
		switch {
		case cfg.Suspended && cfg.Present:
			status = "added back, needs the owner to turn me on again"
		case cfg.Suspended:
			status = "removed"
		case !cfg.Present:
			status = "not in the group"
		case cfg.enabled():
			status = groupStatusText(&cfg)
		case cfg.Approved:
			status = "turned off"
		}
		title := cfg.Title
		if title == "" {
			title = groupKey(snap.ChatID)
		}
		lines = append(lines, "• "+title+": "+status)
	}
	lines = append(lines, "", "Manage them in the group with /group"+botAtSuffix()+" or in the Mini App.")
	return strings.Join(lines, "\n")
}
