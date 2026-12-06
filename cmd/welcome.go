package cmd

// welcome.go is the first-run path: a bare `ceraa` with no configuration
// explains what the tool is and names the first command, instead of printing
// the full command list. Once a config exists, the same bare invocation goes
// back to help.

import (
	"fmt"
	"io"
	"os"
	"strings"

	"ceraa/internal/config"
	"ceraa/internal/paths"

	"github.com/spf13/cobra"
)

// configExists reports whether this install has been set up at all. Defaults
// are not configuration: only the file on disk says a human made choices.
func configExists() bool {
	_, err := os.Stat(paths.ConfigFile())
	return err == nil
}

// printWelcome is the one-screen introduction for a fresh install.
func printWelcome(w io.Writer) {
	fmt.Fprintln(w, "Welcome to Ceraa.")
	fmt.Fprintln(w, "Ceraa is a coding harness: it runs an agent in your terminal and over Telegram.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "No configuration yet. Start with:")
	fmt.Fprintln(w, "  ceraa setup     ask for your Telegram bot token")
	fmt.Fprintln(w, "  ceraa doctor    check what is configured")
	fmt.Fprintln(w, "  ceraa start     run the service")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run 'ceraa --help' for every command.")
}

// quickstartCmd answers "what now?" for a fresh, half-configured, or running
// install with one concrete next step.
var quickstartCmd = &cobra.Command{
	Use:   "quickstart",
	Short: "Show the next step for this install",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		if !configExists() {
			fmt.Fprintln(out, "No configuration yet. Run:")
			fmt.Fprintln(out, "  ceraa setup")
			return nil
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		active := cfg.ActiveLLM()
		if active.URL == "" || active.Model == "" || active.APIKey == "" {
			fmt.Fprintln(out, "Telegram is configured, but no provider is chosen yet.")
			fmt.Fprintln(out, "Start the service and pick one in Telegram onboarding:")
			fmt.Fprintln(out, "  ceraa start")
			return nil
		}
		if _, err := os.Stat(paths.SocketPath()); err != nil {
			fmt.Fprintln(out, "Configuration looks complete. Start the service:")
			fmt.Fprintln(out, "  ceraa start")
			return nil
		}
		fmt.Fprintln(out, "Ceraa is configured and running. Try:")
		fmt.Fprintln(out, "  ceraa \"summarise this repo\"")
		fmt.Fprintln(out, "  ceraa --tui")
		return nil
	},
}

// hasBotToken reports whether a Telegram bot token is already available, from
// the environment or the persisted config. Setup only needs to run when none
// is: asking again for something already configured is noise.
func hasBotToken() bool {
	if strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")) != "" {
		return true
	}
	cfg, err := config.LoadPersisted()
	return err == nil && strings.TrimSpace(cfg.Telegram.BotToken) != ""
}
