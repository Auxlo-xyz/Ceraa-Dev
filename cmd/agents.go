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
		return nil, 0, fmt.Errorf("I could not read your settings, so that did not happen. Check the settings file, then try again. Details: %w", err)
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
	Short: "Named agents: extra roles Ceraa can play, and messages between them",
	Long: `A named agent is a role Ceraa plays, like a chief of staff or
an ops lead. Each one has its own chat, an extra tone on top of the
main rules (the main rules always win, and it cannot rename Ceraa or
skip approvals), a limit on which tools it may use (full, core,
draft, or readonly), a place it belongs (just you, or one Telegram
group), and a limit on runs per day. You can tie one to a Telegram
group topic, pass messages between agents where you can see them,
and give one a morning review job.

Existing installs are left alone. A fresh install starts with a
chief of staff; delete it and it stays deleted.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAgentsList(cmd)
	},
}

var agentsListOutput outputFlags

var agentsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your named agents",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAgentsList(cmd)
	},
}

// plainAgentScope and plainHandoffStatus keep raw scope and status
// values out of what the user reads. The values themselves do not
// change.
func plainAgentScope(scope string) string {
	switch {
	case scope == "" || scope == "owner":
		return "just you"
	case strings.HasPrefix(scope, "telegram-group:"):
		return "Telegram group " + strings.TrimPrefix(scope, "telegram-group:")
	default:
		return scope
	}
}

func plainHandoffStatus(status string) string {
	switch status {
	case "queued", "pending":
		return "waiting to be picked up"
	case "delivered":
		return "picked up"
	case "approved":
		return "approved by you"
	case "waiting_approval", "awaiting_approval":
		return "waiting for your approval"
	default:
		return strings.ReplaceAll(status, "_", " ")
	}
}

func printAgent(cmd *cobra.Command, agent namedagents.Agent) {
	state := "on"
	if !agent.Enabled {
		state = "off"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s (%s), %s, tools: %s, belongs to: %s, up to %d runs a day\n",
		agent.Name, agent.ID, state, agent.ToolProfile, plainAgentScope(agent.Scope), agent.DailyCap)
	fmt.Fprintf(cmd.OutOrStdout(), "  role: %s\n", agent.Role)
	if agent.Personality != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  tone: %s\n", agent.Personality)
	}
	if agent.Binding.ChatID != 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "  lives in chat %d, topic %d\n", agent.Binding.ChatID, agent.Binding.ThreadID)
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
		fmt.Fprintln(cmd.OutOrStdout(), "No named agents yet. Create one with: ceraa agents create <id> --name \"Ops Lead\" --role \"Watches operations\"")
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
	cmd.Flags().StringVar(&f.name, "name", "", "the name you will see (it does not rename Ceraa)")
	cmd.Flags().StringVar(&f.role, "role", "", "what this agent is for")
	cmd.Flags().StringVar(&f.personality, "personality", "", "extra tone on top of the main rules, which always win")
	cmd.Flags().StringVar(&f.profile, "profile", "", "which tools it may use: full, core, draft, or readonly (default draft)")
	cmd.Flags().StringVar(&f.scope, "scope", "", "where it belongs: owner, or telegram-group:<chat id> (default owner)")
	cmd.Flags().IntVar(&f.dailyCap, "daily-cap", 0, "most runs per day, 1 to 500 (default 20)")
	cmd.Flags().Int64Var(&f.chatID, "chat-id", 0, "tie it to this Telegram chat id")
	cmd.Flags().IntVar(&f.threadID, "thread-id", 0, "tie it to this topic id inside the chat")
	cmd.Flags().BoolVar(&f.enabled, "enabled", false, "turn the agent on")
	cmd.Flags().BoolVar(&f.disabled, "disabled", false, "turn the agent off")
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
	Short: "Create a named agent with its own chat",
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
			fmt.Sprintf("Created %s (%s). Talk to it with /agents %s in Telegram.", agent.Name, agent.ID, agent.ID),
			agent)
	},
}

var agentsUpdateFlags agentFlags
var agentsUpdateOutput outputFlags

var agentsUpdateCmd = &cobra.Command{
	Use:   "update <id>",
	Short: "Change a named agent. Anything you leave out stays as it is.",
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
			fmt.Sprintf("Updated %s (%s).", agent.Name, agent.ID), agent)
	},
}

var agentsDeleteYes bool
var agentsDeleteOutput outputFlags

var agentsDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a named agent. Its chat history stays.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !agentsDeleteYes {
			return fmt.Errorf("add --yes to delete it. Its chat history is kept, but the role and any messages waiting for it are not.")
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
	Short: "Show messages passed between agents",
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
			fmt.Fprintln(cmd.OutOrStdout(), "No messages between agents yet.")
			return nil
		}
		for _, h := range handoffs {
			fmt.Fprintf(cmd.OutOrStdout(), "%s to %s, %s (%s)\n  %s\n",
				h.From, h.To, plainHandoffStatus(h.Status), h.ID, h.Message)
		}
		return nil
	},
}

var agentsHandoffOutput outputFlags

var agentsHandoffCmd = &cobra.Command{
	Use:   "handoff <from> <to> <message...>",
	Short: "Pass a message from one agent to another, where you can see it",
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
			fmt.Sprintf("Message queued from %s to %s. It will see it next time it runs. (%s)", h.From, h.To, h.ID), h)
	},
}

var agentsApproveOutput outputFlags

var agentsApproveCmd = &cobra.Command{
	Use:   "approve <handoff-id>",
	Short: "Approve a message an agent wants to pass to another agent",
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
			fmt.Sprintf("Approved. %s can pass that to %s.", h.From, h.To), h)
	},
}

var agentsMorningCron string
var agentsMorningYes bool
var agentsMorningOutput outputFlags

var agentsMorningCmd = &cobra.Command{
	Use:   "morning-review <id>",
	Short: "Give one agent a morning review job",
	Long: `Sets up a weekday morning job for this agent. It looks over
