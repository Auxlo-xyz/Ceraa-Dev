package cmd

// agents.go is the operator surface for named agents: roles Ceraa
// plays (chief of staff, ops lead, support triage) with a personality
// overlay that cannot override the core prompt, a tool profile, a
// scope, a daily cap, and a dedicated session. Handoffs between
// agents are visible here and in the audit log; nothing is sent
// externally. It is an operator command; the agent-shell guard
// refuses it like secret and config.
//
// The relay subcommand only validates CERAA_RELAY_API and
// CERAA_RELAY_HOSTNAME. The branded hostname and any relay
// infrastructure are deferred owner decisions: this build provisions
// nothing and buys nothing.

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ceraa/internal/config"
	"ceraa/internal/namedagents"
	"ceraa/internal/paths"
	"ceraa/internal/relay"
)

func agentsService() (*namedagents.Service, int64, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, 0, fmt.Errorf("load config: %w", err)
	}
	owner := cfg.Telegram.AllowedUserID
	return &namedagents.Service{
		Dir:           paths.DataDir(),
		SchedulerFile: cfg.SchedulerFile,
		OwnerID:       owner,
	}, owner, nil
}

var agentsCmd = &cobra.Command{
	Use:   "agents",
	Short: "Named agents: roles, tool profiles, caps, bindings, and handoffs",
	Long: `Named agents are roles Ceraa plays, each with its own session, a
personality overlay under the core prompt (it cannot rename Ceraa or
lift security and approval rules), a tool profile (full, core,
draft, readonly), a scope, and a daily run cap. Bind one to a
Telegram group topic, hand work between agents with a visible
handoff record, and optionally install a morning review job.

Existing installs are not seeded or nagged. A fresh install gets a
chief-of-staff default; delete it and it stays deleted.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAgentsList(cmd)
	},
}

var agentsListOutput outputFlags

var agentsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List named agents",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAgentsList(cmd)
	},
}

func printAgent(cmd *cobra.Command, agent namedagents.Agent) {
	state := "enabled"
	if !agent.Enabled {
		state = "disabled"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  [%s]  %s  scope=%s cap=%d/day session=%s\n",
		agent.ID, agent.Name, state, agent.ToolProfile, agent.Scope, agent.DailyCap, agent.SessionID)
	fmt.Fprintf(cmd.OutOrStdout(), "  role: %s\n", agent.Role)
	if agent.Personality != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  personality: %s\n", agent.Personality)
	}
	if agent.Binding.ChatID != 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  binding: chat %d topic %d\n", agent.Binding.ChatID, agent.Binding.ThreadID)
	}
}

func runAgentsList(cmd *cobra.Command) error {
	svc, owner, err := agentsService()
	if err != nil {
		return err
	}
	agents, err := svc.List(owner)
	if err != nil {
		return err
	}
	if agentsListOutput.json {
		return writeJSON(cmd.OutOrStdout(), agents)
	}
	if len(agents) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no named agents yet; create one with: ceraa agents create <id> --name \"Ops Lead\" --role \"Watches operations\"")
		return nil
	}
	for _, agent := range agents {
		if agentsListOutput.quiet {
			fmt.Fprintln(cmd.OutOrStdout(), agent.ID)
			continue
		}
		printAgent(cmd, agent)
	}
	return nil
}

type agentFlags struct {
	name        string
	role        string
	personality string
	profile     string
	scope       string
	dailyCap    int
	chatID      int64
	threadID    int
	enabled     bool
	disabled    bool
}

func (f *agentFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.name, "name", "", "display name (a role label; it does not rename Ceraa)")
	cmd.Flags().StringVar(&f.role, "role", "", "what this agent is for")
	cmd.Flags().StringVar(&f.personality, "personality", "", "tone overlay under the core prompt; cannot override core, security, or approval rules")
	cmd.Flags().StringVar(&f.profile, "profile", "", "tool profile: full, core, draft, or readonly (default draft)")
	cmd.Flags().StringVar(&f.scope, "scope", "", "owner or telegram-group:<chat id> (default owner)")
	cmd.Flags().IntVar(&f.dailyCap, "daily-cap", 0, "max runs per day, 1-500 (default 20)")
	cmd.Flags().Int64Var(&f.chatID, "chat-id", 0, "bind to this Telegram chat id")
	cmd.Flags().IntVar(&f.threadID, "thread-id", 0, "bind to this forum topic id inside the chat")
	cmd.Flags().BoolVar(&f.enabled, "enabled", false, "enable the agent")
	cmd.Flags().BoolVar(&f.disabled, "disabled", false, "disable the agent")
}

func (f *agentFlags) input(id string) namedagents.Input {
	in := namedagents.Input{
		ID: id, Name: f.name, Role: f.role, Personality: f.personality,
		ToolProfile: f.profile, Scope: f.scope, DailyCap: f.dailyCap,
		Binding: namedagents.Binding{ChatID: f.chatID, ThreadID: f.threadID},
	}
	if f.enabled {
		yes := true
		in.Enabled = &yes
	}
	if f.disabled {
		no := false
		in.Enabled = &no
	}
	return in
}

var agentsCreateFlags agentFlags
var agentsCreateOutput outputFlags

var agentsCreateCmd = &cobra.Command{
	Use:   "create <id>",
	Short: "Create a named agent with its own session",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		agent, err := svc.Create(owner, agentsCreateFlags.input(args[0]))
		if err != nil {
			return err
		}
		return emitResult(cmd, &agentsCreateOutput,
			fmt.Sprintf("Created %s (%s), session %s. Talk to it with /agents %s in Telegram.", agent.ID, agent.Name, agent.SessionID, agent.ID),
			agent)
	},
}

var agentsUpdateFlags agentFlags
var agentsUpdateOutput outputFlags

var agentsUpdateCmd = &cobra.Command{
	Use:   "update <id>",
	Short: "Update a named agent; unset flags keep their values, the session never moves",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		existing, ok, err := svc.Get(args[0])
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", namedagents.ErrNotFound, args[0])
		}
		in := namedagents.Input{
			ID: existing.ID, Name: existing.Name, Role: existing.Role,
			Personality: existing.Personality, ToolProfile: existing.ToolProfile,
			Scope: existing.Scope, DailyCap: existing.DailyCap, Binding: existing.Binding,
		}
		f := agentsUpdateFlags
		if f.name != "" {
			in.Name = f.name
		}
		if f.role != "" {
			in.Role = f.role
		}
		if cmd.Flags().Changed("personality") {
			in.Personality = f.personality
		}
		if f.profile != "" {
			in.ToolProfile = f.profile
		}
		if f.scope != "" {
			in.Scope = f.scope
		}
		if f.dailyCap != 0 {
			in.DailyCap = f.dailyCap
		}
		if cmd.Flags().Changed("chat-id") {
			in.Binding.ChatID = f.chatID
		}
		if cmd.Flags().Changed("thread-id") {
			in.Binding.ThreadID = f.threadID
		}
		if f.enabled {
			yes := true
			in.Enabled = &yes
		}
		if f.disabled {
			no := false
			in.Enabled = &no
		}
		agent, err := svc.Update(owner, args[0], in)
		if err != nil {
			return err
		}
		return emitResult(cmd, &agentsUpdateOutput,
			fmt.Sprintf("Updated %s (%s), session %s.", agent.ID, agent.Name, agent.SessionID), agent)
	},
}

var agentsDeleteYes bool
var agentsDeleteOutput outputFlags

var agentsDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a named agent (its session history stays for the owner)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !agentsDeleteYes {
			return fmt.Errorf("delete needs --yes; the session history is kept, the role and its queued handoffs are not")
		}
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		if err := svc.Delete(owner, args[0]); err != nil {
			return err
		}
		return emitResult(cmd, &agentsDeleteOutput, "Deleted "+args[0]+".", map[string]string{"deleted": args[0]})
	},
}

var agentsHandoffsAgent string
var agentsHandoffsOutput outputFlags

var agentsHandoffsCmd = &cobra.Command{
	Use:   "handoffs",
	Short: "Show the owner-visible inter-agent handoff log",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		handoffs, err := svc.Handoffs(owner, agentsHandoffsAgent)
		if err != nil {
			return err
		}
		if agentsHandoffsOutput.json {
			return writeJSON(cmd.OutOrStdout(), handoffs)
		}
		if len(handoffs) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "no handoffs recorded")
			return nil
		}
		for _, h := range handoffs {
			fmt.Fprintf(cmd.OutOrStdout(), "%s  %s -> %s  [%s] scope=%s external=%v\n  %s\n",
				h.ID, h.From, h.To, h.Status, h.Scope, h.External, h.Message)
		}
		return nil
	},
}

var agentsHandoffOutput outputFlags

var agentsHandoffCmd = &cobra.Command{
	Use:   "handoff <from> <to> <message...>",
	Short: "Queue a visible handoff from one agent to another (same scope, no external send)",
	Args:  cobra.MinimumNArgs(3),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		h, err := svc.QueueHandoff(owner, args[0], args[1], strings.Join(args[2:], " "))
		if err != nil {
			return err
		}
		return emitResult(cmd, &agentsHandoffOutput,
			fmt.Sprintf("Queued %s: %s -> %s, delivered as a scoped prompt on its next run.", h.ID, h.From, h.To), h)
	},
}

var agentsApproveOutput outputFlags

var agentsApproveCmd = &cobra.Command{
	Use:   "approve <handoff-id>",
	Short: "Approve an agent-planted handoff waiting for the owner",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		h, err := svc.ApproveHandoff(owner, args[0])
		if err != nil {
			return err
		}
		return emitResult(cmd, &agentsApproveOutput,
			fmt.Sprintf("Approved %s: %s -> %s.", h.ID, h.From, h.To), h)
	},
}

var agentsMorningCron string
var agentsMorningYes bool
var agentsMorningOutput outputFlags

var agentsMorningCmd = &cobra.Command{
	Use:   "morning-review <id>",
	Short: "Install the optional morning review ritual job for one agent",
	Long: `Creates a weekday morning job bound to the agent's dedicated
session and scope. It reviews queued handoffs and open items and
drafts a brief for the owner. It sends nothing externally. Running
it again reports the existing job instead of duplicating it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		jobID, created, err := svc.InstallMorningReview(owner, args[0], agentsMorningCron, agentsMorningYes)
		if err != nil {
			if err == namedagents.ErrNotConfirmed {
				return fmt.Errorf("morning review needs --yes; it creates a scheduled job")
			}
			return err
		}
		verb := "already exists"
		if created {
			verb = "created"
		}
		return emitResult(cmd, &agentsMorningOutput,
			fmt.Sprintf("Morning review job %s %s.", jobID, verb),
			map[string]any{"job_id": jobID, "created": created})
	},
}

