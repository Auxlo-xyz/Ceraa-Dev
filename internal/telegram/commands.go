package telegram

import (
	"ceraa/harness/llm"
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/goal"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
	"ceraa/harness/snapshot"
	"ceraa/harness/todo"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
	"ceraa/internal/telegram/menus"
	"ceraa/internal/textutil"
)

func commandCatalog() []menus.CommandSpec {
	return menus.Commands()
}

// truncateRunes is the rune-safe form of text[:limit] + suffix. The limit
// counts content runes, so a multibyte character is never split in half, and
// the suffix is appended only when something was actually cut.
func truncateRunesSuffix(text string, limit int, suffix string) string {
	head := textutil.TruncateRunes(text, limit, "")
	if head == text {
		return text
	}
	return head + suffix
}

type providerDraft struct {
	URL   string
	Key   string
	Model string
	ID    string
	Stage string
}

var pendingModelSearch sync.Map

// pendingModelQuery remembers the model-catalog search text per chat so the
// pager's Previous and Next buttons can re-filter the same search.
var pendingModelQuery sync.Map
var pendingProvider sync.Map

func commandNames() []map[string]string {
	catalog := commandCatalog()
	out := make([]map[string]string, 0, len(catalog))
	for _, command := range catalog {
		name := strings.ReplaceAll(command.Command, "-", "_")
		out = append(out, map[string]string{"command": name, "description": command.Description})
	}
	return out
}
func configuredStore() (*sessionstore.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return sessionstore.Shared(cfg.SessionFile)
}

func currentSessionID(chatID int64) string {
	return defaultState.sessionID(chatID)
}

func startNewSession(token string, chatID int64) {
	// The session being left gets its closing micro-harvest once the
	// new binding stands; the idle sweep only visits bound sessions,
	// so this is its last chance to record what it settled.
	previous := currentSessionID(chatID)
	store, err := configuredStore()
	if err != nil {
		logger.Error("Failed to create session: " + err.Error())
		send(token, chatID, "I could not start a fresh chat just now. Try again.")
		return
	}
	id := fmt.Sprintf("tg-%d", time.Now().UnixNano())
	if err := store.Save(&sessionstore.Session{ID: id, Version: 2}); err != nil {
		logger.Error("Failed to create session: " + err.Error())
		send(token, chatID, "I could not start a fresh chat just now. Try again.")
		return
	}
	if err := defaultState.setSession(chatID, id); err != nil {
		logger.Error("Session created, but state save failed: " + err.Error())
		send(token, chatID, "Fresh chat started, but I could not save where we are. It may not stick after a restart.")
		return
	}
	if previous != id {
		flushHarvestOnSessionClose(chatID, previous)
	}
	send(token, chatID, "🆕 Fresh session. Say something and I will name it from that.")
}

// menuRoot is the screen a submenu should return to.
//
// name is the menu to re-render, not just the markup that was drawn. Back used to
// replay the stored text and keyboard verbatim, which froze the screen at the state
// it had when it was first opened: a hub opened while one provider was active went
// on showing that provider after switching to another, and re-rendering was
// impossible because the stored copy had no idea which menu it was. A restart
// cleared the map, which is why it looked like it needed one.
type menuRoot struct {
	name   string
	text   string
	markup map[string]any
}

var menuTriggerPending sync.Map
var menuTriggerByMessage sync.Map
var menuRootByMessage sync.Map

func menuTriggerKey(chatID int64, messageID int) string {
	return fmt.Sprintf("%d:%d", chatID, messageID)
}

// menuRememberCap bounds the two menu maps. Every menu ever sent used to stay
// until restart, holding its text and keyboard for a tap that never came; the
// oldest entries now make room. A key is recorded once even when the same menu
// message re-renders, so an updated menu is not evicted by its own update.
const menuRememberCap = 256

var (
	menuRememberMu    sync.Mutex
	menuRememberOrder []string
)

func rememberMenuKey(key string) {
	menuRememberMu.Lock()
	defer menuRememberMu.Unlock()
	for _, old := range menuRememberOrder {
		if old == key {
			return
		}
	}
	menuRememberOrder = append(menuRememberOrder, key)
	if len(menuRememberOrder) > menuRememberCap {
		oldest := menuRememberOrder[0]
		menuRememberOrder = append(menuRememberOrder[:0], menuRememberOrder[1:]...)
		menuTriggerByMessage.Delete(oldest)
		menuRootByMessage.Delete(oldest)
	}
}

func setMenuTriggerPending(chatID int64, messageID int) {
	if messageID > 0 {
		menuTriggerPending.Store(chatID, messageID)
	}
}

func menuTriggerForMessage(chatID int64, messageID int) int {
	value, ok := menuTriggerByMessage.Load(menuTriggerKey(chatID, messageID))
	if !ok {
		return 0
	}
	triggerID, _ := value.(int)
	return triggerID
}

func menuRootForMessage(chatID int64, messageID int) (menuRoot, bool) {
	value, ok := menuRootByMessage.Load(menuTriggerKey(chatID, messageID))
	if !ok {
		return menuRoot{}, false
	}
	root, _ := value.(menuRoot)
	return root, true
}

func sendMenuMarkup(token string, chatID int64, text string, markup map[string]any) int {
	return sendNamedMenuMarkup(token, chatID, "", text, markup)
}

