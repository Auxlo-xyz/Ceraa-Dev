package telegram

import (
	"fmt"
	"strings"

	"ceraa/harness/scheduler"
	"ceraa/internal/config"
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
		return "Setup is part finished. Send /setup to resume, or /setup skip to stop being asked."
	}
	return "Send /setup to pick a workflow by your biggest problem first. It previews everything before creating anything."
}

func setupOverview(view onboarding.View) string {
	var b strings.Builder
	b.WriteString("Setup: start from the problem, not the settings.\n")
	if view.State.Status == onboarding.StatusInProgress && view.State.TemplateID != "" {
		fmt.Fprintf(&b, "In progress: %s (step %s). Resume below or pick another template.\n", view.State.TemplateID, view.State.Step)
	}
	if !view.Signals.ProviderConfigured {
		b.WriteString("No provider is configured yet. Templates can be previewed and applied now; jobs report missing setup instead of running until a provider and data sources exist.\n")
	}
	b.WriteString("\nWhat is the biggest problem?\n")
	for _, t := range view.Templates {
		fmt.Fprintf(&b, "\n%s\n%s\nPreview: /setup %s\n", t.Problem, t.Summary, t.ID)
	}
	b.WriteString("\n/setup skip stops these prompts. Nothing is created until you confirm a preview.")
	return b.String()
}

func setupPlanText(plan onboarding.Plan, applied bool) string {
	var b strings.Builder
	if applied {
		fmt.Fprintf(&b, "Applied: %s\n", plan.TemplateID)
	} else {
		fmt.Fprintf(&b, "Preview: %s (nothing created yet)\n", plan.TemplateID)
	}
	for _, item := range plan.Items {
		fmt.Fprintf(&b, "\n[%s] %s: %s\n%s", item.Action, item.Kind, item.Name, item.Detail)
	}
	b.WriteString("\n\nData sources to connect yourself:")
	for _, src := range plan.DataSources {
		b.WriteString("\n- " + src)
	}
	b.WriteString("\n\nApproval gates:")
	for _, gate := range plan.ApprovalGates {
		b.WriteString("\n- " + gate)
	}
	b.WriteString("\n\nNo external sends. Jobs draft for you and stop while context pack fields are placeholders.")
	if !applied {
		fmt.Fprintf(&b, "\n\nConfirm with: /setup apply %s", plan.TemplateID)
	} else {
		b.WriteString("\n\nNext: fill the TODO fields in the context pack, then connect a data source.")
	}
	return b.String()
}

// handleSetupCommand is owner-only by construction: it runs in the
// owner private chat path, and the service re-checks the owner id on
// every write.
func handleSetupCommand(token string, chatID int64, text string) {
	svc, err := onboardingService()
	if err != nil {
		send(token, chatID, "Setup unavailable: "+err.Error())
		return
	}
	parts := strings.Fields(text)
	if len(parts) == 1 {
		view, err := svc.View()
		if err != nil {
			send(token, chatID, "Setup unavailable: "+err.Error())
			return
		}
		send(token, chatID, setupOverview(view))
		return
	}
	switch parts[1] {
	case "skip":
		if _, err := svc.Skip(ownerID()); err != nil {
			send(token, chatID, "Setup skip failed: "+err.Error())
			return
		}
		send(token, chatID, "Setup skipped. Send /setup any time to reopen it.")
	case "apply":
		if len(parts) < 3 {
			send(token, chatID, "Usage: /setup apply <template>. Preview first with /setup <template>.")
			return
		}
		plan, err := svc.Apply(ownerID(), parts[2], true)
		if err != nil {
			send(token, chatID, "Setup apply failed: "+err.Error())
			return
		}
		send(token, chatID, setupPlanText(plan, true))
	default:
		// /setup <template> previews and records progress for resume.
		plan, err := svc.Preview(parts[1])
		if err != nil {
			send(token, chatID, "Unknown template. Send /setup for the list.")
			return
		}
		if tmpl, ok := onboarding.TemplateByID(parts[1]); ok {
			_, _ = svc.SaveProgress(ownerID(), "", tmpl.Problem, tmpl.ID, "preview")
		}
		send(token, chatID, setupPlanText(plan, false))
	}
}
