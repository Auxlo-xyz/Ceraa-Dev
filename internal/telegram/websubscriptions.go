package telegram

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/claudeauth"
	"ceraa/internal/clineauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/hermesauth"
	"ceraa/internal/logger"
	"ceraa/internal/miniapp"
	"ceraa/internal/minimaxauth"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/xaiauth"
)

// Subscription sign-in from the Mini App sheet. The flows are the same ones
// the hub drives: device logins tracked for the owner chat so the existing
// watchers activate on approval, paste-back logins held in the same flow
// registries. The sheet only gets state, code, and link; credentials never
// leave the encrypted store.

var subscriptionLabels = map[string]string{
	"codex": "Codex", "hermes": "Hermes", "xai": "xAI", "minimax": "MiniMax",
	"cline": "Cline", "opencode": "OpenCode Zen", "deepseek": "DeepSeek", "claude": "Claude",
}

func subscriptionSignedIn(id string) bool {
	switch id {
	case "codex":
		return codexauth.Authenticated()
	case "hermes":
		return hermesauth.SignedIn()
	case "xai":
		return xaiauth.SignedIn()
	case "minimax":
		return minimaxauth.SignedIn(minimaxauth.RegionGlobal)
	case "cline":
		return clineauth.SignedIn()
	case "opencode":
		return opencodeauth.SignedIn()
	case "deepseek":
		return deepseekauth.SignedIn()
	case "claude":
		return claudeauth.SignedIn()
	}
	return false
}

func subscriptionFlowState(id string) miniapp.SubscriptionFlow {
	flow := miniapp.SubscriptionFlow{
		ID: id, Label: subscriptionLabels[id],
		SignedIn: subscriptionSignedIn(id),
		Active:   defaultState.provider() == id,
		Status:   "idle",
	}
	if flow.SignedIn {
		flow.Status = "signed_in"
	}
	owner := ownerID()
	switch id {
	case "codex":
		if f := codexFlowForChat(owner); f != nil {
			snap := f.Snapshot()
			flow.Status, flow.UserCode, flow.VerificationURL = string(snap.Status), snap.UserCode, snap.AuthURL
		}
	case "hermes":
		if f := hermesFlowForChat(owner); f != nil {
			status, message, code := f.StatusSnapshot()
			flow.Status, flow.Message, flow.UserCode, flow.VerificationURL = string(status), message, code, f.VerificationURL
		}
	case "xai", "minimax", "cline":
		for _, snap := range deviceFlowSnapshots(id) {
			flow.Status, flow.UserCode, flow.VerificationURL, flow.Message = snap.Status, snap.UserCode, snap.VerificationURL, snap.Message
		}
	case "deepseek":
		if ownerFlow, ok := deepseekFlowOwnerOf(owner); ok && ownerFlow.flow != nil && !flow.SignedIn {
			flow.Status, flow.VerificationURL, flow.NeedsPaste = "waiting", ownerFlow.flow.AuthorizeURL, true
		}
	case "claude":
		if ownerFlow, ok := claudeFlowOwnerOf(owner); ok && ownerFlow.flow != nil && !flow.SignedIn {
			flow.Status, flow.VerificationURL, flow.NeedsPaste = "waiting", ownerFlow.flow.AuthorizeURL, true
		}
	case "opencode":
		if !flow.SignedIn {
			flow.NeedsPaste = true
			flow.Message = "Paste an OpenCode Zen API key, or use the free tier from Set active."
		}
	}
	flow.Model = configuredSubscriptionModel(id)
	flow.NeedsModel = (flow.SignedIn || id == "opencode") && flow.Model == ""
	// The sheet shows flow.Message as it is, so it gets the same one
	// plain sentence the chat gets. The provider message is raw and
	// goes to the log only.
	switch flow.Status {
	case "failed":
		if flow.Message != "" {
			logger.Warn(flow.Label + " sign-in failed: " + flow.Message)
		}
		flow.Message = signInFailureText(flow.Label, flow.Message)
	case "waiting", "checking", "pending":
		flow.Message = "Waiting for approval in the browser."
	case "canceled", "cancelled":
		flow.Message = "Sign-in cancelled. Nothing was saved."
	case "succeeded":
		flow.Message = "Signed in. It is ready to use."
	}
	return flow
}

// enrichSubscriptionFlow fetches the live model list for the sheet
// picker and refreshes the model fields against it. Opening the sheet,
// asking for models, and activating all go through here, so a provider
// signed in after boot shows its models without waiting for the timer.
func enrichSubscriptionFlow(id string) miniapp.SubscriptionFlow {
	flow := subscriptionFlowState(id)
	if flow.SignedIn || id == "opencode" {
		flow.Models = refreshSubscriptionModelList(id)
		flow.Model = configuredSubscriptionModel(id)
		flow.NeedsModel = flow.Model == ""
	}
	return flow
}

type oauthFlowSnapshot struct {
	Status, UserCode, VerificationURL, Message string
}