// sendNamedMenuMarkup sends a menu and remembers which menu it was, so returning to
// it re-renders from current state. An empty name keeps the stored copy, which is
// the right fallback for a one-off keyboard that is not a menu at all.
func sendNamedMenuMarkup(token string, chatID int64, name, text string, markup map[string]any) int {
	messageID := sendMessageWithMarkup(token, chatID, text, markup)
	if messageID == 0 {
		return 0
	}
	menuRootByMessage.Store(menuTriggerKey(chatID, messageID), menuRoot{name: name, text: text, markup: markup})
	if trigger, ok := menuTriggerPending.LoadAndDelete(chatID); ok {
		menuTriggerByMessage.Store(menuTriggerKey(chatID, messageID), trigger)
	}
	rememberMenuKey(menuTriggerKey(chatID, messageID))
	return messageID
}

func handleModelCommand(token string, chatID int64, text string) {
	parts := strings.Fields(text)
	if len(parts) < 2 || strings.TrimSpace(parts[1]) == "" {
		sendMenuMarkup(token, chatID, "Pick a model", menusInline("model"))
		return
	}
	if err := defaultState.setModel(parts[1]); err != nil {
		logger.Error("Failed to set model: " + err.Error())
		send(token, chatID, "I could not switch to that model. Try again from Model.")
		return
	}
	send(token, chatID, "✅ Using model "+parts[1])
}

func handleAgentCommand(token string, chatID int64, text string) {
	parts := strings.Fields(text)
	if len(parts) < 2 {
		sendMenuMarkup(token, chatID, "Pick how I should work", menusInline("agent"))
		return
	}
	agent := parts[1]
	if agent != "build" && agent != "plan" {
		send(token, chatID, "That mode does not exist. Use build (I make changes) or plan (I only plan).")
		return
	}
	if err := defaultState.setAgent(agent); err != nil {
		logger.Error("Failed to set agent: " + err.Error())
		send(token, chatID, "I could not change how I work just now. Try again.")
		return
	}
	send(token, chatID, "✅ Working style: "+agent)
}

func handleTodosCommand(token string, chatID int64) {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("todos: load settings: " + err.Error())
		send(token, chatID, "I could not load my settings, so I cannot show the to-do list.")
		return
	}
	store, err := todo.New(cfg.SessionFile)
	if err != nil {
		logger.Warn("todos: open list: " + err.Error())
		send(token, chatID, "I could not open the to-do list just now.")
		return
	}
	items, err := store.Load(goal.SessionKey(currentSessionID(chatID)))
	if err != nil {
		send(token, chatID, "Nothing on the to-do list here yet.")
		return
	}
	if len(items) == 0 {
		send(token, chatID, "Nothing on the to-do list here yet.")
		return
	}
	var lines []string
	for i, item := range items {
		lines = append(lines, fmt.Sprintf("%d. %s %s", i+1, todoStatusWords(string(item.Status)), item.Content))
	}
	text := "To do:\n" + strings.Join(lines, "\n")
	sendMenuMarkup(token, chatID, text, menus.InlineForChat("todos", 0, chatID, currentSessionID(chatID)))
}

// todoStatusWords says a to-do state in words, never the raw stored
// value.
func todoStatusWords(status string) string {
	switch status {
	case "in_progress":
		return "doing now:"
	case "completed":
		return "done:"
	case "canceled", "cancelled":
		return "dropped:"
	default:
		return "still to do:"
	}
}

func pluralTimes(n int) string {
	if n == 1 {
		return "time"
	}
	return "times"
}

func pluralReplies(n int) string {
	if n == 1 {
		return "reply"
	}
	return "replies"
}

func rejectedNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(", %d left out because the provider numbers did not add up", n)
}

