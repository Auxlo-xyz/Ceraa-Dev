package telegram

import (
	"fmt"
	"strings"

	"ceraa/harness/scheduler"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/onboarding"
	"ceraa/internal/paths"
)

// Problem-first setup wiring. The service reads live signals: provider
// state from config, sessions from the store, jobs from the scheduler
// file. Detection decides prompting; an established install is never
// nagged, and /setup reopens the flow on demand at any time.

func onboardingService() (*onboarding.Service, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return &onboarding.Service{
		Dir:           paths.DataDir(),
		SchedulerFile: cfg.SchedulerFile,
		SkillsDir:     config.SkillsDir(),
		OwnerID:       ownerID(),
		SignalsFn: func() onboarding.Signals {
			sig := onboarding.Signals{ProviderConfigured: providerConfigured(cfg)}
			if store, err := configuredStore(); err == nil {
				if ids, err := store.List(); err == nil && len(ids) > 0 {
					sig.HasSessions = true
				}
			}
			if jobs, err := scheduler.ListFile(cfg.SchedulerFile); err == nil && len(jobs) > 0 {
				sig.HasJobs = true
			}
			return sig
		},
	}, nil
}

// onboardingPromptHint is the one line /start adds when setup should
// prompt. Empty for established, skipped, or completed installs.
func onboardingPromptHint() string {
	svc, err := onboardingService()
	if err != nil {
		return ""
	}
	view, err := svc.View()
	if err != nil || !view.ShouldPrompt {
		return ""
	}
	if view.State.Status == onboarding.StatusInProgress {
		return "Setup is part done. Send /setup to carry on, or /setup skip to stop being asked."
	}
	return "Send /setup to start from your biggest problem. You will see exactly what it would set up before anything is created."
}

// setupProblemName names a setup by the problem it solves, not by its
// internal id. The id only appears in the command the user types.
func setupProblemName(id string) string {
	if t, ok := onboarding.TemplateByID(id); ok && t.Problem != "" {
		return t.Problem
	}
	return id
}

func setupActionWords(action string) string {
	switch action {
	case "create":
		return "Would create"
	case "exists":
		return "Already there"
	case "kept":
		return "Already there, keeping yours"
	}
	return "Would set up"
}

func setupKindWords(kind, name string) string {
	switch kind {
	case "context_pack":
		return "your business details"
	case "skill":
		return "notes for this work"
	case "schedule":
		return "a schedule: " + name
	}
	return name
}

func setupOverview(view onboarding.View) string {
	var b strings.Builder
	b.WriteString("Let us start from the problem, not the settings.\n")
	if view.State.Status == onboarding.StatusInProgress && view.State.TemplateID != "" {
		fmt.Fprintf(&b, "You were part way through: %s. Carry on below, or pick a different problem.\n", setupProblemName(view.State.TemplateID))
	}
	if !view.Signals.ProviderConfigured {
		b.WriteString("No provider picked yet. You can still look at these and set one up; the schedules will wait, and say what is missing, until you pick a provider and connect your sources.\n")
	}
	b.WriteString("\nWhat is the biggest problem?\n")
	for _, t := range view.Templates {
		fmt.Fprintf(&b, "\n%s\n%s\nSee what it would set up: /setup %s\n", t.Problem, t.Summary, t.ID)
	}
	b.WriteString("\n/setup skip stops me asking. Nothing is created until you say yes to what you see.")
	return b.String()
}

func setupPlanText(plan onboarding.Plan, applied bool) string {
	var b strings.Builder
	if applied {
		fmt.Fprintf(&b, "Set up: %s\n", setupProblemName(plan.TemplateID))
	} else {
		fmt.Fprintf(&b, "Here is what I would set up for: %s\nNothing exists yet.\n", setupProblemName(plan.TemplateID))
	}
	for _, item := range plan.Items {
		fmt.Fprintf(&b, "\n%s: %s\n%s", setupActionWords(item.Action), setupKindWords(item.Kind, item.Name), item.Detail)
	}
	b.WriteString("\n\nYou would need to connect:")
	for _, src := range plan.DataSources {
		b.WriteString("\n- " + src)
	}
	b.WriteString("\n\nI will ask you first:")
	for _, gate := range plan.ApprovalGates {
		b.WriteString("\n- " + gate)
	}
	b.WriteString("\n\nNothing gets sent anywhere. The schedules only draft for you, and they wait while your business details still have blanks to fill.")
	if !applied {
		fmt.Fprintf(&b, "\n\nSet this up with: /setup apply %s", plan.TemplateID)
	} else {
		b.WriteString("\n\nNext: fill in the blanks in your business details, then connect a source.")
	}
	return b.String()
}

// handleSetupCommand is owner-only by construction: it runs in the
// owner private chat path, and the service re-checks the owner id on
// every write.
func handleSetupCommand(token string, chatID int64, text string) {
	svc, err := onboardingService()
	if err != nil {
		logger.Warn("setup: " + err.Error())
		send(token, chatID, "I cannot open setup right now. Try /setup again in a moment.")
		return
	}
	parts := strings.Fields(text)
	if len(parts) == 1 {
		view, err := svc.View()
		if err != nil {
			logger.Warn("setup: " + err.Error())
			send(token, chatID, "I cannot open setup right now. Try /setup again in a moment.")
			return
		}
		send(token, chatID, setupOverview(view))
		return
	}
	switch parts[1] {
	case "skip":
		if _, err := svc.Skip(ownerID()); err != nil {
			logger.Warn("setup skip: " + err.Error())
			send(token, chatID, "I could not save that. Send /setup skip again.")
			return
		}
		send(token, chatID, "No problem, I will stop asking. Send /setup any time if you change your mind.")
	case "apply":
		if len(parts) < 3 {
			send(token, chatID, "First look at one with /setup, then set it up with the line it shows you.")
			return
		}
		plan, err := svc.Apply(ownerID(), parts[2], true)
		if err != nil {
			logger.Warn("setup apply: " + err.Error())
			send(token, chatID, "I could not set that up. Send /setup and try again.")
			return
		}
		send(token, chatID, setupPlanText(plan, true))
	default:
		// /setup <template> previews and records progress for resume.
		plan, err := svc.Preview(parts[1])
		if err != nil {
			send(token, chatID, "I do not know that one. Send /setup to see the list.")
			return
		}
		if tmpl, ok := onboarding.TemplateByID(parts[1]); ok {
			_, _ = svc.SaveProgress(ownerID(), "", tmpl.Problem, tmpl.ID, "preview")
		}
		send(token, chatID, setupPlanText(plan, false))
	}
}
