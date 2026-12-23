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
		return "No named agents yet. Create one in the Mini App, or with ceraa agents create. A fresh install starts with a chief of staff, and existing installs are left alone."
	}
	var b strings.Builder
	b.WriteString("Named agents, the extra roles Ceraa can play, each with its own chat:\n")
	for _, agent := range agents {
		state := "on"
		if !agent.Enabled {
			state = "off"
		}
		fmt.Fprintf(&b, "\n%s (%s), %s, tools: %s, up to %d runs a day\n%s\nTalk to it: /agents %s",
			agent.Name, agent.ID, state, agent.ToolProfile, agent.DailyCap, agent.Role, agent.ID)
		if agent.Binding.ChatID != 0 {
			fmt.Fprintf(&b, "\nLives in chat %d, topic %d", agent.Binding.ChatID, agent.Binding.ThreadID)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n/agents handoffs shows messages passed between agents. Manage agents in the Mini App, or with ceraa agents.")
	return b.String()
}

// handleAgentsCommand is owner-only by construction: it runs in the
// owner private chat path, and the service re-checks the owner id.
func handleAgentsCommand(token string, chatID int64, text string) {
	seedNamedAgentsIfFresh()
	svc, err := namedAgentsService()
	if err != nil {
		send(token, chatID, "I could not load your named agents just now. Try again in a bit.")
		return
	}
	parts := strings.Fields(text)
	if len(parts) == 1 {
		agents, err := svc.List(ownerID())
		if err != nil {
			send(token, chatID, "I could not load your named agents just now. Try again in a bit.")
			return
		}
		send(token, chatID, agentsOverview(agents))
		return
	}
	if parts[1] == "handoffs" {
		handoffs, err := svc.Handoffs(ownerID(), "")
		if err != nil {
			send(token, chatID, "I could not load messages between agents just now. Try again in a bit.")
			return
		}
		if len(handoffs) == 0 {
			send(token, chatID, "No messages between agents yet. Pass one like this: ceraa agents handoff scout writer \"check the draft\".")
			return
		}
		var b strings.Builder
		b.WriteString("Messages between agents, all where you can see them:\n")
		for _, h := range handoffs {
			fmt.Fprintf(&b, "\n%s to %s, %s\n%s\n", h.From, h.To, strings.ReplaceAll(h.Status, "_", " "), h.Message)
		}
		send(token, chatID, b.String())
		return
	}
	agent, ok, err := svc.Get(parts[1])
	if err != nil || !ok {
		send(token, chatID, "I do not know an agent called "+parts[1]+". Send /agents for the list.")
		return
	}
	if !agent.Enabled {
		send(token, chatID, agent.Name+" is off. Turn it on in the Mini App, or with ceraa agents update "+agent.ID+" --enabled.")
		return
	}
	if agent.Scope != "owner" {
		send(token, chatID, agent.Name+" only works in its own place, not in this chat.")
		return
	}
	previous := currentSessionID(chatID)
	if err := defaultState.setSession(chatID, agent.SessionID); err != nil {
		send(token, chatID, "I could not switch to "+agent.Name+" just now. Try again in a bit.")
		return
	}
	if previous != agent.SessionID {
		flushHarvestOnSessionClose(chatID, previous)
	}
	send(token, chatID, "Now talking to "+agent.Name+" ("+agent.Role+"). /sessions switches back.")
}