// statusReport builds the single report behind /status, the keyboard Status
// button and the hub's Status button.
//
// These were separate paths producing different bodies for one menu:
// /status printed session and config facts, /context printed token and cache
// facts, and the Status button printed nothing at all, just the menu's name. All
// three attached the same keyboard, so the menu looked identical while the content
// underneath it changed. One report, one name: Status.
func statusReport(chatID int64) (string, error) {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("status settings: " + err.Error())
		return "", fmt.Errorf("I could not load my settings, so I cannot show status. Try again in a moment.")
	}
	store, err := configuredStore()
	if err != nil {
		logger.Warn("status chats: " + err.Error())
		return "", fmt.Errorf("I cannot see my chats right now, so I cannot show status. Try again in a moment.")
	}
	tokens, messages := 0, 0
	// cacheRead is a rendered string, not a number. The provider did not always
	// report counts that describe the request, and 0% is a claim while "unknown"
	// is the truth, so the two must not share a field.
	cacheRead := "not known yet (the provider numbers did not add up)"
	sessionTitle := "Untitled chat"
	// Cumulative usage across the whole session: billing, not a single request.
	// Input comes from the runs and output from the messages, because input is the
	// figure a provider has been observed misreporting and the runs are where we
	// checked it. sessionInputTokens holds that rule.
	var usageInput, usageOutput, usageReasoning int
	// inputNote is empty unless part of the input total had to be measured rather
	// than taken from the provider, in which case the line says so instead of
	// quietly presenting our own count as the provider's.
	measuredRuns := 0
	measuredTotal := 0
	// tp is the kept runs' decode rate: output tokens over the wall time they
	// took. Declared here so the report can say it even when the session block
	// below is the only place it can be measured.
	tp := throughput{}
	if sess, err := store.Load(goal.SessionKey(currentSessionID(chatID))); err == nil {
		messages = len(sess.Messages)
		sessionTitle = sess.DisplayTitle()
		// The used figure is the context in force, not all the text the session
		// ever stored: compacting trims the history, so summing every message
		// reported a session as 137% of its window while the request the provider
		// actually saw carried 87k. This is the estimate NeedsCompaction compares
		// against the trigger, so the card and the reason compaction did or did not
		// run are one number.
		tokens = sessionContextEstimate(cfg, sess)
		for _, message := range sess.Messages {
			usageOutput += message.Usage.OutputTokens
			usageReasoning += message.Usage.ReasoningTokens
		}
		// Input is summed from runs, not messages, because the runs are where the
		// provider's claim was reconciled against our own count. Output and
		// reasoning stay on messages: neither has been observed misreporting, and
		// the run total for them is the same number.
		var measured int
		usageInput, measured = sessionInputTokens(sess)
		measuredRuns = measured
		if measuredRuns > 0 {
			measuredTotal = len(sess.Runs)
		}
		if len(sess.Runs) > 0 {
			// Only report a cache percentage when the provider's token counts
			// describe this request. Some endpoints report a running total, and
			// dividing that by itself produces a ratio that drifts toward 1 and
			// looks like excellent caching while describing nothing.
			last := sess.Runs[len(sess.Runs)-1]
			if last.UsageTrust.Trusted {
				cacheRead = fmt.Sprintf("%d%%", int(last.Usage.CacheReadRatioFor(last.UsageTrust)*100))
			}
		}
		tp = measureThroughput(sess.Runs)
	}
	// The base config is not what is serving this session: a provider activated
	// from the menu lives in a profile, so reading cfg.LLM here reported an empty
	// model and the wrong context limit, which is worse than showing nothing.
	model := cfg.LLM.Model
	if _, profile, ok := defaultState.activeProviderProfile(); ok {
		if strings.TrimSpace(profile.Model) != "" {
			model = profile.Model
		}
	}
	activeProvider := defaultState.provider()
	// One resolver, shared with the runner: the configured limit governs, the
	// model's advertised window may lower it, and the floor covers an unset one.
	contextLimit := displayContextLimit(cfg)
	percent := 0
	if contextLimit > 0 {
		percent = tokens * 100 / contextLimit
	}
	if strings.TrimSpace(model) == "" {
		model = "unknown"
	}
	// The session total is the honest headline, and the estimate beside it is
	// explicitly labelled: the estimate is a character-count heuristic over stored
	// text, while the total is what the provider actually reported.
	//
	// Agent is included because the old /status showed it and the old /context did
	// not, and picking either report meant losing facts the other had. Endpoint is
	// reduced to a host: the full URL carries a path that is noise here and a key in
	// the case of some providers.
	_, agent := defaultState.values()
	if agent == "" {
		agent = "build"
	}
	endpoint := providerHost(activeProviderURL(cfg))
	// "input" is the uncached count: Run.Usage reports the prompt total, and the
	// cached part of it is billed at roughly a sixth of the price. Labelling it
	// saved a misreading, because the same number next to a 92% cache rate looks
	// like a cache that is not working. The count itself is the run-based one, so
	// a rejected provider figure is replaced by our own measurement rather than
	// printed.
	// Pending decisions are read through the shared control facade so Telegram
	// status does not maintain a second permission or question registry.
	pending := 0
	if sess, err := store.Load(goal.SessionKey(currentSessionID(chatID))); err == nil {
		pending = pendingDecisionCount(store, sess.ID)
	}
	var b strings.Builder
	b.WriteString("📊 Status\n")
	b.WriteString(fmt.Sprintf("Model: %s\n\n", model))
	if tokens > 0 {
		b.WriteString(fmt.Sprintf("Memory of this chat: %d%% full (%s of %s tokens)\n", percent, groupDigits(tokens), groupDigits(contextLimit)))
	} else {
		b.WriteString("Memory of this chat: the provider has not reported it yet\n")
	}
	b.WriteString(fmt.Sprintf("Chat: %s · %s · %d messages\n", sessionTitle, defaultState.project(chatID), messages))
	b.WriteString(fmt.Sprintf("Working style: %s\n\n", agent))
	if pending > 0 {
		if pending == 1 {
			b.WriteString("⏳ 1 thing is waiting for your answer.\n\n")
		} else {
			b.WriteString(fmt.Sprintf("⏳ %d things are waiting for your answer.\n\n", pending))
		}
	}
	b.WriteString("Details\n")
	b.WriteString(fmt.Sprintf("Used so far: %s sent fresh · %s written back · %s thinking\n", groupDigits(usageInput), groupDigits(usageOutput), groupDigits(usageReasoning)))
	b.WriteString(fmt.Sprintf("Came from cache: %s\n", cacheRead))
	if tp.Runs > 0 {
		b.WriteString(fmt.Sprintf("Speed: %s over %s of replies (%d timed)\n", humanRate(tp), humanSeconds(tp.Seconds), tp.Runs))
	}
	b.WriteString(fmt.Sprintf("Provider: %s · %s", activeProvider, endpoint))
	if measuredRuns > 0 {
		b.WriteString(fmt.Sprintf("\nSome of these numbers are my own count, because the provider numbers did not add up (%d of %d replies)", measuredRuns, measuredTotal))
	}
	return b.String(), nil
}