func deviceFlowSnapshots(id string) []oauthFlowSnapshot {
	var out []oauthFlowSnapshot
	collect := func(status, code, url, message string) {
		out = append(out, oauthFlowSnapshot{status, code, url, message})
	}
	switch id {
	case "xai":
		for _, f := range xaiLogin().Manager().ListFlows() {
			s := f.Snapshot()
			collect(string(s.Status), s.UserCode, s.VerificationURL, s.Message)
		}
	case "minimax":
		for _, f := range minimaxLogin.Manager().ListFlows() {
			s := f.Snapshot()
			collect(string(s.Status), s.UserCode, s.VerificationURL, s.Message)
		}
	case "cline":
		for _, f := range clineLogin.Manager().ListFlows() {
			s := f.Snapshot()
			collect(string(s.Status), s.UserCode, s.VerificationURL, s.Message)
		}
	}
	return out
}

func webSubscriptionAction(token string) func(id, action, value string) (miniapp.SubscriptionFlow, error) {
	return func(id, action, value string) (miniapp.SubscriptionFlow, error) {
		if _, ok := subscriptionLabels[id]; !ok {
			return miniapp.SubscriptionFlow{}, fmt.Errorf("I do not know that sign-in. Refresh and try again.")
		}
		owner := ownerID()
		if owner <= 0 {
			return miniapp.SubscriptionFlow{}, fmt.Errorf("no owner has claimed this bot yet, so sign-ins are off. Send /start in chat first.")
		}
		switch action {
		case "status":
			return enrichSubscriptionFlow(id), nil
		case "models":
			if id != "opencode" && !subscriptionSignedIn(id) {
				return miniapp.SubscriptionFlow{}, fmt.Errorf("%s is not signed in yet. Sign in first, then pick a model.", subscriptionLabels[id])
			}
			return enrichSubscriptionFlow(id), nil
		case "model":
			if id != "opencode" && !subscriptionSignedIn(id) {
				return miniapp.SubscriptionFlow{}, fmt.Errorf("%s is not signed in yet. Sign in first, then pick a model.", subscriptionLabels[id])
			}
			if strings.TrimSpace(value) == "" {
				return miniapp.SubscriptionFlow{}, fmt.Errorf("pick a model for %s first", subscriptionLabels[id])
			}
			// Refresh first so the pick is validated against the live
			// list, then save and switch in the same tap.
			refreshSubscriptionModelList(id)
			if err := applySubscriptionModel(token, owner, id, strings.TrimSpace(value)); err != nil {
				return miniapp.SubscriptionFlow{}, err
			}
			flow := enrichSubscriptionFlow(id)
			if !flow.Active || flow.Model != strings.TrimSpace(value) {
				return miniapp.SubscriptionFlow{}, fmt.Errorf("I could not switch to %s. Try again in a moment.", subscriptionLabels[id])
			}
			return flow, nil
		case "signin":
			if err := startSubscriptionSignIn(id, owner); err != nil {
				return miniapp.SubscriptionFlow{}, err
			}
			return subscriptionFlowState(id), nil
		case "paste":
			if strings.TrimSpace(value) == "" {
				return miniapp.SubscriptionFlow{}, fmt.Errorf("paste the code or key first, then try again")
			}
			if err := pasteSubscriptionCode(token, id, owner, strings.TrimSpace(value)); err != nil {
				return miniapp.SubscriptionFlow{}, err
			}
			return enrichSubscriptionFlow(id), nil
		case "activate":
			if id != "opencode" && !subscriptionSignedIn(id) {
				return miniapp.SubscriptionFlow{}, fmt.Errorf("%s is not signed in yet. Sign in first, then switch to it.", subscriptionLabels[id])
			}
			// No configured model: hand the sheet its picker instead
			// of activating into a dead end. Picking a model there
			// saves and switches in one tap.
			if flow := enrichSubscriptionFlow(id); flow.NeedsModel {
				return flow, nil
			}
			activateSubscription(token, id, owner)
			return enrichSubscriptionFlow(id), nil
		case "signout":
			if err := signOutSubscription(id); err != nil {
				return miniapp.SubscriptionFlow{}, err
			}
			if defaultState.provider() == id {
				_ = defaultState.setProvider("")
			}
			return subscriptionFlowState(id), nil
		case "cancel":
			cancelSubscriptionSignIn(id, owner)
			return subscriptionFlowState(id), nil
		}
		return miniapp.SubscriptionFlow{}, fmt.Errorf("I do not know that step. Refresh and try again.")
	}
}