messages waiting for it and things still open, then drafts a short
brief for you. It sends nothing to anyone else. Running this again
just tells you the job is already there.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := agentsService()
		if err != nil {
			return err
		}
		jobID, created, err := svc.InstallMorningReview(owner, args[0], agentsMorningCron, agentsMorningYes)
		if err != nil {
			if err == namedagents.ErrNotConfirmed {
				return fmt.Errorf("add --yes to set up the morning review. It creates a scheduled job.")
			}
			return err
		}
		verb := "is already set up"
		if created {
			verb = "is set up"
		}
		return emitResult(cmd, &agentsMorningOutput,
			fmt.Sprintf("Morning review %s.", verb),
			map[string]any{"job_id": jobID, "created": created})
	},
}

var agentsRelayOutput outputFlags

var agentsRelayCmd = &cobra.Command{
	Use:   "relay",
	Short: "Check the relay settings. This sets nothing up.",
	Long: `Checks the relay settings (CERAA_RELAY_API and
CERAA_RELAY_HOSTNAME) and says what they mean. Nothing is set up,
bought, or contacted. Leaving both unset is normal, and means the
relay is off.`,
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
			fmt.Fprintln(cmd.OutOrStdout(), "Relay is off. CERAA_RELAY_API and CERAA_RELAY_HOSTNAME are not set.")
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Relay settings look fine: %s at %s.\n", cfg.API, cfg.Hostname)
		}
		fmt.Fprintln(cmd.OutOrStdout(), cfg.Note)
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
	agentsHandoffsCmd.Flags().StringVar(&agentsHandoffsAgent, "agent", "", "only messages from or to this agent")
	addOutputFlags(agentsHandoffsCmd, &agentsHandoffsOutput)
	addOutputFlags(agentsHandoffCmd, &agentsHandoffOutput)
	addOutputFlags(agentsApproveCmd, &agentsApproveOutput)
	agentsMorningCmd.Flags().StringVar(&agentsMorningCron, "cron", "", "when it runs, as a cron schedule (default weekdays at 08:00)")
	agentsMorningCmd.Flags().BoolVar(&agentsMorningYes, "yes", false, "yes, create the scheduled job")
	addOutputFlags(agentsMorningCmd, &agentsMorningOutput)
	addOutputFlags(agentsRelayCmd, &agentsRelayOutput)
	agentsCmd.AddCommand(agentsListCmd, agentsCreateCmd, agentsUpdateCmd, agentsDeleteCmd,
		agentsHandoffsCmd, agentsHandoffCmd, agentsApproveCmd, agentsMorningCmd, agentsRelayCmd)
}