// sessionInputTokens totals the session's input tokens and reports how many runs
// had to be measured rather than believed.
//
// Summing message usage adds up every figure the session ever stored, including
// the ones reconciliation already rejected. One live session had a provider
// reporting a running total, and the naive sum turned 66,107 tokens actually sent
// into 4,111,306 reported, which is the number this line presents as what the
// session cost.
//
// An untrusted run contributes its own measurement instead, so the total stays a
// real count rather than falling to zero. A run stored before trust existed has
// no measurement and keeps whatever it reported, because a missing verdict on old
// data is not evidence that the data was wrong.
// sessionContextEstimate is the context figure the status card and the
// compaction report show.
//
// It has to be the same number the trigger uses: the provider-reported
// size of the last accepted request after the newest checkpoint. No local
// estimate is charged, so the card and the trigger cannot disagree about
// the scale of the same session. Zero means the provider has reported no
// post-checkpoint size yet.
func sessionContextEstimate(cfg *config.Config, sess *sessionstore.Session) int {
	if sess == nil {
		return 0
	}
	return compaction.ReportedContext(sess)
}

func sessionInputTokens(sess *sessionstore.Session) (total, measured int) {
	if sess == nil {
		return 0, 0
	}
	if len(sess.Runs) == 0 {
		for _, message := range sess.Messages {
			total += message.Usage.InputTokens
		}
		return total, 0
	}
	for _, run := range sess.Runs {
		if !run.UsageTrust.Trusted && run.UsageTrust.LocalInput > 0 {
			total += run.UsageTrust.LocalInput
			measured++
			continue
		}
		total += run.Usage.InputTokens
	}
	return total, measured
}

// groupDigits renders an integer with thousands separators, so a seven-figure
// token count is readable at a glance in a chat bubble.
func groupDigits(n int) string {
	if n < 0 {
		return "-" + groupDigits(-n)
	}
	digits := strconv.Itoa(n)
	if len(digits) <= 3 {
		return digits
	}
	var out strings.Builder
	lead := len(digits) % 3
	if lead > 0 {
		out.WriteString(digits[:lead])
	}
	for index := lead; index < len(digits); index += 3 {
		if out.Len() > 0 {
			out.WriteByte(',')
		}
		out.WriteString(digits[index : index+3])
	}
	return out.String()
}

func handleCatalogCommand(token string, chatID int64, text string) {
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return
	}
	switch strings.TrimPrefix(parts[0], "/") {
	default:
		send(token, chatID, "I do not know that list. Try /hub for the menu.")
	}
}

func handleSkillsCommand(token string, chatID int64) {
	skills, err := config.ListSkills()
	if err != nil {
		logger.Warn("skills list: " + err.Error())
		send(token, chatID, "I could not list your saved skills just now. Try again in a moment.")
		return
	}
	text := "Skills saved in " + config.SkillsDir()
	if len(skills) == 0 {
		send(token, chatID, text+": none yet. One folder per skill with a SKILL.md inside.")
		return
	}
	lines := make([]string, 0, len(skills))
	for i, sk := range skills {
		lines = append(lines, fmt.Sprintf("%d. %s: %s", i+1, sk.Name, sk.Description))
	}
	sendMenuMarkup(token, chatID, text, menus.InlineForChat("skill", 0, chatID, currentSessionID(chatID)))
}

func handleSnapshotsCommand(token string, chatID int64) {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("load settings: " + err.Error())
		send(token, chatID, "I could not load my settings just now. Try again in a moment.")
		return
	}
	store, err := snapshot.New(paths.SnapshotDir(cfg.SessionFile))
	if err != nil {
		logger.Warn("saved file copies: " + err.Error())
		send(token, chatID, "I cannot see my saved file copies right now.")
		return
	}
	entries, err := store.Entries()
	if err != nil {
		logger.Warn("saved file copies: " + err.Error())
		send(token, chatID, "I cannot see my saved file copies right now.")
		return
	}
	if len(entries) == 0 {
		send(token, chatID, "No saved file copies yet. I keep one automatically before I change a file.")
		return
	}
	var lines []string
	for i, entry := range entries {
		if i >= 10 {
			break
		}
		state := "existing"
		if !entry.Exists {
			state = "new file"
		}
		lines = append(lines, fmt.Sprintf("%d. `%s` (%s, %s)", i+1, entry.Path, state, entry.Timestamp.Format("2006-01-02 15:04")))
	}
	send(token, chatID, "Saved file copies:\n"+strings.Join(lines, "\n")+"\n\nTo undo the latest change to a file, send its path like this: /revert main.go")
}

func handleRevertCommand(token string, chatID int64, text string) {
	path := strings.TrimSpace(strings.TrimPrefix(text, "/revert"))
	if path == "" {
		send(token, chatID, "Tell me which file, like this: /revert main.go")
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(defaultState.project(chatID), path)
	}
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("load settings: " + err.Error())
		send(token, chatID, "I could not load my settings just now. Try again in a moment.")
		return
	}
	store, err := snapshot.New(paths.SnapshotDir(cfg.SessionFile))
	if err != nil {
		logger.Warn("saved file copies: " + err.Error())
		send(token, chatID, "I cannot see my saved file copies right now.")
		return
	}
	entry, err := store.RevertLatest(path)
	if err != nil {
		logger.Warn("undo file change: " + err.Error())
		send(token, chatID, "I could not undo that file change. Check the file name and try again.")
		return
	}
	send(token, chatID, "↩️ Put back "+entry.Path)
}

func menusInline(name string) map[string]any {
	return menusInlineForSession(name, "")
}

func menusInlineForSession(name, sessionID string) map[string]any {
	return menus.InlineForSession(name, 0, sessionID)
}

