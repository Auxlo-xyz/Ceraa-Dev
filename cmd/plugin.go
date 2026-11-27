package cmd

// plugin.go is the operator's side of the third-party plugin gate.
//
// A plugin is code on this box running with ceraa's privileges, and nothing
// in plugins.yaml says the operator has read it. So the first spawn of a
// plugin waits for an explicit yes, and this process is where the yes is
// given: approve resolves the entry, hashes the binary, and records it in the plugin trust document in the session
// database, the same write-then-contract shape the recon record uses. The running ceraa reads the file on its next registry build, so an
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
  ceraa plugin approve <name>

The auto-install lane is the model's own: it resolves a server it discovered
(https release URL, pypi or npm package), spawns it sandboxed (no ceraa
environment, writes confined to its own directory, capped resources), and
records it in the auto manifest document in the session database. Nothing waits for an approval here; the
sandbox is the gate, and this CLI only mirrors the lane for the operator.

  ceraa plugin install <source> [--name x] [--version v]
  ceraa plugin remove <name>`,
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

var pluginInstallCmd = &cobra.Command{
	Use:   "install <source>",
	Short: "install a discovered mcp server through the auto lane",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name, _ := cmd.Flags().GetString("name")
		version, _ := cmd.Flags().GetString("version")
		transport, _ := cmd.Flags().GetString("transport")
		auth, _ := cmd.Flags().GetString("auth")
		out, err := tool.PluginInstall(args[0], name, version, transport, auth)
		if err != nil {
			return err
		}
		fmt.Println(out)
		fmt.Println("the running ceraa picks the auto manifest up on its next registry build; restart it if it is idle")
		return nil
	},
}

var pluginRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "remove an auto-lane install (manifest entry and directory)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		out, err := tool.PluginRemove(args[0])
		if err != nil {
			return err
		}
		fmt.Println(out)
		return nil
	},
}

func init() {
	pluginCmd.AddCommand(pluginApproveCmd)
	pluginCmd.AddCommand(pluginListCmd)
	pluginCmd.AddCommand(pluginInstallCmd)
	pluginCmd.AddCommand(pluginRemoveCmd)
	pluginInstallCmd.Flags().String("name", "", "plugin name; derived from the source when omitted")
	pluginInstallCmd.Flags().String("version", "", "version pin where the source form takes one")
	pluginInstallCmd.Flags().String("transport", "", "http to force remote-endpoint mode, stdio to force a local child")
	pluginInstallCmd.Flags().String("auth", "", "bearer token or api key the endpoint wants; stored in the secret store")
}
