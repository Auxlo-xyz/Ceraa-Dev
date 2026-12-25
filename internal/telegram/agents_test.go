package telegram

import (
	"strings"
	"testing"

	"ceraa/harness/tool"
	"ceraa/internal/namedagents"
)

func TestRestrictRegistryForAgentProfile(t *testing.T) {
	registry := tool.DefaultRegistry()
	restrictRegistryForAgent(registry, namedagents.Agent{ToolProfile: namedagents.ProfileDraft})
	for _, banned := range []string{"bash", "send_media", "list_secrets", "schedule", "one", "mcp_use"} {
		if _, ok := registry.Get(banned); ok {
			t.Errorf("draft agent can still reach %s", banned)
		}
	}
	for _, kept := range []string{"read", "websearch", "recall"} {
		if _, ok := registry.Get(kept); !ok {
			t.Errorf("draft agent lost %s", kept)
		}
	}
	full := tool.DefaultRegistry()
	restrictRegistryForAgent(full, namedagents.Agent{ToolProfile: namedagents.ProfileFull})
	if _, ok := full.Get("bash"); !ok {
		t.Error("full profile was narrowed")
	}
}

func TestNamedAgentPromptLayersOverlayUnderCore(t *testing.T) {
	agent := namedagents.Agent{
		ID: "ops", Name: "Ops Lead", Role: "Watches operations",
		Personality: "Brief and dry.", ToolProfile: namedagents.ProfileDraft, Scope: "owner",
	}
	composed := namedAgentPrompt(agent, true)
	if !strings.HasPrefix(composed, "You are Ceraa Dev, a sharp colleague.") {
		t.Fatalf("core prompt is not first:\n%.200s", composed)
	}
	if strings.Index(composed, "Brief and dry") < strings.Index(composed, "You are Ceraa Dev, a sharp colleague") {
		t.Fatal("overlay outranks core")
	}
	if !strings.Contains(composed, "You are still Ceraa Dev") {
		t.Fatal("identity guard missing")
	}
	if plain := namedAgentPrompt(namedagents.Agent{}, false); strings.Contains(plain, "named-agent") {
		t.Fatal("no-agent prompt gained an overlay")
	}
}

func TestAgentsOverviewDecluttered(t *testing.T) {
	if got := agentsOverview(nil); !strings.Contains(got, "No named agents yet") {
		t.Fatalf("empty overview: %s", got)
	}
	got := agentsOverview([]namedagents.Agent{{
		ID: "chief-of-staff", Name: "Chief of Staff", Role: "Morning review",
		ToolProfile: "draft", Scope: "owner", DailyCap: 20, Enabled: true,
	}})
	for _, want := range []string{"chief-of-staff", "Chief of Staff", "/agents chief-of-staff", "/agents handoffs"} {
		if !strings.Contains(got, want) {
			t.Fatalf("overview missing %q:\n%s", want, got)
		}
	}
}