func startSubscriptionSignIn(id string, owner int64) error {
	activeAtStart := defaultState.provider()
	ctx := context.Background()
	switch id {
	case "codex":
		flow, err := authMgr.Start()
		if err != nil {
			return err
		}
		trackCodexFlow(flow.Snapshot().FlowID, owner, true, activeAtStart)
	case "hermes":
		flow, err := hermesAuthMgr.Start(ctx, "nous")
		if err != nil {
			return err
		}
		trackHermesFlow(flow.ID, owner, true, activeAtStart)
	case "xai":
		flow, err := xaiLogin().Start(ctx)
		if err != nil {
			return err
		}
		trackXaiFlow(flow.Snapshot().ID, owner, true, activeAtStart)
	case "minimax":
		flow, err := minimaxLogin.Start(ctx)
		if err != nil {
			return err
		}
		trackMinimaxFlow(flow.Snapshot().ID, owner, true, activeAtStart)
	case "cline":
		flow, err := clineLogin.Start(ctx)
		if err != nil {
			return err
		}
		trackClineFlow(flow.Snapshot().ID, owner, true, activeAtStart)
	case "deepseek":
		flow, _, err := deepseekLogin.start()
		if err != nil {
			return err
		}
		deepseekLogin.track(owner, activeAtStart, flow)
	case "claude":
		flow, _, err := claudeLogin.start()
		if err != nil {
			return err
		}
		claudeLogin.track(owner, activeAtStart, flow)
	case "opencode":
		// Key paste is the sign-in; the sheet shows the field.
	}
	return nil
}

func pasteSubscriptionCode(token, id string, owner int64, value string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	switch id {
	case "deepseek":
		ownerFlow, ok := deepseekFlowOwnerOf(owner)
		if !ok || ownerFlow.flow == nil {
			return fmt.Errorf("no DeepSeek sign-in is waiting; tap Sign in first")
		}
		if err := deepseekExchange(ctx, ownerFlow.flow, deepseekauth.ExtractCode(value)); err != nil {
			return err
		}
		clearDeepSeekFlow(owner)
		if !subscriptionNeedsModel("deepseek") {
			activateDeepSeekProvider(token, owner)
		}
	case "claude":
		ownerFlow, ok := claudeFlowOwnerOf(owner)
		if !ok || ownerFlow.flow == nil {
			return fmt.Errorf("no Claude sign-in is waiting; tap Sign in first")
		}
		if err := claudeExchange(ctx, ownerFlow.flow, value); err != nil {
			return err
		}
		clearClaudeFlow(owner)
		if !subscriptionNeedsModel("claude") {
			activateClaudeProvider(token, owner)
		}
	case "opencode":
		if err := verifyOpenCodeKey(ctx, llm.OpenCodeBaseURL, value, opencodeauth.RequestHeaders("verify", "")); err != nil {
			logger.Warn("opencode key check: " + err.Error())
			return fmt.Errorf("that key did not answer, so nothing was saved. Check it and try again.")
		}
		if err := opencodeauth.Save(opencodeauth.Credential{APIKey: value}); err != nil {
			return err
		}
		if !subscriptionNeedsModel("opencode") {
			activateOpenCodeProvider(token, owner, "")
		}
	default:
		return fmt.Errorf("%s signs in with a code in the browser, nothing to paste", subscriptionLabels[id])
	}
	return nil
}

func activateSubscription(token, id string, owner int64) {
	switch id {
	case "codex":
		activateCodexProvider(token, owner)
	case "hermes":
		activateHermesProvider(token, owner, "")
	case "xai":
		activateXaiProvider(token, owner, "")
	case "minimax":
		activateMinimaxProvider(token, owner, "")
	case "cline":
		activateClineProvider(token, owner, "")
	case "opencode":
		if opencodeauth.SignedIn() {
			activateOpenCodeProvider(token, owner, "")
		} else {
			activateOpenCodePublicProvider(token, owner, "")
		}
	case "deepseek":
		activateDeepSeekProvider(token, owner)
	case "claude":
		activateClaudeProvider(token, owner)
	}
}

func signOutSubscription(id string) error {
	switch id {
	case "codex":
		return codexauth.SignOut()
	case "hermes":
		return hermesauth.SignOut()
	case "xai":
		return xaiauth.SignOut()
	case "minimax":
		return minimaxauth.SignOut(minimaxauth.RegionGlobal)
	case "cline":
		return clineauth.SignOut()
	case "opencode":
		return opencodeauth.SignOut()
	case "deepseek":
		return deepseekauth.NewManager(deepseekauth.Endpoints{}).SignOut(context.Background())
	case "claude":
		return claudeauth.NewManager(claudeauth.Endpoints{}).SignOut()
	}
	return fmt.Errorf("I do not know that sign-in. Refresh and try again.")
}

func cancelSubscriptionSignIn(id string, owner int64) {
	switch id {
	case "codex":
		if f := codexFlowForChat(owner); f != nil {
			_ = authMgr.Cancel(f.Snapshot().FlowID)
		}
	case "hermes":
		if f := hermesFlowForChat(owner); f != nil {
			_ = hermesAuthMgr.Cancel(f.ID)
		}
	case "xai":
		for _, f := range xaiLogin().Manager().ListFlows() {
			_ = xaiLogin().Manager().Cancel(f.Snapshot().ID)
		}
	case "minimax":
		for _, f := range minimaxLogin.Manager().ListFlows() {
			_ = minimaxLogin.Manager().Cancel(f.Snapshot().ID)
		}
	case "cline":
		for _, f := range clineLogin.Manager().ListFlows() {
			_ = clineLogin.Manager().Cancel(f.Snapshot().ID)
		}
	case "deepseek":
		clearDeepSeekFlow(owner)
	case "claude":
		clearClaudeFlow(owner)
	}
}
