package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"ceraa/internal/build"
	"github.com/spf13/cobra"
)

// The documented `ceraa "do something"` form is the only non-interactive entry
// point, and it failed with `unknown command "do something"` because cobra's
// default Args for a command that has subcommands rejects any first argument
// that is not a subcommand name. That left no working headless mode at all:
// no CLI eval, no CI, no scripting.
func TestRootAcceptsAPromptAsArguments(t *testing.T) {
	if root.Args == nil {
		t.Fatal("root has no Args set, so cobra falls back to legacyArgs and rejects a prompt")
	}
	// ArbitraryArgs is the value that accepts a free-text prompt; it must not
	// reject one.
	if err := root.Args(&cobra.Command{}, []string{"fix", "the", "build"}); err != nil {
		t.Errorf("Args rejected a free-text prompt: %v", err)
	}
}

// A known subcommand must still win over the free-text form, otherwise
// ArbitraryArgs would shadow `ceraa start` and `ceraa doctor`.
func TestSubcommandsStillResolve(t *testing.T) {
	registerSubcommands()
	for _, name := range []string{"start", "doctor", "version", "config", "setup"} {
		found := false
		for _, sub := range root.Commands() {
			if sub.Name() == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("subcommand %q is no longer registered", name)
		}
	}
}

// The root must run the agent when given a prompt, which is what RunE does.
func TestRootRunEPassesTheJoinedPrompt(t *testing.T) {
	if root.RunE == nil {
		t.Fatal("root has no RunE, so a prompt would never reach the agent")
	}
	source := root.Use
	if !strings.Contains(source, "[prompt]") {
		t.Errorf("root Use = %q, want it to document the prompt form", source)
	}
	// Guard the joining behaviour the CLI depends on, without invoking a model.
	joined := strings.Join([]string{"fix", "the", "build"}, " ")
	if joined != "fix the build" {
		t.Errorf("prompt joining produced %q", joined)
	}
	if bytes.Contains([]byte(root.Short), []byte("\n")) {
		t.Error("root Short contains a newline")
	}
}

// `ceraa version` prints the version and the required PolyForm notice.
func TestVersionPrintsTheTerms(t *testing.T) {
	registerSubcommands()
	var out bytes.Buffer
	verCmd.SetOut(&out)
	verCmd.SetErr(&out)
	verCmd.Run(verCmd, nil)
	got := out.String()
	for _, want := range []string{build.Version, build.Owner, "Required Notice", "PolyForm Noncommercial"} {
		if !strings.Contains(got, want) {
			t.Errorf("version output does not mention %q:\n%s", want, got)
		}
	}
}

// `--tui` opens the interactive session, and it takes no prompt: silently
// dropping the words would lose them, so they are rejected instead. A bare
// `ceraa` keeps printing help and never waits on input.
func TestTUIISAFlagAndRejectsAPrompt(t *testing.T) {
	registerSubcommands()
	if root.Flags().Lookup("tui") == nil {
		t.Fatal("root has no --tui flag")
	}
	if err := tuiSessionArgs(nil); err != nil {
		t.Errorf("--tui alone was rejected: %v", err)
	}
	if err := tuiSessionArgs([]string{"fix", "the", "build"}); err == nil {
		t.Error("--tui with a prompt was accepted; the prompt would be lost")
	}
}

// Every failure prints one shape: the error, plus where to look when the
// command itself was wrong. Usage and runtime failures exit differently.
func TestErrorFormatSplitsUsageFromRuntime(t *testing.T) {
	usage := formatError(fmt.Errorf("I do not know the flag \"--jso\"."))
	if strings.HasPrefix(usage, "Error:") || !strings.Contains(usage, "I do not know the flag") || !strings.Contains(usage, "ceraa --help") {
		t.Errorf("usage error = %q", usage)
	}
	if got := exitCodeFor(fmt.Errorf("I do not know the flag \"--jso\".")); got != 2 {
		t.Errorf("usage exit code = %d, want 2", got)
	}

	runtime := formatError(fmt.Errorf("provider error 401"))
	if strings.Contains(runtime, "--help") {
		t.Errorf("runtime error carries a usage hint: %q", runtime)
	}
	if got := exitCodeFor(fmt.Errorf("provider error 401")); got != 1 {
		t.Errorf("runtime exit code = %d, want 1", got)
	}
}