func handleSessions(token string, chatID int64) {
	store, err := configuredStore()
	if err != nil {
		logger.Error("Failed to open sessions: " + err.Error())
		send(token, chatID, "I cannot see my chats right now.")
		return
	}
	ids, err := store.ListTopLevel()
	if err != nil {
		logger.Error("Failed to list sessions: " + err.Error())
		send(token, chatID, "I cannot see my chats right now.")
		return
	}
	if len(ids) == 0 {
		send(token, chatID, "No chats yet. Use /new to start one.")
		return
	}
	var lines []string
	for i, id := range ids {
		sess, err := store.Load(id)
		if err != nil || sess.ID != id || id == "inbox" {
			continue
		}
		if len(sess.Messages) > 0 && (sess.Title == "" || (sess.TitleSource == "fallback" && sess.TitleAttempts < 3)) {
			scheduleSessionTitle(id)
		}
		if i >= 10 {
			lines = append(lines, fmt.Sprintf("... and %d more", len(ids)-10))
			break
		}
		lines = append(lines, fmt.Sprintf("• %s (%d messages)", sess.DisplayTitle(), len(sess.Messages)))
	}
	text := "Chats:\n" + strings.Join(lines, "\n")
	sendMenuMarkup(token, chatID, text, menus.InlineForChat("session", 0, chatID, currentSessionID(chatID)))
}

// handleStatus shows harness status -> maps to soraacode session/status.ts + llm/route
func handleStatus(token string, chatID int64) {
	text, err := statusReport(chatID)
	if err != nil {
		send(token, chatID, err.Error())
		return
	}
	sendMenuMarkup(token, chatID, text, menus.InlineForSession("status", 0, currentSessionID(chatID)))
}

// handleAbort cancels running operations -> maps to soraacode session/interrupt.ts + run-control
// abortCleanupDelay is how long the /stop exchange stays visible. A variable
// so tests do not wait two seconds for the cleanup.
var abortCleanupDelay = 2 * time.Second

// handleAbort stops the active run and answers briefly. Both the /stop message
// and the reply are transient: they are deleted once abortCleanupDelay has
// passed, so the chat is not left with a command that has already done its job.
// Deletion is best effort; a failure is logged, never surfaced.
func handleAbort(token string, chatID int64, messageID int) {
	text := "Nothing is running right now."
	if stopped, _ := stopActiveRun(chatID); stopped {
		text = "🛑 Stopped."
	}
	// An explicit stop also stops background children, which no longer die
	// with the run: they are cancelled only here or at shutdown.
	sessionRuns.cancelWork(chatID)
	replyID := send(token, chatID, text)
	go func() {
		time.Sleep(abortCleanupDelay)
		for _, id := range []int{messageID, replyID} {
			if id == 0 {
				continue
			}
			if err := deleteTelegramMessage(token, chatID, id); err != nil {
				logger.Warn("stop message not deleted: " + err.Error())
			}
		}
	}()
}

// providerConfirmCleanupDelay is how long the "configured and active"
// confirmation stays visible. A variable so tests do not wait eight seconds.
var providerConfirmCleanupDelay = 8 * time.Second

// scheduleProviderConfirmDelete removes a provider success confirmation after
// providerConfirmCleanupDelay. Best effort: a failed delete is logged, never
// surfaced, and a zero id (the send failed) schedules nothing.
func scheduleProviderConfirmDelete(token string, chatID int64, messageID int) {
	if messageID == 0 {
		return
	}
	go func() {
		time.Sleep(providerConfirmCleanupDelay)
		if err := deleteTelegramMessage(token, chatID, messageID); err != nil {
			logger.Warn("provider confirmation not deleted: " + err.Error())
		}
	}()
}

// handleCompaction shows compaction level -> maps to soraacode session/compaction.ts + overflow.ts + context-epoch.ts
func handleCompaction(token string, chatID int64, text string) {
	parts := strings.Fields(text)
	if len(parts) == 1 {
		cfg, _ := config.Load()
		store, _ := configuredStore()
		tokens, compactions := 0, 0
		if store != nil {
			if sess, err := store.Load(goal.SessionKey(currentSessionID(chatID))); err == nil {
				// The same estimate the trigger uses, so this figure cannot
				// disagree with whether compaction ran.
				tokens = sessionContextEstimate(cfg, sess)
				for _, message := range sess.Messages {
					if message.Compaction != nil {
						compactions++
					}
				}
			}
		}
		limit := displayContextLimit(cfg)
		text := fmt.Sprintf("🗜️ Memory of this chat\n• About %d of %d tokens used\n• Tidied %d %s so far\n• The most recent part always stays as it is", tokens, limit, compactions, pluralTimes(compactions))
		sendMenuMarkup(token, chatID, text, menus.Inline("compaction_level", 0))
		return
	}
	level := parts[1]
	if level == "compact" || level == "now" {
		requestForcedCompaction(currentSessionID(chatID))
		send(token, chatID, "🗜️ I will tidy my memory of this chat before your next message.")
		return
	}
	send(token, chatID, "Use /compaction to see how full my memory of this chat is, or /compaction now to tidy it before your next message.")
}