var agentsRelayOutput outputFlags

var agentsRelayCmd = &cobra.Command{
	Use:   "relay",
	Short: "Check relay config (CERAA_RELAY_API, CERAA_RELAY_HOSTNAME); provisions nothing",
	Long: `Validates the relay configuration seam and reports its state.
The branded hostname and any relay infrastructure are deferred
owner decisions: nothing is provisioned, bought, or contacted.
Both variables unset is the normal, disabled state.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := relay.FromEnv()
		if err != nil {
			return err
		}
		if agentsRelayOutput.json {
			return writeJSON(cmd.OutOrStdout(), cfg)
		}
		if !cfg.Enabled {
			fmt.Fprintln(cmd.OutOrStdout(), "Relay: disabled (CERAA_RELAY_API and CERAA_RELAY_HOSTNAME unset).")
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Relay: configured, api=%s hostname=%s provisioned=%v\n", cfg.API, cfg.Hostname, cfg.Provisioned)
		}
		fmt.Fprintln(cmd.OutOrStdout(), cfg.Note+".")
		return nil
	},
}

func init() {
	addOutputFlags(agentsListCmd, &agentsListOutput)
	agentsCreateFlags.add(agentsCreateCmd)
	addOutputFlags(agentsCreateCmd, &agentsCreateOutput)
	agentsUpdateFlags.add(agentsUpdateCmd)
	addOutputFlags(agentsUpdateCmd, &agentsUpdateOutput)
	agentsDeleteCmd.Flags().BoolVar(&agentsDeleteYes, "yes", false, "confirm the delete")
	addOutputFlags(agentsDeleteCmd, &agentsDeleteOutput)
	agentsHandoffsCmd.Flags().StringVar(&agentsHandoffsAgent, "agent", "", "only handoffs from or to this agent")
	addOutputFlags(agentsHandoffsCmd, &agentsHandoffsOutput)
	addOutputFlags(agentsHandoffCmd, &agentsHandoffOutput)
	addOutputFlags(agentsApproveCmd, &agentsApproveOutput)
	agentsMorningCmd.Flags().StringVar(&agentsMorningCron, "cron", "", "cron schedule (default weekday 08:00)")
	agentsMorningCmd.Flags().BoolVar(&agentsMorningYes, "yes", false, "confirm creating the scheduled job")
	addOutputFlags(agentsMorningCmd, &agentsMorningOutput)
	addOutputFlags(agentsRelayCmd, &agentsRelayOutput)
	agentsCmd.AddCommand(agentsListCmd, agentsCreateCmd, agentsUpdateCmd, agentsDeleteCmd,
		agentsHandoffsCmd, agentsHandoffCmd, agentsApproveCmd, agentsMorningCmd, agentsRelayCmd)
}
