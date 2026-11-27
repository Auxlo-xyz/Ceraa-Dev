package cmd

// plugin.go is the operator's side of the third-party plugin gate.
//
// A plugin is code on this box running with ceraa's privileges, and nothing
// in plugins.yaml says the operator has read it. So the first spawn of a
// plugin waits for an explicit yes, and this process is where the yes is
// given: approve resolves the entry, hashes the binary, and records it in
// plugins.trust.yaml, the same write-then-contract shape the recon record
// uses. The running ceraa reads the file on its next registry build, so an
// approval is a restart away, never a poke at a live process.

import (
	"fmt"

	"ceraa/harness/tool"
	"github.com/spf13/cobra"
)

var pluginCmd = &cobra.Command{
	Use:   "plugin",
	Short: "manage third-party mcp plugins",
	Long: `Third-party plugins are declared in plugins.yaml in ceraa's data dir
(name, command, args, optional sha256 pin and env). A plugin is code on this
box, so its first spawn waits for an explicit approval: read what you are
pointing ceraa at, then approve it here. An approval is tied to the binary's
sha256; a changed binary goes back to pending.

  ceraa plugin list
  ceraa plugin approve <name>`,
}

var pluginApproveCmd = &cobra.Command{
	Use:   "approve <name>",
	Short: "approve a plugin, recording its binary's sha256",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		digest, err := tool.PluginApprove(args[0])
		if err != nil {
			return err
		}
		fmt.Printf("approved %s (sha256 %s...)\n", args[0], digest[:12])
		fmt.Println("the running ceraa picks this up on its next registry build; restart it if it is idle")
		return nil
	},
}

var pluginListCmd = &cobra.Command{
	Use:   "list",
	Short: "list the declared plugins and their trust state",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		lines, err := tool.PluginList()
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			fmt.Println("no plugins declared; add one to " + tool.PluginConfigPath())
			return nil
		}
		for _, line := range lines {
			fmt.Println(line)
		}
		return nil
	},
}

func init() {
	pluginCmd.AddCommand(pluginApproveCmd)
	pluginCmd.AddCommand(pluginListCmd)
}