func handlePendingInput(token string, chatID, messageID int64, text string) bool {
	if chatID < 0 {
		// Pending flows are private-chat state: provider setup, paste-back
		// sign-in codes, API keys, renames, model search. A flow armed
		// against a group chat (an older build, a stale keyboard) is
		// cancelled, never completed, and the owner is redirected to the
		// private chat. Completing it here would render sign-in material
		// in front of members and let a member race a device login.
		armed := false
		for _, pending := range []*sync.Map{
			&pendingTitleSetting, &pendingSessionAction,
			&pendingModelSearch, &pendingModelQuery, &pendingProvider,
		} {
			if _, ok := pending.LoadAndDelete(chatID); ok {
				armed = true
			}
		}
		if armed {
			redirectPrivateFlow(token, ownerID())
		}
		return armed
	}
	if value, ok := pendingTitleSetting.LoadAndDelete(chatID); ok {
		if value.(string) == "model" {
			if err := saveTitleModel(text); err != nil {
				logger.Error("Model save failed: " + err.Error())
				send(token, chatID, "I could not save that model. Try again from Model.")
				return true
			}
			sendMenuMarkup(token, chatID, "✅ Chat titles will use that model now.", menus.InlineForChat("title_settings", 0, chatID, currentSessionID(chatID)))
		} else {
			saveErr := saveTitleKey(text)
			_ = deleteTelegramMessage(token, chatID, int(messageID))
			if saveErr != nil {
				logger.Error("title key save: " + saveErr.Error())
				send(token, chatID, "I could not save that key. Send it again from Title settings.")
				return true
			}
			sendMenuMarkup(token, chatID, "🔑 Gemini key saved.", menus.InlineForChat("title_settings", 0, chatID, currentSessionID(chatID)))
		}
		return true
	}
	if value, ok := pendingSessionAction.LoadAndDelete(chatID); ok {
		action := value.(sessionAction)
		if action.Action == "rename" {
			if err := renameSession(action.ID, text); err != nil {
				logger.Error("Rename failed: " + err.Error())
				send(token, chatID, "I could not rename that chat just now. Try again.")
				return true
			}
			sendMenuMarkup(token, chatID, "✏️ Chat renamed.", menus.InlineForChat("session", 0, chatID, currentSessionID(chatID)))
		}
		return true
	}
	if _, ok := pendingModelSearch.LoadAndDelete(chatID); ok {
		pendingModelQuery.Store(chatID, text)
		sendMenuMarkup(token, chatID, "🔎 Model search", menus.ModelCatalogPaged(chatID, text, "s", 0))
		return true
	}
	if value, ok := pendingProvider.Load(chatID); ok {
		draft := value.(providerDraft)
		switch draft.Stage {
		case "subscription_model":
			// A typed model for one subscription provider. The draft
			// names that provider, so the model saves there and
			// switches to it, never to the provider that was active
			// when the menu opened.
			if strings.EqualFold(strings.TrimSpace(text), "cancel") {
				pendingProvider.Delete(chatID)
				send(token, chatID, "Model entry cancelled. Nothing changed.")
				return true
			}
			if strings.TrimSpace(text) == "" {
				send(token, chatID, "Send a model name, it cannot be blank.")
				return true
			}
			pendingProvider.Delete(chatID)
			if err := applySubscriptionModel(token, chatID, draft.ID, strings.TrimSpace(text)); err != nil {
				send(token, chatID, err.Error()+".")
				if subscriptionModelProblem(err) {
					presentSubscriptionModelPicker(token, chatID, draft.ID)
				}
			}
			return true
		case "url":
			if !strings.HasPrefix(text, "http://") && !strings.HasPrefix(text, "https://") {
				logger.Warn("provider onboarding rejected a URL that is not http(s)")
				send(token, chatID, "That address needs to start with http:// or https://. Send it again.")
				return true
			}
			logger.Info("provider onboarding: url accepted")
			draft.URL = text
			// Name the provider after its endpoint: every custom provider used
			// to be stored as "custom", so a second one overwrote the first.
			draft.ID = uniqueProviderID(providerIDFromURL(text), text, defaultState.providerProfiles())
			draft.Stage = "model"
			pendingProvider.Store(chatID, draft)
			logger.Info("provider onboarding: awaiting model id")
			send(token, chatID, "Send the model name for "+draft.ID+".")
			return true
		case "model":
			if strings.TrimSpace(text) == "" {
				send(token, chatID, "Send a model name, it cannot be blank.")
				return true
			}
			draft.Model = text
			if draft.Key != "" {
				// OpenCode key-first onboarding: model now chosen manually, save.
				pendingProvider.Delete(chatID)
				if err := opencodeauth.Save(opencodeauth.Credential{APIKey: draft.Key}); err != nil {
					logger.Warn("save OpenCode key: " + err.Error())
					send(token, chatID, "I could not save that key. Try again from Provider.")
					return true
				}
				profile := config.ProviderProfile{URL: draft.URL, Model: draft.Model, Subscription: llm.OpenCodeSubscription}
				if err := defaultState.setProviderProfile(draft.ID, profile); err != nil {
					logger.Warn("Provider switch: " + err.Error())
					send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
					return true
				}
				if err := defaultState.setProvider(draft.ID); err != nil {
					logger.Warn("Provider switch: " + err.Error())
					send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
					return true
				}
				send(token, chatID, "✅ Using "+draft.ID+" with model "+draft.Model+". Say something to try it.")
				return true
			}
			if draft.ID == llm.HermesSubscription {
				pendingProvider.Delete(chatID)
				profile := config.ProviderProfile{Model: draft.Model, Subscription: llm.HermesSubscription}
				if err := defaultState.setProviderProfile(draft.ID, profile); err != nil {
					logger.Warn("Provider switch: " + err.Error())
					send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
					return true
				}
				if err := defaultState.setProvider(draft.ID); err != nil {
					logger.Warn("Provider switch: " + err.Error())
					send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
					return true
				}
				send(token, chatID, "🔐 Using Hermes. Make sure you are signed in there, then say something.")
				return true
			}
			draft.Stage = "key"
			pendingProvider.Store(chatID, draft)
			logger.Info("provider onboarding: model accepted, awaiting api key")
			send(token, chatID, "Send the key for "+draft.ID+". I will delete that message once it is saved.")
			return true
		case "key":
			if strings.TrimSpace(text) == "" {
				send(token, chatID, "Send the key, it cannot be blank.")
				return true
			}
			if draft.Model == "" {
				if profile, ok := currentProfile(draft.ID); ok {
					draft.Model = profile.Model
				}
			}
			if draft.Model == "" {
				draft.Key = text
				draft.Stage = "model"
				pendingProvider.Store(chatID, draft)
				send(token, chatID, "Send the model name for "+draft.ID+".")
				return true
			}
			pendingProvider.Delete(chatID)
			// Prove the base URL, model, and key work together before storing
			// them, so a bad combination is reported here rather than on the
			// user's first real task.
			var verifyErr error
			if draft.ID == llm.OpenCodeSubscription {
				// Zen judges the key on its own credential route: GET /models
				// answers 200 for a working key and 401 "Invalid credential"
				// for a bad one, with no model involved. A completion probe
				// would tie the verdict to one model id, and the gateway
				// refuses per model, so a good key could fail here. The
				// header contract still rides along: it is what real
				// traffic sends.
				verifyErr = verifyOpenCodeKey(context.Background(), draft.URL, text,
					opencodeauth.RequestHeaders("verify", ""))
			} else {
				verifyErr = verifyProvider(context.Background(), draft.URL, text, draft.Model)
			}
			if verifyErr != nil {
				logger.Warn("provider onboarding verification failed for " + draft.ID + ": " + verifyErr.Error())
				send(token, chatID, providerCheckFailureText(verifyErr))
				return true
			}
			logger.Info("provider onboarding: verified " + draft.ID)
			profile := config.ProviderProfile{URL: draft.URL, Model: draft.Model}
			if draft.ID == llm.OpenCodeSubscription {
				// The key goes into the encrypted store beside the OAuth tokens
				// rather than into provider_api_key_, because that is where
				// opencodeauth reads it and because the store is encrypted while
				// the profile field is not.
				if err := opencodeauth.Save(opencodeauth.Credential{APIKey: text}); err != nil {
					logger.Warn("save OpenCode key: " + err.Error())
					send(token, chatID, "I could not save that key. Try again from Provider.")
					return true
				}
				profile.Subscription = llm.OpenCodeSubscription
			} else {
				if err := secret.Set("provider_api_key_"+draft.ID, text); err != nil {
					logger.Warn("save provider key: " + err.Error())
					send(token, chatID, "I could not save that key. Try again from Provider.")
					return true
				}
			}
			// The key is stored now, so the message that carried it has served
			// its purpose: delete it from the chat immediately instead of
			// leaving a credential sitting in plain sight. Best effort and
			// reported honestly, as in handleCapturedSecret: a failed delete
			// does not fail the setup, it tells the user to remove it by hand.
			var keyDeleteErr error
			if messageID != 0 {
				keyDeleteErr = deleteTelegramMessage(token, chatID, int(messageID))
				if keyDeleteErr != nil {
					logger.Warn("provider onboarding: could not delete key message for " + draft.ID + ": " + keyDeleteErr.Error())
				}
			}
			if err := defaultState.setProviderProfile(draft.ID, profile); err != nil {
				logger.Warn("Provider switch: " + err.Error())
				send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
				return true
			}
			if err := defaultState.setProvider(draft.ID); err != nil {
				logger.Warn("Provider switch: " + err.Error())
				send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
				return true
			}
			confirm := "✅ Using " + draft.ID + " now. Say something to try it."
			if keyDeleteErr != nil {
				confirm += "\n\nI could not delete your API key message, so it is still in this chat. Please delete it yourself. The key is stored safely either way."
			}
			// The button opens the existing provider menu rather than listing
			// providers again here: one screen owns that list.
			confirmID := sendMenuMarkup(token, chatID, confirm, map[string]any{
				"inline_keyboard": [][]map[string]string{
					{{"text": "Switch model", "callback_data": "menu:provider"}},
				},
			})
			// The confirmation is transient: the provider is listed in the
			// menu from now on, so the notice clears itself instead of
			// lingering in the chat.
			scheduleProviderConfirmDelete(token, chatID, confirmID)
			return true
		case "code":
			// The Claude browser-login paste-back goes to its own stage
			// handler; the DeepSeek path below must not see it.
			if draft.ID == llm.ClaudeSubscription {
				return handleClaudeCodeStage(token, chatID, text)
			}
			// The Gemini browser-login paste-back: a callback URL or a bare
			// code, same shape as DeepSeek's.
			if draft.ID == llm.GeminiSubscription {
				return handleGeminiCodeStage(token, chatID, text)
			}
			// The DeepSeek browser-login paste-back. The text is an
			// authorization code, not a task, and it belongs to the flow that
			// is waiting for this chat — never to a flow from another chat.
			if draft.ID != llm.DeepSeekSubscription {
				pendingProvider.Delete(chatID)
				return true
			}
			return handleDeepSeekCodeStage(token, chatID, text)
		}
	}

	return false
}

