package cmd

import (
	"fmt"
	"strings"

	"ceraa/internal/tui"
	"github.com/spf13/cobra"
)

// helpWidth is the width help text is laid out at: the terminal's, or 80 when
// the output is piped somewhere with no window to measure.
func helpWidth() int {
	if w := tui.Plain().Width(); w >= 20 {
		return w
	}
	return 80
}

// renderHelp lays a command's help out at width so no line is left for the
// terminal to finish.
//
// Cobra's default template pads the command names and prints every description
// verbatim, which is fine until the description runs past the edge. A terminal
// does not wrap prose, it cuts cells: whatever passes column forty ends up on
// the next row starting at column zero, in the middle of a word. On a phone
// that turned "in the terminal" into "termi" and "nal", which reads as a broken
// build rather than a narrow screen. Every section here is wrapped first, so
// what the terminal receives already ends where the terminal ends.
func renderHelp(cmd *cobra.Command, width int) string {
	if width < 20 {
		width = 20
	}
	var b strings.Builder
	if short := strings.TrimSpace(cmd.Short); short != "" {
		for _, l := range tui.WrapText(short, width) {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("Usage:\n")
	for _, l := range tui.WrapText(strings.TrimSpace(cmd.UseLine()), width-2) {
		b.WriteString("  " + l + "\n")
	}
	if cmd.HasAvailableSubCommands() {
		b.WriteString("  " + cmd.CommandPath() + " [command]\n")
	}
	if cmds := availableHelpCommands(cmd); len(cmds) > 0 {
		b.WriteString("\nAvailable Commands:\n")
		pad := 0
		for _, c := range cmds {
			if n := len(c.Name()); n > pad {
				pad = n
			}
		}
		pad += 2
		for _, c := range cmds {
			for _, l := range helpCommandRow(c.Name(), c.Short, pad, width) {
				b.WriteString(l + "\n")
			}
		}
	}
	if long := strings.TrimSpace(cmd.Long); long != "" {
		b.WriteString("\n")
		// Line breaks are kept, not reflowed: a Long carries its own tables,
		// and reflowing one would trade the terminal's mid-word cut for ours.
		// Only lines longer than the width are touched, and only at spaces.
		for _, l := range tui.WrapText(long, width) {
			b.WriteString(l + "\n")
		}
	}
	if examples := strings.TrimSpace(cmd.Example); examples != "" {
		b.WriteString("\nExamples:\n")
		for _, line := range strings.Split(examples, "\n") {
			for _, l := range tui.WrapText(line, width-2) {
				b.WriteString("  " + l + "\n")
			}
		}
	}
	if cmd.HasAvailableLocalFlags() {
		b.WriteString("\nFlags:\n")
		b.WriteString(strings.TrimRight(cmd.LocalFlags().FlagUsagesWrapped(width), "\n") + "\n")
	}
	if cmd.HasAvailableSubCommands() {
		b.WriteString("\n")
		footer := fmt.Sprintf("Use %q for more information about a command.", cmd.CommandPath()+" [command] --help")
		for _, l := range tui.WrapText(footer, width) {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}

// availableHelpCommands is the same list cobra's default template shows: every
// command that is not hidden or deprecated, in cobra's sorted order.
func availableHelpCommands(cmd *cobra.Command) []*cobra.Command {
	var out []*cobra.Command
	for _, c := range cmd.Commands() {
		if c.IsAvailableCommand() {
			out = append(out, c)
		}
	}
	return out
}

// helpCommandRow renders one row of the command table: the name padded into its
// column and the description wrapped beside it, hanging under its own start
// column rather than the row's.
//
// When the names leave fewer than a dozen cells for the description, honesty
// beats alignment and the description goes underneath on its own lines. Squeezing
// it beside the name would wrap every other word and read worse than the break.
func helpCommandRow(name, short string, pad, width int) []string {
	head := "  " + name
	if strings.TrimSpace(short) == "" {
		return []string{head}
	}
	col := 2 + pad
	if width-col < 12 {
		out := []string{head}
		for _, l := range tui.WrapText(short, width-4) {
			out = append(out, "    "+l)
		}
		return out
	}
	head += strings.Repeat(" ", col-len(head))
	lines := tui.WrapText(short, width-col)
	out := []string{head + lines[0]}
	hang := strings.Repeat(" ", col)
	for _, l := range lines[1:] {
		out = append(out, hang+l)
	}
	return out
}

// useWrappedHelp points a command at the width-aware renderer. The width is read
// when help is asked for, not when the command is registered, so a resized
// terminal is measured fresh.
func useWrappedHelp(cmd *cobra.Command) {
	cmd.SetHelpFunc(func(c *cobra.Command, _ []string) {
		fmt.Fprint(c.OutOrStdout(), renderHelp(c, helpWidth()))
	})
}

// commandExamples is what each command shows under Examples in --help, keyed
// by command path. It lives here rather than in each definition so the whole
// set reads as one document and keeps the same voice.
var commandExamples = map[string]string{
	"ceraa":                 "ceraa \"summarise this repo\"\nceraa --tui\nceraa start",
	"ceraa ask":             "ceraa ask \"explain this stack trace\"\ngit diff | ceraa ask \"review this diff\"",
	"ceraa chat":            "ceraa chat\nceraa chat --session cli-1234",
	"ceraa start":           "ceraa start",
	"ceraa stop":            "ceraa stop",
	"ceraa restart":         "ceraa restart",
	"ceraa setup":           "ceraa setup",
	"ceraa doctor":          "ceraa doctor",
	"ceraa health":          "ceraa health\nceraa health --json\nceraa status --probe-provider",
	"ceraa docs":            "ceraa docs",
	"ceraa config":          "ceraa config\nceraa config --json\nceraa config --quiet",
	"ceraa config-init":     "ceraa config-init",
	"ceraa update":          "ceraa update --check\nceraa update",
	"ceraa version":         "ceraa version",
	"ceraa memigrate":       "ceraa memigrate",
	"ceraa sessions":        "ceraa sessions\nceraa sessions <session-id>\nceraa sessions --json",
	"ceraa sessions export": "ceraa sessions export <session-id> --out backup.tar.gz\nceraa sessions export --current --json",
	"ceraa sessions import": "ceraa sessions import backup.tar.gz --dry-run\nceraa sessions import backup.tar.gz --force --yes",
	"ceraa secret":          "printf '%s' \"$TOKEN\" | ceraa secret put openai\nceraa secret list --quiet",
	"ceraa secret put":      "printf '%s' \"$TOKEN\" | ceraa secret put openai",
	"ceraa secret list":     "ceraa secret list\nceraa secret list --json",
	"ceraa secret delete":   "ceraa secret delete openai",
	"ceraa secret migrate":  "ceraa secret migrate",
	"ceraa mcp":             "ceraa mcp list\nceraa mcp approve my-server",
	"ceraa mcp list":        "ceraa mcp list\nceraa mcp list --json",
	"ceraa mcp approve":     "ceraa mcp approve my-server",
	"ceraa mcp install":     "ceraa mcp install pypi:some-mcp --name mine",
	"ceraa mcp remove":      "ceraa mcp remove mine",
	"ceraa undo":            "ceraa undo\nceraa undo --list",
	"ceraa audit":           "ceraa audit\nceraa audit export --format csv --out audit.csv\nceraa audit verify",
	"ceraa audit list":      "ceraa audit list --limit 20\nceraa audit list --type tool.completed --json",
	"ceraa audit export":    "ceraa audit export --out audit.jsonl\nceraa audit export --format csv --scope owner",
	"ceraa audit verify":    "ceraa audit verify",
	"ceraa approvals":       "ceraa approvals\nceraa approvals show apr_0123abcd\nceraa approvals export --format csv",
	"ceraa backup":          "ceraa backup create\nceraa backup list\nceraa backup verify <file>\nceraa backup restore <file> --dry-run",
	"ceraa backup create":   "ceraa backup create\nceraa backup create ~/ceraa-backup.ceraabak",
	"ceraa backup restore":  "ceraa backup restore <file> --dry-run\nceraa backup restore <file>",
	"ceraa agents":          "ceraa agents list\nceraa agents create ops --name \"Ops Lead\" --role \"Watches operations\"\nceraa agents handoffs",
	"ceraa agents create":   "ceraa agents create ops --name \"Ops Lead\" --role \"Watches operations\" --profile draft",
	"ceraa agents handoff":  "ceraa agents handoff ops sales \"Two leads need drafts\"",
	"ceraa agents relay":    "ceraa agents relay\nceraa agents relay --json",
	"ceraa metrics":         "ceraa metrics list\nceraa metrics add --name Revenue --value 1250 --unit USD --period 2026-W51 --source-kind file --source-ref books/dec.csv --computed-by spreadsheet\nceraa metrics report --expect Revenue,Churn",
	"ceraa rhythm":          "ceraa rhythm\nceraa rhythm preview --enable morning,evening --timezone Europe/Berlin\nceraa rhythm apply --enable morning,evening --timezone America/Toronto --confirm\nceraa rhythm draft morning",
	"ceraa quickstart":      "ceraa quickstart",
	"ceraa completion":      "ceraa completion bash > ~/.bash_completion.d/ceraa\nceraa completion zsh > \"${fpath[1]}/_ceraa\"",
}

// applyExamples fills Example on every command that has one, recursively.
// A command that set its own Example keeps it.
func applyExamples(c *cobra.Command) {
	if example, ok := commandExamples[c.CommandPath()]; ok && c.Example == "" {
		c.Example = example
	}
	for _, sub := range c.Commands() {
		applyExamples(sub)
	}
}
