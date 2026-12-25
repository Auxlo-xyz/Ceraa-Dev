package telegram

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/buddyauth"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/modelrefresh"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/telegram/menus"
)

// The subscription model picker is the one place a signed-in provider with
// no configured model lands. Activation used to stop at a message telling
// the user to pick a model somewhere else, and the button under that
// message led back to the same stop. Now activation fetches the live list
// and shows the picker itself, and picking a model switches provider in
// the same tap.

// refreshSubscriptionModels reads one provider's live model list now.
// Indirected so tests can serve a list without a credential or network.
var refreshSubscriptionModels = func(ctx context.Context, subscription string) ([]string, string, error) {
	return modelrefresh.RefreshOne(ctx, subscription)
}

// refreshSubscriptionModelList fetches the live list for a provider and
// returns what the picker can offer. A fetch failure keeps any cached
// list, and an empty result means manual entry is the honest offer.
func refreshSubscriptionModelList(providerID string) []string {
	marker := subscriptionMarkerFor(providerID)
	if marker == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	models, _, err := refreshSubscriptionModels(ctx, marker)
	if err != nil {
		logger.Warn(providerID + " model list refresh: " + err.Error())
	}
	if len(models) > 0 {
		return models
	}
	return llm.SubscriptionModels(marker)
}

// subscriptionNotify is the provider's own outcome channel, so the
// picker arrives through the same seam its sign-in watcher reports on.
func subscriptionNotify(providerID string) func(token string, chatID int64, text string, kb map[string]any) {
	switch providerID {
	case "codex":
		return codexNotify
	case "hermes":
		return hermesNotify
	case "xai":
		return xaiNotify
	case "minimax":
		return minimaxNotify
	case "cline":
		return clineNotify
	case "deepseek":
		return deepseekNotify
	case "claude":
		return claudeNotify
	case "gemini":
		return geminiNotify
	case "workbuddy":
		return buddyNotify
	default:
		return func(token string, chatID int64, text string, kb map[string]any) {
			sendHTML(token, chatID, text, kb)
		}
	}
}

// presentSubscriptionModelPicker shows the provider's model picker in
// chat, fetching the live list first. Providers with no live list, and
// fetch failures with nothing cached, go straight to manual entry scoped
// to that provider instead of a dead-end message.
func presentSubscriptionModelPicker(token string, chatID int64, providerID string) {
	label := menus.SubscriptionLabel(providerID)
	if models := refreshSubscriptionModelList(providerID); len(models) > 0 {
		subscriptionNotify(providerID)(token, chatID, "Pick a "+label+" model",
			menus.SubscriptionModelMenuTier(providerID, "all", 0))
		return
	}
	startSubscriptionManualModel(token, chatID, providerID)
}

// startSubscriptionManualModel asks for a typed model for one provider.
// The draft carries the provider id, so the typed model can only ever
// land on that provider, never on whichever provider is active.
func startSubscriptionManualModel(token string, chatID int64, providerID string) {
	pendingProvider.Store(chatID, providerDraft{ID: providerID, Stage: "subscription_model"})
	subscriptionNotify(providerID)(token, chatID, "Type a "+menus.SubscriptionLabel(providerID)+" model name.", nil)
}

// subscriptionModelProblem reports whether an activation error is the
// missing or unlisted model case, which the picker resolves. Other
// failures keep their own wording.
func subscriptionModelProblem(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "pick a model") || strings.HasPrefix(msg, "that model is not")
}

// presentPickerOnModelProblem turns a model-shaped activation failure
// into the picker. It returns false for failures the picker cannot fix.
func presentPickerOnModelProblem(token string, chatID int64, providerID string, err error) bool {
	if !subscriptionModelProblem(err) {
		return false
	}
	logger.Warn(providerID + " activate: " + err.Error())
	presentSubscriptionModelPicker(token, chatID, providerID)
	return true
}