func handleScheduleCommand(token string, chatID int64, actor runActor, text string) {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("load settings: " + err.Error())
		send(token, chatID, "I could not load my settings just now. Try again in a moment.")
		return
	}
	store, err := scheduler.New(cfg.SchedulerFile)
	if err != nil {
		logger.Warn("schedules: " + err.Error())
		send(token, chatID, "I cannot see my schedules right now.")
		return
	}
	parts := strings.Fields(text)
	if len(parts) == 1 || parts[1] == "list" {
		sendMenuMarkup(token, chatID, "⏰ Schedules", menus.InlineForChat("schedule", 0, chatID, currentSessionID(chatID)))
		return
	}
	switch parts[1] {
	case "add":
		if len(parts) < 4 {
			send(token, chatID, "Like this: /schedule add 30m check the build")
			return
		}
		interval, err := time.ParseDuration(parts[2])
		if err != nil || interval < time.Minute {
			send(token, chatID, "Give a gap of at least a minute, like 30m or 2h.")
			return
		}
		job := scheduler.Job{
			ID:          fmt.Sprintf("job_%d", time.Now().UnixNano()),
			Name:        "scheduled task",
			Prompt:      strings.Join(parts[3:], " "),
			SessionID:   currentSessionID(chatID),
			ChatID:      chatID,
			CreatorID:   actor.userID,
			CreatorRole: actorRoleName(actor),
			Scope:       telegramPrivacyScope(chatID),
			Project:     defaultState.project(chatID),
			Interval:    interval,
		}
		if err := store.Add(job); err != nil {
			logger.Error("Schedule add failed: " + err.Error())
			send(token, chatID, "I could not set that schedule just now. Try again.")
			return
		}
		send(token, chatID, "Set. I will do that every "+parts[2]+": "+strings.Join(parts[3:], " ")+"\nRemove it with /schedule remove "+job.ID)
	case "remove":
		if len(parts) < 3 {
			send(token, chatID, "Name the one to remove, like this: /schedule remove job_123. /schedule shows the ids.")
			return
		}
		removed, err := store.RemoveAuthorized(parts[2], actor.userID, !actor.restricted)
		if err != nil {
			logger.Error("Schedule remove failed: " + err.Error())
			send(token, chatID, "I could not remove that schedule just now. Try again.")
			return
		}
		if removed {
			send(token, chatID, "That schedule is removed. It will not run again.")
		} else {
			send(token, chatID, "I could not find that schedule.")
		}
	default:
		send(token, chatID, "Try one of these: /schedule, /schedule add 30m check the build, or /schedule remove job_123.")
	}
}

