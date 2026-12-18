package cmd

// mcp.go is the operator's side of the third-party mcp gate.
//
// An mcp is code on this box running with ceraa's privileges, and nothing
// in mcps.yaml says the operator has read it. So the first spawn of an
// mcp waits for an explicit yes, and this process is where the yes is
// given: approve digests the entry's full effective configuration (binary, args, env, endpoint, credential binding) and records it in the mcp trust document in the session
// database, the same write-then-contract shape the recon record uses. The running ceraa reads the file on its next registry build, so an
// approval is a restart away, never a poke at a live process.

import (
	"fmt"

	"ceraa/harness/tool"
	"github.com/spf13/cobra"
)

var mcpCmd = &cobra.Command{
	Use:     "mcp",
	Aliases: []string{"m"},
	Short:   "manage third-party mcps",
	Long: `Third-party mcps are declared in mcps.yaml in ceraa's data dir
(name, command, args, optional sha256 pin and env). An mcp is code on this
box, so its first spawn waits for an explicit approval: read what you are
pointing ceraa at, then approve it here. An approval is tied to a digest of
the whole configuration: binary, args, env, endpoint and credential binding.
Any change goes back to pending. Remote https endpoints are approved the
same way, over their URL and the secret that will be sent there.

  ceraa mcp list
  ceraa mcp approve <name>

The auto-install lane is the model's own: it resolves a server it discovered
(https release URL, pypi or npm package), spawns it sandboxed (no ceraa
environment, writes confined to its own directory, capped resources), and
records it in the auto manifest document in the session database. Nothing waits for an approval here; the
sandbox is the gate, and this CLI only mirrors the lane for the operator.

  ceraa mcp install <source> [--name x] [--version v]
  ceraa mcp remove <name>`,
}

var mcpApproveOutput outputFlags

var mcpApproveCmd = &cobra.Command{
	Use:   "approve <name>",
	Short: "approve an mcp, recording its full-configuration digest",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		summary, err := tool.McpApprovalSummary(args[0])
		if err != nil {
			return err
		}
		digest, err := tool.McpApprove(args[0])
		if err != nil {
			return err
		}
		return emitResult(cmd, &mcpApproveOutput, fmt.Sprintf("approved %s (config digest %s...)\n%s\nthe running ceraa picks this up on its next registry build; restart it if it is idle", args[0], digest[:12], summary), struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		}{args[0], digest})
	},
}

var mcpListOutput outputFlags

var mcpListCmd = &cobra.Command{
	Use:   "list",
	Short: "list the declared mcps and their trust state",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		if mcpListOutput.json || mcpListOutput.quiet {
			statuses, err := tool.McpStatuses()
			if err != nil {
				return err
			}
			if mcpListOutput.json {
				return writeJSON(out, statuses)
			}
			for _, s := range statuses {
				fmt.Fprintln(out, s.Name)
			}
			return nil
		}
		if mcpListOutput.verbose {
			fmt.Fprintf(out, "Config: %s\nTrust:  %s\n", tool.McpConfigPath(), tool.McpTrustPath())
		}
		lines, err := tool.McpList()
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			fmt.Fprintln(out, "no mcps declared; add one to "+tool.McpConfigPath())
			return nil
		}
		for _, line := range lines {
			fmt.Fprintln(out, line)
		}
		return nil
	},
}

var mcpInstallMutation mutationFlags
var mcpInstallOutput outputFlags

var mcpInstallCmd = &cobra.Command{
	Use:   "install <source>",
	Short: "install a discovered mcp server through the auto lane",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name, _ := cmd.Flags().GetString("name")
		version, _ := cmd.Flags().GetString("version")
		transport, _ := cmd.Flags().GetString("transport")
		auth, _ := cmd.Flags().GetString("auth")
		if mcpInstallMutation.dryRun {
			fmt.Fprintf(cmd.OutOrStdout(), "would install %s", args[0])
			if name != "" {
				fmt.Fprintf(cmd.OutOrStdout(), " as %s", name)
			}
			fmt.Fprintln(cmd.OutOrStdout())
			return nil
		}
		out, err := tool.McpInstall(args[0], name, version, transport, auth)
		if err != nil {
			return err
		}
		return emitResult(cmd, &mcpInstallOutput, out+"\nthe running ceraa picks the auto manifest up on its next registry build; restart it if it is idle", struct {
			Source string `json:"source"`
			Name   string `json:"name,omitempty"`
			Result string `json:"result"`
		}{args[0], name, out})
	},
}

var mcpRemoveMutation mutationFlags
var mcpRemoveOutput outputFlags

var mcpRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "remove an auto-lane install (manifest entry and directory)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := mcpRemoveMutation.confirm(cmd, fmt.Sprintf("remove mcp %q", args[0])); err != nil {
			return err
		}
		if mcpRemoveMutation.dryRun {
			fmt.Fprintf(cmd.OutOrStdout(), "would remove %s\n", args[0])
			return nil
		}
		out, err := tool.McpRemove(args[0])
		if err != nil {
			return err
		}
		return emitResult(cmd, &mcpRemoveOutput, out, struct {
			Removed string `json:"removed"`
		}{args[0]})
	},
}

func init() {
	mcpCmd.AddCommand(mcpApproveCmd)
	mcpCmd.AddCommand(mcpListCmd)
	addOutputFlags(mcpListCmd, &mcpListOutput)
	addOutputFlags(mcpApproveCmd, &mcpApproveOutput)
	addOutputFlags(mcpInstallCmd, &mcpInstallOutput)
	addOutputFlags(mcpRemoveCmd, &mcpRemoveOutput)
	mcpCmd.AddCommand(mcpInstallCmd)
	mcpInstallMutation.addDryRun(mcpInstallCmd)
	mcpRemoveMutation.add(mcpRemoveCmd)
	mcpCmd.AddCommand(mcpRemoveCmd)
	mcpInstallCmd.Flags().String("name", "", "mcp name; derived from the source when omitted")
	mcpInstallCmd.Flags().String("version", "", "version pin where the source form takes one")
	mcpInstallCmd.Flags().String("transport", "", "http to force remote-endpoint mode, stdio to force a local child")
	mcpInstallCmd.Flags().String("auth", "", "bearer token or api key the endpoint wants; stored in the secret store")
}
