package telegram

import (
	"ceraa/harness/llm"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/permission"
	"ceraa/harness/scheduler"
	"ceraa/harness/todo"
	"ceraa/harness/tool"
	"ceraa/internal/buddyauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/telegram/menus"
)

func answerCallback(token, id string) {
	if id == "" {
		return
	}
	body, _ := json.Marshal(map[string]string{"callback_query_id": id})
	url := api("answerCallbackQuery", token)
	go func() {
		resp, err := doTelegramPost(url, body)
		if err != nil {
			logger.Warn("Telegram answerCallbackQuery failed: " + err.Error())
		}
		discardTelegramResponse(resp)
	}()
}

// editCallback replaces a message's text and keyboard.
//
// Like send(), it sets no parse_mode, so markup in the text renders literally.
// HTML mode is all-or-nothing and an unescaped < makes Telegram reject the whole
// edit, so a parse failure falls back to plain text rather than leaving the old
// message on screen.
func editCallback(token string, chatID int64, messageID int, text string, markup map[string]any) {
	editMessageText(token, chatID, messageID, text, markup, "")
}

func editHTML(token string, chatID int64, messageID int, text string, markup map[string]any) {
	editMessageText(token, chatID, messageID, text, markup, "HTML")
}

func editMessageText(token string, chatID int64, messageID int, text string, markup map[string]any, parseMode string) {
	payload := map[string]any{"chat_id": chatID, "message_id": messageID}
	if text != "" {
		payload["text"] = text
		if parseMode != "" {
			payload["parse_mode"] = parseMode
		}
	}
	if markup == nil {
		payload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
	} else {
		payload["reply_markup"] = markup
	}
	body, _ := json.Marshal(payload)
	resp, err := doTelegramPost(api("editMessageText", token), body)
	if err == nil {
		discardTelegramResponse(resp)
		return
	}
	if parseMode != "" && isTelegramParseError(err) {
		fallback := map[string]any{"chat_id": chatID, "message_id": messageID}
		if text != "" {
			fallback["text"] = text
		}
		if markup == nil {
			fallback["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
		} else {
			fallback["reply_markup"] = markup
		}
		fallbackBody, _ := json.Marshal(fallback)
		fallbackResp, fallbackErr := doTelegramPost(api("editMessageText", token), fallbackBody)
		if fallbackErr == nil {
			discardTelegramResponse(fallbackResp)
			return
		}
		err = fallbackErr
	}
	logger.Warn("Telegram editMessageText failed: " + err.Error())
	discardTelegramResponse(resp)
}

func removeCallbackMarkup(token string, chatID int64, messageID int, text string) {
	emptyMarkup := map[string]any{"inline_keyboard": [][]any{}}
	body, _ := json.Marshal(map[string]any{"chat_id": chatID, "message_id": messageID, "reply_markup": emptyMarkup})
	resp, err := doTelegramPost(api("editMessageReplyMarkup", token), body)
	if resp != nil {
		var result struct {
			Ok bool `json:"ok"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err == nil && decodeErr == nil && result.Ok {
			return
		}
	}
	if text == "" {
		text = "Closed"
	}
	body, _ = json.Marshal(map[string]any{"chat_id": chatID, "message_id": messageID, "text": text, "reply_markup": emptyMarkup})
	resp, err = doTelegramPost(api("editMessageText", token), body)
	if err != nil {
		logger.Warn("Telegram menu close fallback failed: " + err.Error())
	}
	discardTelegramResponse(resp)
}

func closeCallbackMenu(token string, chatID int64, menuMessageID int, currentText string) {
	if root, ok := menuRootForMessage(chatID, menuMessageID); ok && currentText != root.text {
		// Re-render a named root rather than replaying it. The stored keyboard is a
		// snapshot: it was drawn when this menu was opened, and anything that changed
		// since then is invisible in it. A hub is the clearest case, because every
		// provider row is labelled by state, so a snapshot taken before a provider
		// switch goes on naming the old provider as active.
		if root.name != "" {
			// Keep the body the menu was sent with. Only the keyboard went stale -
			// that is the entire point of re-rendering - and substituting a
			// name-derived label would change the text a close compares against.
			body := root.text
			if text, ok := menuReportText(root.name, chatID); ok {
				body = text
			}
			markup := menus.InlineForChat(root.name, 0, chatID, currentSessionID(chatID))
			editCallback(token, chatID, menuMessageID, body, markup)
			// Record what was just drawn. Returning here without updating left the
			// original snapshot in place, so currentText never equalled root.text
			// and every later Close re-rendered instead of deleting. The message
			// could not be closed at all, and the second tap was refused by
			// Telegram as "message is not modified".
			menuRootByMessage.Store(menuTriggerKey(chatID, menuMessageID), menuRoot{name: root.name, text: body, markup: markup})
			rememberMenuKey(menuTriggerKey(chatID, menuMessageID))
			return
		}
		editCallback(token, chatID, menuMessageID, root.text, root.markup)
		menuRootByMessage.Store(menuTriggerKey(chatID, menuMessageID), root)
		rememberMenuKey(menuTriggerKey(chatID, menuMessageID))
		return
	}
	triggerMessageID := menuTriggerForMessage(chatID, menuMessageID)
	if err := deleteTelegramMessage(token, chatID, menuMessageID); err != nil {
		logger.Warn("Telegram menu close delete failed: " + err.Error())
	}
	if triggerMessageID > 0 && triggerMessageID != menuMessageID {
		if err := deleteTelegramMessage(token, chatID, triggerMessageID); err != nil {
			logger.Warn("Telegram menu trigger delete failed: " + err.Error())
		}
	}
	menuTriggerByMessage.Delete(menuTriggerKey(chatID, menuMessageID))
	menuRootByMessage.Delete(menuTriggerKey(chatID, menuMessageID))
	menuTriggerPending.Delete(chatID)
}

// callbackQuery is one inline-keyboard tap.
//
// A named type rather than an anonymous struct: Go compares anonymous struct types
// structurally, so a caller has to repeat every field and tag in the exact order to
// satisfy the parameter, which is a trap for any test that wants to drive the
// handler directly.
type callbackQuery struct {
	ID   string `json:"id"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Data    string             `json:"data"`
	Message *tgCallbackMessage `json:"message"`
}

// tgCallbackMessage is the message a tapped button was attached to. Chat
// type decides whether the tap is private furniture or a group tap, and
// the thread id routes the reply back into its topic.
type tgCallbackMessage struct {
	Chat            tgChat `json:"chat"`
	MessageID       int    `json:"message_id"`
	MessageThreadID int    `json:"message_thread_id"`
	Text            string `json:"text"`
}

func handleCallback(token string, q *callbackQuery) {
	answerCallback(token, q.ID)
	if q.Message == nil {
		fmt.Printf("callback missing message id=%s data=%q\n", q.ID, q.Data)
		return
	}
	fmt.Printf("callback handle id=%s data=%q message=%d\n", q.ID, q.Data, q.Message.MessageID)
	chatID := q.Message.Chat.ID
	data := q.Data
	if chatID < 0 {
		// Defense in depth behind handleGroupCallback: the private
		// handler must never render owner furniture into a group, even
		// if a future dispatch path forgets to route group taps away.
		// Only the group-safe allowlist runs here, and only for the
		// owner; a member tap is silence.
		if q.From.ID != ownerID() {
			return
		}
		if !groupCallbackSafe(data) {
			redirectPrivateFlow(token, ownerID())
			return
		}
		if data == "close" || data == "close_menu" {
			// Closing in a group only strips the keyboard. The private
			// close path re-renders the menu root, which would put the
			// hub back in front of members.
			menuTriggerByMessage.Delete(menuTriggerKey(chatID, q.Message.MessageID))
			menuRootByMessage.Delete(menuTriggerKey(chatID, q.Message.MessageID))
			menuTriggerPending.Delete(chatID)
			removeCallbackMarkup(token, chatID, q.Message.MessageID, "Closed")
			return
		}
		if data == "noop" || data == "group:enable" {
			return
		}
	}
	if triggerMessageID := menuTriggerForMessage(chatID, q.Message.MessageID); triggerMessageID > 0 {
		setMenuTriggerPending(chatID, triggerMessageID)
	} else {
		menuTriggerPending.Delete(chatID)
	}
	if data == "close" || data == "close_menu" {
		closeCallbackMenu(token, chatID, q.Message.MessageID, q.Message.Text)
		return
	}
	if data == "noop" {
		return
	}
	if data == "title_model:custom" {
		pendingTitleSetting.Store(chatID, "model")
		markup := map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "Cancel", "callback_data": "title_setting_cancel"}}}}
		sendMenuMarkup(token, chatID, "Send the model name to use for chat titles.", markup)
		return
	}
	if data == "title_key:set" {
		pendingTitleSetting.Store(chatID, "key")
		markup := map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "Cancel", "callback_data": "title_setting_cancel"}}}}
		sendMenuMarkup(token, chatID, "Send the Gemini key. I will store it safely and never show it back.", markup)
		return
	}
	if data == "title_setting_cancel" {
		pendingTitleSetting.Delete(chatID)
		editCallback(token, chatID, q.Message.MessageID, "Title setting cancelled. Nothing changed.", menus.InlineForChat("title_settings", 0, chatID, currentSessionID(chatID)))
		return
	}
	if data == "title_test" {
		title, err := testTitleModel()
		if err != nil {
			logger.Error("Title model test failed: " + err.Error())
			send(token, chatID, "That title model did not answer. Try another one.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "🧪 That model works for titles: "+title, menus.InlineForChat("title_settings", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "onboarding:provider:") {
		providerID := strings.TrimPrefix(data, "onboarding:provider:")
		draft := providerDraft{ID: providerID, Stage: "model"}
		switch providerID {
		case "hermes":
			draft.URL = ""
		case "codex":
			// Codex needs no URL and no key: the endpoint is fixed and the
			// credential comes from the device login. Selecting it either
			// activates immediately or starts that login, so there is nothing to
			// ask the user for here.
			selectCodexProvider(token, chatID)
			return
		case "custom":
			draft.Stage = "url"
		default:
			send(token, chatID, "I do not know that provider. Pick one from Provider.")
			return
		}
		pendingProvider.Store(chatID, draft)
		if draft.Stage == "url" {
			send(token, chatID, "Send the provider address, starting with https://.")
		} else {
			send(token, chatID, "Send the model name for "+providerID+".")
		}
		return
	}
	if data == "onboarding:claim" {
		claimed, err := defaultState.claimAllowedUserID(q.From.ID)
		if err != nil {
			logger.Error("claim allowlist: " + err.Error())
			send(token, chatID, "I could not lock this bot to your account just now. Tap Claim again in a moment.")
			return
		}
		if !claimed {
			send(token, chatID, "🔒 This bot is already locked to another Telegram account.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "🔒 Locked to your Telegram account. Only you can use me here.", nil)
		return
	}

	if data == "skill:view" {
		editCallback(token, chatID, q.Message.MessageID, "\U0001F9E9 Saved skills", menus.InlineForChat("skill", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "skill:show:") {
		name := strings.TrimPrefix(data, "skill:show:")
		if name == "" || strings.Contains(name, "/") || strings.Contains(name, "..") {
			send(token, chatID, "I do not know that skill.")
			return
		}
		body, err := os.ReadFile(filepath.Join(config.SkillsDir(), name, "SKILL.md"))
		if err != nil {
			send(token, chatID, "I could not find a skill called "+name+".")
			return
		}
		text := truncateRunesSuffix(string(body), 3500, "\n\n... (truncated)")
		send(token, chatID, "\U0001F9E9 "+name+"\n\n"+text)
		return
	}
	if data == "schedule:view" {
		editCallback(token, chatID, q.Message.MessageID, "⏰ Schedules", menus.InlineForChat("schedule", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "schedule:preset:") {
		preset := strings.TrimPrefix(data, "schedule:preset:")
		interval, err := time.ParseDuration(preset)
		if err != nil || interval < time.Minute {
			send(token, chatID, "That gap does not work. Use something like 30m or 2h.")
			return
		}
		// No capture is armed: the task is typed in the same message as the
		// interval, so nothing sent next can be swallowed as a schedule
		// prompt by a forgotten pending state.
		send(token, chatID, "Type it in one message, like this: /schedule add "+preset+" check the build")
		return
	}
	if strings.HasPrefix(data, "schedule:remove:") {
		removed := false
		cfg, err := config.Load()
		if err != nil {
			logger.Warn("schedule remove settings: " + err.Error())
		} else if store, storeErr := scheduler.New(cfg.SchedulerFile); storeErr != nil {
			logger.Warn("schedule remove: " + storeErr.Error())
		} else if ok, removeErr := store.RemoveAuthorized(strings.TrimPrefix(data, "schedule:remove:"), q.From.ID, q.From.ID == ownerID()); removeErr != nil {
			logger.Warn("schedule remove: " + removeErr.Error())
		} else {
			removed = ok
		}
		text := "That schedule is removed. It will not run again."
		if !removed {
			text = "I could not remove that schedule, so it may still run. Open Schedules and try again."
		}
		editCallback(token, chatID, q.Message.MessageID, text, menus.InlineForChat("schedule", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "menu:") {
		name := strings.TrimPrefix(data, "menu:")
		// The session switcher's pager re-enters with a page segment:
		// menu:session:<page>. The switch itself stays on attach_session, so
		// the nav row only ever re-renders the list.
		if spec, ok := strings.CutPrefix(name, "session:"); ok {
			page, _ := strconv.Atoi(spec)
			if page < 0 {
				page = 0
			}
			menu := menus.InlineForChat("session", page, chatID, currentSessionID(chatID))
			body := "📋 Chats"
			if text, ok := menu["text"].(string); ok && text != "" {
				body = text
			}
			editCallback(token, chatID, q.Message.MessageID, body, menu)
			return
		}
		// The model catalog pager re-enters with a tier and page segment:
		// menu:model_catalog:<tier>:<page>. The search tier keeps its query
		// in the pending map so the buttons stay short.
		if spec, ok := strings.CutPrefix(name, "model_catalog:"); ok {
			tier, pageStr, _ := strings.Cut(spec, ":")
			page, _ := strconv.Atoi(pageStr)
			if page < 0 {
				page = 0
			}
			query := ""
			if tier == "s" {
				if value, ok := pendingModelQuery.Load(chatID); ok {
					query, _ = value.(string)
				}
			}
			menu := menus.ModelCatalogPaged(chatID, query, tier, page)
			body := "📋 Models"
			if text, ok := menu["text"].(string); ok && text != "" {
				body = text
			}
			editCallback(token, chatID, q.Message.MessageID, body, menu)
			return
		}
		// A menu that reports something has to say it. The generic handler used to
		// send the menu's own name as the whole body, so tapping Status produced the
		// word "status" above a row of buttons while /status printed a full report
		// under an identical keyboard. A title is only a fallback for menus that
		// genuinely are just buttons.
		body := "📋 " + name
		if text, ok := menuReportText(name, chatID); ok {
			body = text
		}
		editCallback(token, chatID, q.Message.MessageID, body, menus.InlineForChat(name, 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "select_model:") {
		model := strings.TrimPrefix(data, "select_model:")
		if err := defaultState.setModel(model); err != nil {
			logger.Error("Failed to set model: " + err.Error())
			send(token, chatID, "I could not switch to that model. Try again from Model.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "✅ Using model "+model, nil)
		return
	}
	if strings.HasPrefix(data, "select_provider:") {
		provider := strings.TrimPrefix(data, "select_provider:")
		if err := defaultState.setProvider(provider); err != nil {
			logger.Error("Provider save failed: " + err.Error())
			send(token, chatID, "I could not save that provider. Try again from Provider.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "✅ Using "+provider+" now.", menus.InlineForChat("provider", 0, chatID, currentSessionID(chatID)))
		return
	}
	if data == "provider:remove_menu" {
		editCallback(token, chatID, q.Message.MessageID, "🗑 Remove provider", menus.RemoveProviderMenu(defaultState.provider()))
		return
	}
	if strings.HasPrefix(data, "provider:remove:") {
		providerID := strings.TrimPrefix(data, "provider:remove:")
		// Confirmation before deleting: removal switches the active provider to
		// default, which changes where the next task goes.
		editHTML(token, chatID, q.Message.MessageID,
			"Remove <b>"+html.EscapeString(providerID)+"</b>?\n\nIf you are using it now, you will need to pick another provider after.",
			map[string]any{"inline_keyboard": [][]map[string]string{{
				{"text": "Remove", "callback_data": "provider:remove_confirm:" + providerID},
				{"text": "✕ Cancel", "callback_data": "menu:provider"},
			}}})
		return
	}
	if strings.HasPrefix(data, "provider:remove_confirm:") {
		providerID := strings.TrimPrefix(data, "provider:remove_confirm:")
		wasActive := defaultState.provider() == providerID
		fromState, fromConfig, stateErr, configErr := removeProviderEverywhere(providerID)
		switch {
		case stateErr != nil && configErr != nil:
			logger.Warn("remove provider: " + stateErr.Error())
			editCallback(token, chatID, q.Message.MessageID, "I could not remove that provider. Try again from Provider.", nil)
			return
		case stateErr != nil:
			logger.Warn("provider removed from config only, runtime store said: " + stateErr.Error())
		case configErr != nil:
			logger.Warn("provider removed from runtime only, config said: " + configErr.Error())
		}
		logger.Info("provider removed: id=" + providerID + " was_active=" + strconv.FormatBool(wasActive) +
			" from_runtime=" + strconv.FormatBool(fromState) + " from_config=" + strconv.FormatBool(fromConfig))
		note := ""
		if wasActive {
			note = "\n\nYou were using it, so pick another provider now."
		}
		if !fromState && !fromConfig {
			note += "\n\nIt was not saved anywhere, so nothing changed."
		}
		// Return to the provider menu rather than stranding the user on a dead
		// keyboard: the point of removing a provider is usually to pick another.
		editHTML(token, chatID, q.Message.MessageID,
			"🗑 Removed <b>"+html.EscapeString(providerID)+"</b>."+note,
			menus.Inline("provider", 0))
		return
	}
	// The Gemini verification check is not a provider route: it names no
	// provider and must not fall through routeProviderCallback, so it is
	// handled here before the family below.
	if data == "gemini:verified" {
		checkGeminiAccount(token, chatID)
		return
	}
	if data == "provider:codex" {
		// Same entry point as the onboarding button, so a configured user reaches
		// Codex from the Provider / Model menu.
		selectCodexProvider(token, chatID)
		return
	}
	// The whole provider family, routed in one place. See provider_route.go: the
	// model list used to have no route at all, so the button silently did nothing.
	// Checked before the cancel handlers and the bare ids below, which it absorbs.
	if providerID, kind, value := routeProviderCallback(data); kind != providerRouteNone {
		switch kind {
		case providerRouteActivate:
			// Same entry point as the onboarding button, so a configured user
			// reaches the provider from the Provider menu.
			switch providerID {
			case "hermes":
				selectHermesProvider(token, chatID)
			case "xai":
				selectXaiProvider(token, chatID)
			case "minimax":
				selectMinimaxProvider(token, chatID)
			case "cline":
				selectClineProvider(token, chatID)
			case "opencode":
				selectOpenCodeProvider(token, chatID)
			case "deepseek":
				selectDeepSeekProvider(token, chatID)
			case "claude":
				selectClaudeProvider(token, chatID)
			case "gemini":
				selectGeminiProvider(token, chatID)
			case "workbuddy":
				selectBuddyProvider(token, chatID, buddyauth.WorkBuddyProduct())
			}
		case providerRouteModels:
			tier, pageStr, _ := strings.Cut(value, ":")
			page, _ := strconv.Atoi(pageStr)
			label := menus.SubscriptionLabel(providerID)
			if tier == "all" && page == 0 {
				// Opening the list fetches it live, so a provider signed
				// in after boot shows its models instead of an empty
				// menu. Paging and tier taps reuse the list just read.
				refreshSubscriptionModelList(providerID)
			}
			editHTML(token, chatID, q.Message.MessageID,
				"Pick a "+html.EscapeString(label)+" model",
				menus.SubscriptionModelMenuTier(providerID, tier, page))
		case providerRoutePickModel:
			selectSubscriptionModel(token, chatID, providerID, value)
		case providerRouteManualModel:
			startSubscriptionManualModel(token, chatID, providerID)
		case providerRouteRelogin:
			// An explicit re-authentication, distinct from switching to a provider
			// that is already signed in. Reached because the two used to share a
			// callback and the shared one always took the activate branch.
			switch providerID {
			case "minimax":
				startMinimaxLogin(token, chatID)
			case "hermes":
				startHermesLogin(token, chatID)
			case "xai":
				startXaiLogin(token, chatID)
			case "cline":
				startClineLogin(token, chatID)
			case "deepseek":
				startDeepSeekLogin(token, chatID)
			case "gemini":
				startGeminiLogin(token, chatID)
			case "workbuddy":
				startBuddyLogin(token, chatID, buddyauth.WorkBuddyProduct())
			case "opencode":
				// Re-entering the key. There is no token to refresh, so this is
				// the same onboarding flow the first key went through.
				startOpenCodeOnboarding(token, chatID)
			}
		}
		return
	}
	if data == "provider:custom" {
		pendingProvider.Store(chatID, providerDraft{ID: "custom", Stage: "url"})
		send(token, chatID, "Send the provider address, starting with https://.")
		return
	}
	if data == "model_catalog_search" {
		pendingModelSearch.Store(chatID, true)
		send(token, chatID, "Send a few words to search the model list.")
		return
	}
	if data == "provider:model_manual" {
		if active := defaultState.provider(); subscriptionMarkerFor(active) != "" {
			startSubscriptionManualModel(token, chatID, active)
			return
		}
		cfg, err := config.Load()
		if err != nil {
			logger.Warn("load settings: " + err.Error())
			send(token, chatID, "I could not load my settings just now. Try again in a moment.")
			return
		}
		profile := activeProviderConfig(cfg, defaultState.provider())
		pendingProvider.Store(chatID, providerDraft{URL: profile.URL, ID: defaultState.provider(), Stage: "model"})
		send(token, chatID, "Send the model name you want to use.")
		return
	}
	if strings.HasPrefix(data, "model:") {
		index, err := strconv.Atoi(strings.TrimPrefix(data, "model:"))
		if err != nil {
			return
		}
		metadata, ok := menus.ModelChoice(index)
		if !ok {
			send(token, chatID, "That model list is out of date. Open Model again and pick from the fresh list.")
			return
		}
		cfg, err := config.Load()
		if err != nil {
			logger.Warn("load settings: " + err.Error())
			send(token, chatID, "I could not load my settings just now. Try again in a moment.")
			return
		}
		current := activeProviderConfig(cfg, defaultState.provider())
		// Carry the whole profile across a model switch (service tier
		// included; the field list this replaces dropped it), clearing
		// only what must not travel: the resolved plaintext key, which
		// is never persisted, and the old model's reasoning vocabulary.
		profile := current
		profile.Model = metadata.ID
		profile.APIKey = ""
		profile.ReasoningEfforts = nil
		profile.ReasoningDefault = ""
		profile.ReasoningMandatory = false
		if err := defaultState.setProviderProfile(defaultState.provider(), profile); err != nil {
			logger.Error("Model save failed: " + err.Error())
			send(token, chatID, "I could not save that model. Try again from Model.")
			return
		}
		if err := defaultState.setProvider(defaultState.provider()); err != nil {
			logger.Warn("Provider switch: " + err.Error())
			send(token, chatID, "Signed in to Provider, but I could not switch to it. Try Provider in the menu.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "✅ Using model "+metadata.ID, menus.InlineForChat("provider", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "select_agent:") {
		agent := strings.TrimPrefix(data, "select_agent:")
		if err := defaultState.setAgent(agent); err != nil {
			logger.Error("Failed to set agent: " + err.Error())
			send(token, chatID, "I could not change how I work just now. Try again.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "✅ Working style: "+agent, nil)
		return
	}
	if strings.HasPrefix(data, "select_reasoning:") {
		level := strings.TrimPrefix(data, "select_reasoning:")
		// "default" clears the runtime override so the provider decides.
		if level == "default" {
			level = ""
		}
		if err := defaultState.setReasoning(level); err != nil {
			logger.Error("Failed to set thinking: " + err.Error())
			send(token, chatID, "I could not change the thinking level just now. Try again.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "🧠 Thinking: "+thinkingLabel(level), nil)
		return
	}
	if strings.HasPrefix(data, "session_rename:") {
		id := strings.TrimPrefix(data, "session_rename:")
		pendingSessionAction.Store(chatID, sessionAction{ID: id, Action: "rename"})
		markup := map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "Cancel", "callback_data": "session_action_cancel"}}}}
		sendMenuMarkup(token, chatID, "Send the new title for this chat.", markup)
		return
	}
	if data == "session_action_cancel" {
		pendingSessionAction.Delete(chatID)
		editCallback(token, chatID, q.Message.MessageID, "Rename cancelled. The old title stays.", menus.InlineForChat("session", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "session_regenerate:") {
		id := strings.TrimPrefix(data, "session_regenerate:")
		title, err := generateSessionTitle(id, true)
		if err != nil {
			logger.Error("Title regeneration failed: " + err.Error())
			send(token, chatID, "I could not make a new title just now. Try again.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "🔁 Title: "+title, menus.InlineForChat("session", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "session_delete:") {
		id := strings.TrimPrefix(data, "session_delete:")
		store, err := configuredStore()
		if err != nil {
			logger.Warn("chats: " + err.Error())
			send(token, chatID, "I cannot see my chats right now.")
			return
		}
		sess, err := store.Load(id)
		if err != nil || sess.ID != id {
			send(token, chatID, "I could not find that chat.")
			return
		}
		markup := map[string]any{"inline_keyboard": [][]map[string]string{
			{{"text": "Delete " + sess.DisplayTitle(), "callback_data": "session_delete_confirm:" + id}},
			{{"text": "Cancel", "callback_data": "session_delete_cancel"}},
		}}
		editCallback(token, chatID, q.Message.MessageID, "Delete this chat and everything learned from it (memory, notes, goals, background work, schedules)? This cannot be undone.", markup)
		return
	}
	if data == "session_delete_cancel" {
		editCallback(token, chatID, q.Message.MessageID, "Delete cancelled. That chat is still here.", menus.InlineForChat("session", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "session_delete_confirm:") {
		id := strings.TrimPrefix(data, "session_delete_confirm:")
		if err := deleteSession(id); err != nil {
			logger.Error("Delete failed: " + err.Error())
			send(token, chatID, "I could not delete that chat just now. Try again.")
			return
		}
		if currentSessionID(chatID) == id {
			startNewSession(token, chatID)
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "🗑 Chat deleted.", menus.InlineForChat("session", 0, chatID, currentSessionID(chatID)))
		return
	}
	if strings.HasPrefix(data, "attach_session:") || strings.HasPrefix(data, "open_session:") {
		id := strings.TrimPrefix(data, "attach_session:")
		if strings.HasPrefix(data, "open_session:") {
			id = strings.TrimPrefix(data, "open_session:")
		}
		store, err := configuredStore()
		if err != nil {
			logger.Warn("chats: " + err.Error())
			send(token, chatID, "I cannot see my chats right now.")
			return
		}
		sess, err := store.Load(id)
		if err != nil || sess.ID != id || id == "inbox" {
			send(token, chatID, "I could not find that chat.")
			return
		}
		previous := currentSessionID(chatID)
		if err := defaultState.setSession(chatID, id); err != nil {
			logger.Error("Failed to save active session: " + err.Error())
			send(token, chatID, "I could not open that chat just now. Try again.")
			return
		}
		if previous != id {
			flushHarvestOnSessionClose(chatID, previous)
		}
		editCallback(token, chatID, q.Message.MessageID, fmt.Sprintf("✅ Opened %s (%d messages)", sess.DisplayTitle(), len(sess.Messages)), menus.InlineForChat("session", 0, chatID, id))
		return
	}
	if data == "new_session" {
		startNewSession(token, chatID)
		return
	}
	if strings.HasPrefix(data, "project:") {
		path := strings.TrimPrefix(data, "project:")
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			send(token, chatID, "Project directory not found: "+path)
			return
		}
		if err := defaultState.setProject(chatID, path); err != nil {
			logger.Error("Failed to set project: " + err.Error())
			send(token, chatID, "I could not switch to that project just now. Try again.")
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "📁 Working in "+defaultState.project(chatID), nil)
		return
	}
	if strings.HasPrefix(data, "browse:") {
		handleBrowseCallback(token, chatID, q.Message.MessageID, strings.TrimPrefix(data, "browse:"))
		return
	}
	if strings.HasPrefix(data, "show_messages:") {
		n, _ := strconv.Atoi(strings.TrimPrefix(data, "show_messages:"))
		store, err := configuredStore()
		if err != nil {
			logger.Warn("chats: " + err.Error())
			send(token, chatID, "I cannot see my chats right now.")
			return
		}
		sess, err := store.Load(goal.SessionKey(currentSessionID(chatID)))
		if err != nil {
			send(token, chatID, "No messages here yet.")
			return
		}
		start := len(sess.Messages) - n
		if start < 0 {
			start = 0
		}
		var lines []string
		for _, message := range sess.Messages[start:] {
			preview := message.Content
			if preview == "" {
				preview = message.ToolResult
			}
			preview = truncateRunesSuffix(preview, 120, "...")
			lines = append(lines, string(message.Role)+": "+preview)
		}
		send(token, chatID, strings.Join(lines, "\n"))
		return
	}
	if strings.HasPrefix(data, "tool:") {
		name := strings.TrimPrefix(data, "tool:")
		if registered, ok := tool.DefaultRegistry().Get(name); ok {
			send(token, chatID, fmt.Sprintf("🔧 `%s`\n%s\nSchema: `%s`", name, registered.Description(), mustJSON(registered.Schema())))
			return
		}
		send(token, chatID, "I do not have a tool called "+name+".")
		return
	}
	if strings.HasPrefix(data, "todo:") {
		handleTodoCallback(token, chatID, q.Message.MessageID, strings.TrimPrefix(data, "todo:"))
		return
	}
	if strings.HasPrefix(data, "permission:") {
		handlePermissionMenuCallback(token, chatID, strings.TrimPrefix(data, "permission:"))
		return
	}
	if strings.HasPrefix(data, "perm:") {
		// perm:<token>:<code>. The request id and tool name live behind the token;
		// they were inlined here and overran Telegram's 64 byte limit, which cost
		// the whole menu.
		parts := strings.Split(data, ":")
		if len(parts) != 3 {
			send(token, chatID, "That button is out of date, so I did nothing.")
			return
		}
		ref, code := parts[1], parts[2]
		var decision permission.Decision
		switch code {
		case "a":
			decision = permission.DecisionAllowOnce
		case "s":
			decision = permission.DecisionAllowAlways
		case "d":
			decision = permission.DecisionDeny
		default:
			send(token, chatID, "That button is out of date, so I did nothing.")
			return
		}
		pending, ok := peekCallbackToken(ref)
		if !ok || !pending.callbackBoundTo(chatID, q.From.ID) {
			// Not consumed on a binding mismatch: the legitimate tap in
			// the issuing chat must still be able to answer.
			send(token, chatID, "That request timed out, so nothing ran. If you still want it, ask again and I will check with you first.")
			return
		}
		store, err := configuredStore()
		if err != nil || !answerTelegramPermission(store, pending.SessionID, pending.RequestID, decision, pending.ChatID, q.From.ID) {
			dropCallbackToken(ref)
			send(token, chatID, permissionDecisionText("expired or already answered"))
			return
		}
		dropCallbackToken(ref)
		if decision == permission.DecisionAllowAlways && recordGrantAllowed(pending.Scope, pending.Tool) {
			// Scoped to the requesting actor and chat. Member bash is
			// excluded in authorizeToolFor, which never records it; this
			// path mirrors the same scope for the prompt's own grant.
			permission.Default.AllowAlwaysScoped(pending.Scope, pending.Tool)
			_ = defaultState.setAlwaysAllowScoped(pending.Scope, pending.Tool, true)
		}
		editCallback(token, chatID, q.Message.MessageID, permissionDecisionText(string(decision)), nil)
		return
	}
	if strings.HasPrefix(data, "qtype:") {
		// qtype:<token>, same scheme as qans. The token has to be resolved here
		// rather than passed through: what expectAnswer needs is the real request
		// id, and handing it the token would leave the typed reply matching nothing.
		ref := strings.TrimPrefix(data, "qtype:")
		pending, ok := peekCallbackToken(ref)
		if !ok || !pending.callbackBoundTo(chatID, q.From.ID) {
			send(token, chatID, "That question timed out. If it still matters, say so and I will pick it back up.")
			return
		}
		dropCallbackToken(ref)
		// A question with no options is already free-form, so the prompt is just a
		// reminder; one with options now allows an answer outside them.
		defaultState.expectAnswerForSession(pending.RequestID, chatID, q.From.ID, pending.SessionID)
		editHTML(token, chatID, q.Message.MessageID, questionTypingText(pending), nil)
		return
	}
	if strings.HasPrefix(data, "ft:") {
		// ft:<decisionID>:<index>. A follow-through decision button,
		// delivered to the owner's private chat only. The handler checks
		// the tapper is the owner in that chat, answers durably, strips
		// the buttons, and wakes the session bounded to the chosen
		// option. A stale tap edits the message to that fact and runs
		// nothing.
		handleFollowThroughCallback(token, q)
		return
	}
	if strings.HasPrefix(data, "qans:") {
		// qans:<token>. The answer text is behind the token: it used to be inlined
		// and a single sentence overran the 64 byte limit, so questions with real
		// options could not be rendered at all.
		//
		// Peek first, take on success: consuming the token before the answer
		// lands turned one failed tap into a dead button - the retry tap then
		// found nothing and read as "expired" while the question was still
		// waiting. A tap that cannot be answered must leave its button intact.
		ref := strings.TrimPrefix(data, "qans:")
		pending, ok := peekCallbackToken(ref)
		if !ok || !pending.callbackBoundTo(chatID, q.From.ID) {
			send(token, chatID, "That question timed out. If it still matters, say so and I will pick it back up.")
			return
		}
		store, err := configuredStore()
		if err != nil || !answerTelegramQuestion(store, pending.SessionID, pending.RequestID, pending.Answer, pending.ChatID) {
			send(token, chatID, "That question was already answered.")
			return
		}
		takeCallbackToken(ref)
		// The answer landed by button, so a typed reply must not be expected:
		// the next plain message is a task again.
		defaultState.clearAnswer(pending.RequestID)
		editHTML(token, chatID, q.Message.MessageID, questionAnsweredText(pending), nil)
		return
	}
	if strings.HasPrefix(data, "run:stop") {
		// The Stop button has been removed; /stop is the way to cancel. Buttons
		// from before the removal are still sitting in chats, so the tap is answered
		// with the replacement rather than ignored.
		editHTML(token, chatID, q.Message.MessageID,
			"That button is gone. Send /stop if you want me to stop what I am doing.", nil)
		return
	}
	if data == "context:clear" {
		// The clear-context action and its store method have been removed. The
		// callback is still answered because keyboards already sitting in a chat
		// carry this button, and silently ignoring the tap would look like a hung
		// bot rather than a removed feature.
		send(token, chatID, "That button is gone. Use 🗜️ Tidy memory now instead; it keeps the thread of the chat.")
		return
	}
	if strings.HasPrefix(data, "context:") {
		handleStatus(token, chatID)
		return
	}
	if strings.HasPrefix(data, "compact:") || strings.HasPrefix(data, "compaction:") {
		handleCompaction(token, chatID, "/compaction now")
		return
	}
	if data == "snapshots:list" {
		handleSnapshotsCommand(token, chatID)
		return
	}
	if data == "revert:prompt" {
		send(token, chatID, "Send /revert and the file name to undo my latest change to it, like /revert main.go.")
		return
	}
	if strings.HasPrefix(data, "run_command:") {
		executeCallbackCommand(token, chatID, strings.TrimPrefix(data, "run_command:"))
		return
	}
	if data == "worktree:list" {
		output, err := exec.Command("git", "worktree", "list").CombinedOutput()
		if err != nil {
			logger.Error("Worktree lookup failed: " + err.Error())
			send(token, chatID, "I could not look up those Git work folders just now.")
			return
		}
		send(token, chatID, string(output))
		return
	}
	if strings.HasPrefix(data, "hermes:check:") {
		flowID := strings.TrimPrefix(data, "hermes:check:")
		flow, err := hermesAuthMgr.Check(flowID)
		if err != nil {
			logger.Warn("hermes sign-in check: " + err.Error())
			editCallback(token, chatID, q.Message.MessageID, "That Hermes sign-in is no longer waiting. Start again from Provider.", nil)
			return
		}
		status, _, _ := flow.StatusSnapshot()
		if status == "succeeded" {
			// The watcher decides this normally, and it refuses an activation
			// whose switch was superseded. Pressing Check reached the activation
			// without passing through that guard, so a user who signed in, switched
			// to another provider while waiting, and then tapped Check was switched
			// back by a button labelled with a flow id.
			//
			// An unowned flow is reported and not switched. The owner is cleared
			// once the watcher has delivered, so a Check after that finds nothing
			// and correctly does nothing: the decision was already made, in the
			// one place that makes it.
			if owner, owned := hermesFlowOwnerOf(flowID); owned &&
				flowActivationStillWanted("Hermes", owner.activate, owner.activeAtStart) {
				activateHermesProvider(token, chatID, flowID)
				return
			}
			editCallback(token, chatID, q.Message.MessageID,
				"✅ Signed in to Hermes. It is ready to use.",
				hermesStatusKeyboard(false))
			return
		}
		editCallback(token, chatID, q.Message.MessageID, flow.ResultMessage(), nil)
		return
	}
	if strings.HasPrefix(data, "hermes:cancel:") {
		flowID := strings.TrimPrefix(data, "hermes:cancel:")
		if err := hermesAuthMgr.Cancel(flowID); err != nil {
			logger.Warn("hermes sign-in cancel: " + err.Error())
			editCallback(token, chatID, q.Message.MessageID, "That Hermes sign-in was already finished or gone, so there was nothing to cancel.", nil)
			return
		}
		editCallback(token, chatID, q.Message.MessageID, "Hermes sign-in cancelled. Nothing was saved.", nil)
		return
	}
	if data == "codex:login" {
		// Start a login from a button. Records the owner so the watcher reports
		// the outcome to this chat whether or not anyone presses Check.
		handleCodexLogin(token, chatID)
		return
	}
	if data == "codex:activate" {
		activateCodexProvider(token, chatID)
		return
	}
	if data == "codex:status" {
		handleCodexStatus(token, chatID)
		return
	}
	if strings.HasPrefix(data, "codex:check:") {
		flowID := strings.TrimPrefix(data, "codex:check:")
		flow, err := authMgr.Check(flowID)
		if err != nil {
			// A finished flow is not in the registry, which is expected rather than
			// a failure. By now the completion callback has reported the outcome, so
			// say what actually holds and offer the button that moves things on.
			if codexauth.Authenticated() {
				editCallback(token, chatID, q.Message.MessageID,
					"✅ You are already signed in.",
					codexStatusKeyboard(true, defaultState.provider() == llm.CodexSubscription))
				return
			}
			editCallback(token, chatID, q.Message.MessageID,
				"That sign-in timed out. Start a new one below.",
				map[string]any{"inline_keyboard": [][]map[string]string{
					{{"text": "Start sign-in again", "callback_data": "codex:login"}},
				}})
			return
		}
		state := flow
		// Completion is reported by the manager's callback, so there is nothing to
		// activate here. A tap while the login is still in flight just refreshes
		// the message.
		// Keep the flow's own keyboard, which now offers a retry or a switch
		// rather than being emptied. An emptied keyboard is a dead message.
		markup, kbErr := flow.InlineKeyboardJSON()
		var kb map[string]any
		if kbErr != nil || json.Unmarshal(markup, &kb) != nil {
			kb = codexStatusKeyboard(codexauth.Authenticated(), defaultState.provider() == llm.CodexSubscription)
		}
		editCallback(token, chatID, q.Message.MessageID, state.ResultMessage(), kb)
		return
	}
	if strings.HasPrefix(data, "codex:cancel:") {
		flowID := strings.TrimPrefix(data, "codex:cancel:")
		authMgr.Cancel(flowID)
		clearCodexFlow(flowID)
		// Leave a way back. Cancelling used to remove every button.
		sendHTML(token, chatID, "Sign-in cancelled. Nothing was saved.",
			map[string]any{"inline_keyboard": [][]map[string]string{
				{{"text": "Start sign-in again", "callback_data": "codex:login"}},
			}})
		return
	}
}

// menuReportText is the body for menus that show data rather than only buttons.
//
// Deliberately a lookup rather than a general mechanism: most menus are action
// lists and their name is a fine label, so the ones that report are named here.
func menuReportText(name string, chatID int64) (string, bool) {
	switch name {
	case "status", "context":
		text, err := statusReport(chatID)
		if err != nil {
			logger.Warn("status: " + err.Error())
			return "I cannot show status right now.", true
		}
		return text, true
	}
	return "", false
}

// removeProviderEverywhere deletes a provider profile from every store the menus
// read, and reports which ones held it.
//
// Both, because the menus merge config.json with bridge-state.json. Clearing only
// the runtime store left a config.json copy, so the provider was still listed the
// instant it was removed. That is the whole defect, so it lives in one function
// rather than being spread across a callback and a helper.
func removeProviderEverywhere(id string) (fromState, fromConfig bool, stateErr, configErr error) {
	fromState, stateErr = defaultState.removeProviderProfile(id)
	fromConfig, configErr = removeProviderFromConfig(id)
	return fromState, fromConfig, stateErr, configErr
}

// removeProviderFromConfig deletes a provider profile from config.json, reporting
// whether one was there. A missing profile is not an error: the caller removes from
// both stores and either succeeding is enough.
func removeProviderFromConfig(id string) (bool, error) {
	cfg, err := config.Load()
	if err != nil {
		return false, err
	}
	if _, ok := cfg.ProviderProfiles[id]; !ok {
		return false, nil
	}
	if err := cfg.RemoveProviderProfile(id); err != nil {
		return false, err
	}
	return true, nil
}

func handleBrowseCallback(token string, chatID int64, messageID int, path string) {
	root := defaultState.project(chatID)
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		send(token, chatID, "That path does not work here.")
		return
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		send(token, chatID, "That is outside the project you picked, so I will not open it.")
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		send(token, chatID, "I could not find "+rel+".")
		return
	}
	if info.IsDir() {
		editCallback(token, chatID, messageID, "📁 "+rel, menus.InlinePath(abs))
		return
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		logger.Error("Read failed: " + err.Error())
		send(token, chatID, "I could not read that just now.")
		return
	}
	content := truncateRunesSuffix(string(data), 3500, "...[truncated]")
	send(token, chatID, "```\n"+content+"\n```")
}

func handleTodoCallback(token string, chatID int64, messageID int, value string) {
	parts := strings.SplitN(value, ":", 2)
	if len(parts) != 2 {
		return
	}
	index, err := strconv.Atoi(parts[0])
	if err != nil {
		return
	}
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("load settings: " + err.Error())
		send(token, chatID, "I could not load my settings just now. Try again in a moment.")
		return
	}
	store, err := todo.New(cfg.SessionFile)
	if err != nil {
		logger.Warn("to-do list: " + err.Error())
		send(token, chatID, "I could not open the to-do list just now.")
		return
	}
	items, err := store.Load(goal.SessionKey(currentSessionID(chatID)))
	if err != nil || index < 0 || index >= len(items) {
		send(token, chatID, "That to-do item is gone.")
		return
	}
	if items[index].Status == "completed" {
		items[index].Status = goal.TodoPending
	} else {
		items[index].Status = goal.TodoCompleted
	}
	if err := store.Save(goal.SessionKey(currentSessionID(chatID)), items); err != nil {
		logger.Warn("to-do update: " + err.Error())
		send(token, chatID, "I could not update that to-do item. Try again.")
		return
	}
	editCallback(token, chatID, messageID, "✅ To-do list updated.", menus.InlineForChat("todos", 0, chatID, currentSessionID(chatID)))
}

func handlePermissionMenuCallback(token string, chatID int64, action string) {
	switch action {
	case "policy":
		send(token, chatID, "🔒 I ask before writing, deleting, moving or copying files, and before risky commands. Reading and searching never need asking.")
	case "allow_read":
		for _, name := range []string{"read", "glob", "grep"} {
			scope := alwaysAllowScope(ownerID(), chatID)
			permission.Default.AllowAlwaysScoped(scope, name)
			_ = defaultState.setAlwaysAllowScoped(scope, name, true)
		}
		send(token, chatID, "✅ Reading and searching will not ask from now on.")
	case "reset":
		for _, name := range []string{"read", "glob", "grep", "write", "bash"} {
			scope := alwaysAllowScope(ownerID(), chatID)
			permission.Default.ClearAlwaysScoped(scope, name)
			_ = defaultState.setAlwaysAllowScoped(scope, name, false)
		}
		send(token, chatID, "Approvals are back to the defaults.")
	default:
		send(token, chatID, "I do not know that approvals button. Open the menu again.")
	}
}

func executeCallbackCommand(token string, chatID int64, command string) {
	command = strings.TrimSpace(command)
	switch command {
	case "/status":
		handleStatus(token, chatID)
	case "/sessions":
		handleSessions(token, chatID)
	case "/todos":
		handleTodosCommand(token, chatID)
	case "/model":
		handleModelCommand(token, chatID, command)
	case "/agent":
		handleAgentCommand(token, chatID, command)
	case "/snapshots":
		handleSnapshotsCommand(token, chatID)
	case "/revert":
		handleRevertCommand(token, chatID, command)
	case "/help":
		handleFullHelp(token, chatID)
	case "/new":
		startNewSession(token, chatID)
	case "/codex-login", "/codex_login":
		handleCodexLogin(token, chatID)
	case "/codex-status", "/codex_status":
		handleCodexStatus(token, chatID)
	case "/hub", "/menu":
		sendHub(token, chatID)
	default:
		send(token, chatID, "I do not know that button. Try /hub for the menu.")
	}
}

func mustJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// thinkingLabel names a reasoning level for display, distinguishing the provider
// default from an explicit choice.
func thinkingLabel(level string) string {
	if strings.TrimSpace(level) == "" {
		return "default"
	}
	return level
}
