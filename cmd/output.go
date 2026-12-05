package cmd

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// outputFlags are the machine-friendly switches shared by the read commands.
//
// The text output stays the default and keeps its exact shape: these flags are
// additions for scripts, not a replacement. Precedence is fixed and documented
// here rather than per command, so every read command answers the same way:
// --json wins over --quiet, and --quiet wins over --verbose.
type outputFlags struct {
	json    bool
	quiet   bool
	verbose bool
}

// addOutputFlags registers the shared switches on a read command.
func addOutputFlags(cmd *cobra.Command, o *outputFlags) {
	cmd.Flags().BoolVar(&o.json, "json", false, "print structured JSON instead of text")
	cmd.Flags().BoolVar(&o.quiet, "quiet", false, "print only the essential values, one per line")
	cmd.Flags().BoolVar(&o.verbose, "verbose", false, "include extra detail such as file paths")
}

// writeJSON encodes v as indented JSON on out.
func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode JSON output: %w", err)
	}
	return nil
}

// readablePath quotes a path for a human sentence, or names the absence.
func readablePath(path string) string {
	if path == "" {
		return "(none)"
	}
	return path
}

// emitResult prints one write command's outcome in the requested view:
// --json as the value, --quiet as nothing, and otherwise the text line.
// Write commands share this so a script sees the same three choices on every
// mutation, exactly as it does on the read commands.
func emitResult(cmd *cobra.Command, o *outputFlags, text string, value any) error {
	if o.json {
		return writeJSON(cmd.OutOrStdout(), value)
	}
	if o.quiet {
		return nil
	}
	fmt.Fprintln(cmd.OutOrStdout(), text)
	return nil
}
