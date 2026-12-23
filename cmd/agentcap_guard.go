package cmd

// agentcap_guard.go is where the CLI stops being an unauthenticated admin
// surface for agent shells. A shell the harness spawned carries
// CERAA_SESSION_ID and a scoped capability; with either present, this
// process is acting for the model, not the operator, and only the ops the
// capability grants may run: export its own session, dry-run an import,
// and for owner-scope runs a real import. Secret, mcp, undo, config and
// session listing are operator commands, or owner-approved tools, never
// something a shell reaches by naming the binary.
//
// With neither variable set this is the operator at their own terminal
// and everything runs as before. Stripping the variables is the known
// same-uid limit: the bash permission gate prompts on admin CLI shapes,
// and real confinement needs a separate uid, still open.

import (
	"ceraa/internal/envs"
	"fmt"
	"strings"

	"ceraa/internal/agentcap"

	"github.com/spf13/cobra"
)

// agentShell reports whether this process was spawned by an agent shell.
func agentShell() bool {
	return envs.Raw(agentcap.EnvName) != "" || envs.Raw("CERAA_SESSION_ID") != ""
}

// guardAgentCLI runs before every subcommand. It returns nil for the
// operator and for capability-granted ops, and refuses the rest.
func guardAgentCLI(cmd *cobra.Command, args []string) error {
	if !agentShell() {
		return nil
	}
	path := cmd.CommandPath()
	switch path {
	case "ceraa version", "ceraa help", "ceraa completion":
		return nil
	case "ceraa sessions export":
		target := ""
		if len(args) == 1 {
			target = args[0]
		}
		if current, _ := cmd.Flags().GetBool("current"); current || target == "" {
			target = envs.Raw("CERAA_SESSION_ID")
		}
		if agentcap.CheckViaSocket(envs.Raw(agentcap.EnvName), agentcap.OpExportOwn, target) {
			return nil
		}
		if target != "" && target == envs.Raw("CERAA_SESSION_ID") {
			// Own session named, grant still refused: the capability
			// check itself failed (daemon unreachable at the resolved
			// socket, or the capability expired), which is a different
			// fault from naming someone else's session.
			return fmt.Errorf("I could not check that export is allowed here, so it did not run. Try again from the running Ceraa, or in a moment.")
		}
		return fmt.Errorf("agent shells may export only their own session")
	case "ceraa sessions import":
		op := agentcap.OpImport
		if sessionsImportMutation.dryRun {
			op = agentcap.OpImportDryRun
		}
		if agentcap.CheckViaSocket(envs.Raw(agentcap.EnvName), op, "") {
			return nil
		}
		if op == agentcap.OpImportDryRun {
			return fmt.Errorf("That import check is not allowed here, so it did not run.")
		}
		return fmt.Errorf("agent shells may not import sessions; dry-run first and let the owner run the import")
	}
	// The root command itself with a prompt is the agent asking for a run;
	// from inside a shell that is recursion, not an operator act.
	return fmt.Errorf("%s is an operator command and does not run from an agent shell", strings.TrimPrefix(path, "ceraa "))
}