// validateSubscriptionModel checks a chosen model for a provider. When a
// live list exists the model must be on it, unless it is the model
// already configured for that provider. With no live list, a typed model
// is accepted as the user wrote it, but a picker tap is not: the picker
// only offers listed models, so an unlisted tap is a crafted callback.
func validateSubscriptionModel(providerID, model string, manual bool) (string, error) {
	marker := subscriptionMarkerFor(providerID)
	if marker == "" {
		return "", fmt.Errorf("I do not know that provider")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", fmt.Errorf("pick a model for %s first", menus.SubscriptionLabel(providerID))
	}
	if profile, ok := currentProfile(providerID); ok &&
		strings.EqualFold(strings.TrimSpace(profile.Model), model) {
		return model, nil
	}
	if live := llm.SubscriptionModels(marker); !llm.IsSubscriptionModel(marker, model) &&
		(len(live) > 0 || !manual) {
		return "", fmt.Errorf("that model is not on the %s list. Pick one from the list", menus.SubscriptionLabel(providerID))
	}
	return model, nil
}

// saveSubscriptionModelChoice writes the chosen model into the provider
// profile, keeping the rest of an existing profile. The activation path
// that follows rewrites the full profile, so this only has to make the
// choice the configured model activation reads.
func saveSubscriptionModelChoice(providerID, model string) error {
	profile, ok := currentProfile(providerID)
	if !ok {
		profile = profileForSubscription(providerID)
	}
	profile.Model = model
	profile.Subscription = subscriptionMarkerFor(providerID)
	if profile.MaxOutputTokens == 0 {
		profile.MaxOutputTokens = 8192
	}
	return defaultState.setProviderProfile(providerID, profile)
}

// profileForSubscription is the minimal profile a first model choice
// saves before activation completes it. It carries no model of its own.
func profileForSubscription(providerID string) config.ProviderProfile {
	return config.ProviderProfile{Subscription: subscriptionMarkerFor(providerID)}
}

// applySubscriptionModel saves a chosen model and switches to that
// provider in the same tap, reusing each provider's activation path so
// the full profile it writes stays the one source of truth. Picking a
// model for the already active provider just changes its model through
// the same path.
func applySubscriptionModel(token string, chatID int64, providerID, model string) error {
	return applySubscriptionModelChoice(token, chatID, providerID, model, true)
}

// applySubscriptionModelChoice is applySubscriptionModel with the entry
// route named, because a picker tap and a typed model validate
// differently when no live list has arrived.
func applySubscriptionModelChoice(token string, chatID int64, providerID, model string, manual bool) error {
	model, err := validateSubscriptionModel(providerID, model, manual)
	if err != nil {
		return err
	}
	if err := saveSubscriptionModelChoice(providerID, model); err != nil {
		logger.Warn("save model: " + err.Error())
		return fmt.Errorf("I could not save that model. Try again")
	}
	activateSubscriptionWithModel(token, chatID, providerID, model)
	return nil
}

// activateSubscriptionWithModel runs the provider's own activation,
// which reads the model just saved and writes its full profile.
func activateSubscriptionWithModel(token string, chatID int64, providerID, model string) {
	switch providerID {
	case "codex":
		activateCodexProvider(token, chatID)
	case "hermes":
		activateHermesProvider(token, chatID, "")
	case "xai":
		activateXaiProvider(token, chatID, "")
	case "minimax":
		activateMinimaxProvider(token, chatID, "")
	case "cline":
		activateClineProvider(token, chatID, "")
	case "opencode":
		if opencodeauth.SignedIn() {
			activateOpenCodeProvider(token, chatID, model)
		} else {
			activateOpenCodePublicProvider(token, chatID, model)
		}
	case "deepseek":
		activateDeepSeekProvider(token, chatID)
	case "claude":
		activateClaudeProvider(token, chatID)
	case "gemini":
		activateGeminiProvider(token, chatID)
	case "workbuddy":
		activateBuddyProvider(token, chatID, buddyauth.WorkBuddyProduct())
	}
}

// subscriptionNeedsModel reports whether a provider has no configured
// model to activate with, so activation must offer the picker instead.
func subscriptionNeedsModel(providerID string) bool {
	return configuredSubscriptionModel(providerID) == ""
}
