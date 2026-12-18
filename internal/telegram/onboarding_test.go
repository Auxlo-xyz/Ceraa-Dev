package telegram

import (
	"strings"
	"testing"

	"ceraa/internal/onboarding"
)

func TestSetupTextIsPlainAndComplete(t *testing.T) {
	view := onboarding.View{
		State:     onboarding.State{Status: onboarding.StatusNotStarted},
		Templates: onboarding.Templates(),
	}
	overview := setupOverview(view)
	for _, tmpl := range view.Templates {
		if !strings.Contains(overview, "/setup "+tmpl.ID) {
			t.Errorf("overview missing preview command for %s", tmpl.ID)
		}
	}
	if !strings.Contains(overview, "No provider is configured yet") {
		t.Error("overview should state provider state plainly")
	}

	plan := onboarding.Plan{
		TemplateID:    "dev-ops",
		Items:         []onboarding.PlanItem{{Kind: "schedule", Name: "Dev ops digest", Detail: "Cron 0 8 * * 1-5", Action: "create"}},
		ApprovalGates: []string{"Deploys need owner approval"},
		DataSources:   []string{"Local git repositories"},
	}
	preview := setupPlanText(plan, false)
	if !strings.Contains(preview, "nothing created yet") || !strings.Contains(preview, "/setup apply dev-ops") {
		t.Errorf("preview text missing confirm path:\n%s", preview)
	}
	applied := setupPlanText(plan, true)
	if !strings.Contains(applied, "fill the TODO fields") {
		t.Errorf("applied text missing next step:\n%s", applied)
	}
	for _, text := range []string{overview, preview, applied} {
		if strings.Contains(text, "—") {
			t.Error("setup text contains an em dash")
		}
	}
}