// handleHelp shows full command list -> maps to soraacode bot/commands/definitions.js
func handleFullHelp(token string, chatID int64) {
	catalog := commandCatalog()
	lines := make([]string, 0, len(catalog)+2)
	lines = append(lines, "Ceraa commands:")
	for _, command := range catalog {
		lines = append(lines, "/"+command.Command+" - "+command.Description)
	}
	lines = append(lines, "", "Or just type what you need.")
	send(token, chatID, strings.Join(lines, "\n"))
}

// displayContextLimit reports the limit in force, resolved by the same rule the
// runner uses rather than a second copy of the precedence.
//
// An unset profile limit is not "no window": the floor governs, and the model's
// advertised window may lower it. Rendering the raw zero would tell the user the
// model has no context window at all, which is both wrong and alarming.
func displayContextLimit(cfg *config.Config) int {
	limit, _, _ := resolveContextLimitForDisplay(cfg)
	return limit
}

// resolveContextLimitForDisplay resolves the effective context limit exactly as
// the runner does, including the model's advertised window when the catalog can
// supply it, so the dashboard cannot report one number while the runner budgets
// against another. The catalog is only ever allowed to lower the limit, so a
// catalog that is missing, stale or unreachable leaves the configured limit in
// force. The advertised window is returned as well, for the row that explains
// what the model could take.
func resolveContextLimitForDisplay(cfg *config.Config) (int, llm.ContextWindowSource, int) {
	configured, model := 0, ""
	if cfg != nil {
		active := cfg.ActiveLLM()
		configured, model = active.ContextLimit, active.Model
		if _, profile, ok := defaultState.activeProviderProfile(); ok {
			if profile.ContextLimit > 0 {
				configured = profile.ContextLimit
			}
			if strings.TrimSpace(profile.Model) != "" {
				model = profile.Model
			}
		}
	}
	advertised := 0
	if cfg != nil && strings.TrimSpace(model) != "" {
		client := llm.NewCatalogClient(cfg.ModelCatalogURL, cfg.ModelCatalogCache, time.Duration(cfg.ModelCatalogRefreshHours)*time.Hour)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if meta, err := client.Lookup(ctx, model); err == nil {
			advertised = meta.ContextWindow
		}
	}
	limit, source := llm.ResolveContextWindow(configured, llm.ModelMetadata{ContextWindow: advertised})
	return limit, source, advertised
}

// activeProviderURL is the endpoint of the provider that is actually serving.
//
// The base config is not what serves a session once a provider has been activated
// from the menu, so reading cfg.LLM reported an empty URL for a working install.
func activeProviderURL(cfg *config.Config) string {
	provider := cfg.ActiveLLM()
	if _, profile, ok := defaultState.activeProviderProfile(); ok && strings.TrimSpace(profile.URL) != "" {
		return profile.URL
	}
	return provider.URL
}

// providerHost reduces a base URL to a host for display.
func providerHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "unknown"
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return trimmed
	}
	return parsed.Host
}
