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
	Short:   "Manage extra tools from other people (MCPs)",
	Long: `Extra tools from other people are listed in mcps.yaml in
Ceraa's data folder. One of these is code running on this computer,
so it does not start until you approve it: read what you are pointing
Ceraa at, then approve it here. Your approval covers exactly what you
saw, the program, its arguments, its settings and any secret it gets.
Change any of that and it asks again. Tools that live elsewhere over
https work the same way, approved over their address and the secret
that will be sent there.

  ceraa mcp list
  ceraa mcp approve <name>

Ceraa can also install one it found by itself. That copy runs fenced
in: no access to Ceraa's own settings, writes kept to its own folder,
and limits on what it can use. The fence is the safety there, so
nothing waits for approval, and this command just shows you the same
list.

  ceraa mcp install <source> [--name x] [--version v]
  ceraa mcp remove <name>`,
}

var mcpApproveOutput outputFlags

var mcpApproveCmd = &cobra.Command{
	Use:   "approve <name>",
	Short: "Approve one of these tools, exactly as it is set up now",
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
		return emitResult(cmd, &mcpApproveOutput, fmt.Sprintf("Approved %s, exactly as set up now.\n%s\nA running Ceraa picks this up when it next loads its tools. Restart it if it is idle and you want it sooner.", args[0], summary), struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		}{args[0], digest})
	},
}

var mcpListOutput outputFlags

var mcpListCmd = &cobra.Command{
	Use:   "list",
	Short: "List these tools and whether each is approved",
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
			fmt.Fprintf(out, "Listed in: %s\nApprovals kept in: %s\n", tool.McpConfigPath(), tool.McpTrustPath())
		}
		lines, err := tool.McpList()
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			fmt.Fprintln(out, "None listed yet. Add one to "+tool.McpConfigPath()+".")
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
	Short: "Install one of these tools the fenced-in way",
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
		return emitResult(cmd, &mcpInstallOutput, out+"\nA running Ceraa picks this up when it next loads its tools. Restart it if it is idle and you want it sooner.", struct {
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
	Short: "Remove a fenced-in install and its folder",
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
	mcpInstallCmd.Flags().String("name", "", "name for it, worked out from the source if you leave this out")
	mcpInstallCmd.Flags().String("version", "", "exact version, where the source lets you pick one")
	mcpInstallCmd.Flags().String("transport", "", "http if it lives elsewhere, stdio if it runs here")
	mcpInstallCmd.Flags().String("auth", "", "the key it wants, kept with your other secrets")
}
