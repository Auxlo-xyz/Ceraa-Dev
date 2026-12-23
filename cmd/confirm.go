package cmd

// confirm.go guards the changes that cannot be undone by reading the output.
//
// The prompt is deliberately conservative: --yes proceeds, a terminal asks,
// and anything else (a pipe, a cron job, a script) is refused rather than
// guessed. A destructive command that silently assumed "yes" because stdin
// was empty is exactly the failure this prevents.

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

// mutationFlags is the pair every destructive command shares: --yes skips the
// prompt, --dry-run prints what would happen.
type mutationFlags struct {
	yes    bool
	dryRun bool
}

// addDryRun registers only --dry-run, for a change that is safe to perform
// but useful to preview (an install, a docs copy).
func (m *mutationFlags) addDryRun(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&m.dryRun, "dry-run", false, "print what would change without changing it")
}

// add registers both flags on a command.
func (m *mutationFlags) add(cmd *cobra.Command) {
	m.addDryRun(cmd)
	cmd.Flags().BoolVar(&m.yes, "yes", false, "do not ask for confirmation")
}

// confirm asks a yes/no question on the terminal. It returns nil for --yes,
// reads y/yes from an interactive stdin, and refuses a non-interactive run.
func (m *mutationFlags) confirm(cmd *cobra.Command, action string) error {
	if m.yes {
		return nil
	}
	in := cmd.InOrStdin()
	f, ok := in.(*os.File)
	if !ok || !isatty.IsTerminal(f.Fd()) {
		return fmt.Errorf("I did not %s, because nobody confirmed it. Pass --yes if you mean it.", action)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s [y/N] ", action)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return fmt.Errorf("Cancelled. Nothing was changed.")
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return fmt.Errorf("Cancelled. Nothing was changed.")
}
