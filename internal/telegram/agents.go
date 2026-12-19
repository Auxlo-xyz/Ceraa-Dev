package telegram

import (
	"fmt"
	"strings"

	"ceraa/harness/tool"
	"ceraa/internal/config"
	"ceraa/internal/namedagents"
	"ceraa/internal/paths"
)

// Named agents wiring. The registry lives in internal/namedagents;
// this file is the Telegram face: service construction, the fresh
// install seed, the owner /agents command, and the run-path hooks
// (persona overlay, tool profile, daily cap, handoff delivery).

func namedAgentsService() (*namedagents.Service, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return &namedagents.Service{
		Dir:           paths.DataDir(),
		SchedulerFile: cfg.SchedulerFile,
		OwnerID:       ownerID(),
	}, nil
}

// seedNamedAgentsIfFresh creates the chief-of-staff default only
// while onboarding would still prompt: a fresh or part-finished
// install. Established, skipped, and completed installs get no seed
// and no nag; the registry stays empty until the owner adds one.
func seedNamedAgentsIfFresh() {
	svc, err := namedAgentsService()
	if err != nil {
		return
	}
	established := true
	if onboarding, err := onboardingService(); err == nil {
		if view, err := onboarding.View(); err == nil && view.ShouldPrompt {
			established = false
		}
	}
	_, _ = svc.SeedIfFresh(established)
}

// resolveNamedAgent finds the agent a run belongs to and checks its
// scope against the chat it is running in. A group-scoped agent
// never applies in the owner DM and an owner agent never applies in
// a group, whatever session or binding named it.
func resolveNamedAgent(sessionID string, chatID int64, threadID int) (namedagents.Agent, bool) {
	svc, err := namedAgentsService()
	if err != nil {
		return namedagents.Agent{}, false
	}
	agent, ok, err := svc.ResolveForRun(sessionID, chatID, threadID)
	if err != nil || !ok {
		return namedagents.Agent{}, false
	}
	if chatID != 0 && agent.Scope != telegramPrivacyScope(chatID) {
		return namedagents.Agent{}, false
	}
	return agent, true
}

// restrictRegistryForAgent removes every tool the agent's profile
// does not allow. Removal, not hiding: a tool the model names from
// memory must not be reachable.
func restrictRegistryForAgent(registry *tool.Registry, agent namedagents.Agent) {
	if agent.ToolProfile == namedagents.ProfileFull {
		return
	}
	for _, entry := range registry.All() {
		if !namedagents.ToolAllowed(agent.ToolProfile, entry.Name()) {
			registry.Remove(entry.Name())
		}
	}
}

// prepareNamedAgentRun applies the cap and drains queued handoffs
// into the prompt. A cap refusal fails the run visibly; handoffs
// ride as a scoped block ahead of the owner's words.
func prepareNamedAgentRun(agent namedagents.Agent, userText string) (string, error) {
	svc, err := namedAgentsService()
	if err != nil {
		return userText, nil
	}
	if err := svc.ReserveRun(agent.ID); err != nil {
		return "", err
	}
	block, _, err := svc.DrainForAgent(agent.ID)
	if err != nil {
		return userText, nil
	}
	return block + userText, nil
}

func agentsOverview(agents []namedagents.Agent) string {
	if len(agents) == 0 {
		return "No named agents yet. Create one in the Mini App or with ceraa agents create. A fresh install starts with a chief of staff; existing installs are left alone."
	}
	var b strings.Builder
	b.WriteString("Named agents (roles Ceraa plays, each with its own session):\n")
	for _, agent := range agents {
		state := "enabled"
		if !agent.Enabled {
			state = "disabled"
		}
		fmt.Fprintf(&b, "\n%s: %s [%s, %s, scope %s, cap %d/day]\n%s\nTalk to it: /agents %s",
			agent.ID, agent.Name, state, agent.ToolProfile, agent.Scope, agent.DailyCap, agent.Role, agent.ID)
		if agent.Binding.ChatID != 0 {
			fmt.Fprintf(&b, "\nBound to chat %d topic %d", agent.Binding.ChatID, agent.Binding.ThreadID)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n/agents handoffs shows the inter-agent log. Manage agents in the Mini App or with ceraa agents.")
	return b.String()
}

// handleAgentsCommand is owner-only by construction: it runs in the
// owner private chat path, and the service re-checks the owner id.
func handleAgentsCommand(token string, chatID int64, text string) {
	seedNamedAgentsIfFresh()
	svc, err := namedAgentsService()
	if err != nil {
		send(token, chatID, "Named agents unavailable: "+err.Error())
		return
	}
	parts := strings.Fields(text)
	if len(parts) == 1 {
		agents, err := svc.List(ownerID())
		if err != nil {
			send(token, chatID, "Named agents unavailable: "+err.Error())
			return
		}
		send(token, chatID, agentsOverview(agents))
		return
	}
	if parts[1] == "handoffs" {
		handoffs, err := svc.Handoffs(ownerID(), "")
		if err != nil {
			send(token, chatID, "Handoffs unavailable: "+err.Error())
			return
		}
		if len(handoffs) == 0 {
			send(token, chatID, "No handoffs recorded. Queue one with ceraa agents handoff <from> <to> <message>.")
			return
		}
		var b strings.Builder
		b.WriteString("Inter-agent handoffs (owner-visible, nothing external):\n")
		for _, h := range handoffs {
			fmt.Fprintf(&b, "\n%s: %s -> %s [%s]\n%s\n", h.ID, h.From, h.To, h.Status, h.Message)
		}
		send(token, chatID, b.String())
		return
	}
	agent, ok, err := svc.Get(parts[1])
	if err != nil || !ok {
		send(token, chatID, "Unknown agent: "+parts[1]+". Send /agents for the list.")
		return
	}
	if !agent.Enabled {
		send(token, chatID, agent.Name+" is disabled. Enable it in the Mini App or with ceraa agents update "+agent.ID+" --enabled.")
		return
	}
	if agent.Scope != "owner" {
		send(token, chatID, agent.Name+" is scoped to "+agent.Scope+" and runs there, not in this chat.")
		return
	}
	previous := currentSessionID(chatID)
	if err := defaultState.setSession(chatID, agent.SessionID); err != nil {
		send(token, chatID, "Could not switch session: "+err.Error())
		return
	}
	if previous != agent.SessionID {
		flushHarvestOnSessionClose(chatID, previous)
	}
	send(token, chatID, "Now talking to "+agent.Name+" ("+agent.Role+"), session "+agent.SessionID+". /sessions switches back.")
}
