package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/internal/agent"
	"ceraa/internal/build"
	"ceraa/internal/config"
	"ceraa/internal/featuredocs"
	"ceraa/internal/paths"
	"ceraa/internal/procfile"
	"ceraa/internal/telegram"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

// tuiFlag is the root's --tui: open the interactive terminal session. It is a
// flag rather than the bare command's default so `ceraa` keeps printing help
// (and never waits on input) when something runs it without a human.
var tuiFlag bool

// tuiSessionArgs rejects a prompt next to --tui: the flag opens the
// interactive session, and dropping the words silently would lose them.
func tuiSessionArgs(args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("--tui opens the interactive session and takes no prompt (got %q); drop it, or run `ceraa chat`", strings.Join(args, " "))
}

var root = &cobra.Command{
	Use:   "ceraa [prompt]",
	Short: "Ceraa - coding harness",
	// Execute prints every failure once through formatError, and decides
	// whether it was usage or runtime; cobra printing its own error and the
	// full usage block on every failure is how a one-line mistake became
	// twenty lines of help.
	SilenceErrors: true,
	// Agent shells carry a scoped capability, not operator authority:
	// the guard refuses admin commands from them before any RunE.
	PersistentPreRunE: guardAgentCLI,
	SilenceUsage:      true,
	// Without this, cobra's default for a command that has subcommands rejects
	// any first argument that is not a subcommand name, so the documented
	// `ceraa "do something"` failed with `unknown command "do something"`. A known
	// subcommand still wins, so `ceraa start` and `ceraa doctor` are unaffected.
	Args: cobra.ArbitraryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if tuiFlag {
			if err := tuiSessionArgs(args); err != nil {
				return err
			}
			return runChat("")
		}
		if len(args) == 0 {
			// No bot token means the install cannot do anything yet, so on a
			// terminal the wizard runs instead of printing a command list. It
			// only auto-runs when someone can answer: a script with no stdin
			// must never hang waiting for a token.
			if !hasBotToken() && isatty.IsTerminal(os.Stdin.Fd()) {
				if !configExists() {
					printWelcome(cmd.OutOrStdout())
				}
				return runSetup(os.Stdin, cmd.OutOrStdout())
			}
			if !configExists() {
				printWelcome(cmd.OutOrStdout())
				return nil
			}
			return cmd.Help()
		}
		// A near miss of a real subcommand is a typo, not a prompt. Without this,
		// `ceraa stopp` was sent to the model as a prompt and answered, spending a
		// real inference call on a one-word slip.
		if suggestion, ok := nearMiss(args[0], subcommandNames()); ok {
			return errNearMiss(args[0], suggestion)
		}
		return agent.Run(strings.Join(args, " "))
	},
}

// verCmd prints the version and the terms.
//
// The notice travels inside the binary on purpose. A licence file beside the
// executable does not travel: the single file is what gets copied, and a
// redistributor who never saw LICENSE cannot have been told. It is a string, so
// anyone determined can strip it -- it is not meant to be unremovable, it is meant
// to be evidence of what the terms were at the moment the copy was made.
var verCmd = &cobra.Command{
	Use: "version",
	Run: func(cmd *cobra.Command, args []string) {
		// Through cobra's writer, not fmt.Printf: cobra's own redirection then works,
		// which is what makes this assertable in a test and redirectable in a wrapper.
		fmt.Fprintf(cmd.OutOrStdout(), "ceraa %s\n\n%s\n%s\n", build.Version, build.Notice, build.LicenseURL)
	},
}

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the Ceraa Telegram service",
	RunE: func(cmd *cobra.Command, args []string) error {
		// A start while a daemon already holds the slot is a restart request:
		// the operator ran start to get a fresh boot, so signal the running
		// daemon to exec itself and wait, instead of refusing and leaving the
		// operator to discover that restart is a separate command.
		if _, running, err := liveDaemon(); err != nil {
			return err
		} else if running {
			return restartRunning()
		}
		// Serve session records to other processes on this machine: a CLI
		// reaches the daemon's store through this socket instead of opening
		// the faze database under the daemon's lock.
		serveCtx, serveStop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer serveStop()
		go func() {
			if serr := sessionstore.Serve(serveCtx); serr != nil {
				fmt.Fprintln(os.Stderr, "session socket:", serr)
			}
		}()
		if err := telegram.Run(); err != nil {
			return err
		}
		// /restart ends Run through the normal shutdown path, so every close
		// hook has already run by the time this is checked. Exec replaces the
		// process in place: same pid, same args, same environment, and the
		// pid file claim is re-taken by the new image.
		if telegram.RestartRequested() {
			return telegram.ExecSelf()
		}
		return nil
	},
}

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop a running Ceraa service",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runStop()
	},
}

var restartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Restart the running Ceraa service in place",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRestart()
	},
}

var setupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Configure Ceraa interactively",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSetup(os.Stdin, os.Stdout)
	},
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check configuration, provider, Telegram, workspace, and storage",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDoctor()
	},
}

var docsMutation mutationFlags
var docsOutput outputFlags

var docsCmd = &cobra.Command{
	Use:     "docs",
	Aliases: []string{"doc"},
	Short:   "Install bundled feature guidance",
	RunE: func(cmd *cobra.Command, args []string) error {
		path := featuredocs.DefaultDir()
		if docsMutation.dryRun {
			fmt.Fprintf(cmd.OutOrStdout(), "would install feature guides in %s\n", path)
			return nil
		}
		if err := featuredocs.Install(path); err != nil {
			return err
		}
		return emitResult(cmd, &docsOutput, "Feature guides installed in "+path, struct {
			Installed string `json:"installed"`
		}{path})
	},
}

// stopGrace is how long a stop waits for a SIGTERM to be honoured before it
// escalates. Long enough for the poll loop to notice a cancelled context and run
// its deferred teardown, short enough that a wedged daemon is not a long wait.
const stopGrace = 8 * time.Second

// liveDaemonPath reads the daemon slot at path and reports whether a live
// daemon holds it. A record whose process is gone is stale and is cleared in
// place, so the caller neither blocks on nor signals a slot nobody holds.
func liveDaemonPath(path string) (procfile.Record, bool, error) {
	rec, err := procfile.Read(path)
	if os.IsNotExist(err) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, fmt.Errorf("read pid file: %w", err)
	}
	matches, matchErr := procfile.Matches(rec)
	if matchErr != nil || !matches {
		if rmErr := procfile.Remove(path); rmErr != nil {
			return rec, false, rmErr
		}
		fmt.Printf("Ceraa is not running; cleared stale pid file for %d.\n", rec.PID)
		return rec, false, nil
	}
	return rec, true, nil
}

// liveDaemon and restartRunning are variables so a test can drive the
// start-while-running branch without a real daemon on the machine.
var (
	liveDaemon     = func() (procfile.Record, bool, error) { return liveDaemonPath(procfile.Path(paths.DataDir())) }
	restartRunning = runRestart
)

func runStop() error {
	path := procfile.Path(paths.DataDir())
	rec, running, err := liveDaemonPath(path)
	if err != nil {
		return err
	}
	if !running {
		fmt.Println("Ceraa is not running (no pid file).")
		return nil
	}
	outcome, termErr := procfile.Terminate(rec, stopGrace)
	switch outcome {
	case procfile.AlreadyGone:
		procfile.Remove(path)
		fmt.Println("Ceraa exited before the signal landed.")
	case procfile.StoppedCleanly:
		procfile.Remove(path)
		successf(os.Stdout, "Ceraa stopped (pid %d, SIGTERM).", rec.PID)
	case procfile.StoppedKilled:
		procfile.Remove(path)
		warnf(os.Stdout, "Ceraa did not exit within %s; killed (pid %d).", stopGrace, rec.PID)
	}
	return termErr
}

// restartWait is how long `ceraa restart` waits for the daemon to come back
// before it stops waiting and says so. Long enough for the poll loop to
// notice the shutdown, run its deferred teardown and exec a new image;
// the long poll is the worst-case latency, and it is interruptible.
const restartWait = 30 * time.Second

// runRestart signals the running daemon to restart itself rather than
// stopping and starting it. The signal funnels into the same arm-and-exec
// path /restart uses, so there is one shutdown sequence, not two. An exec
// keeps the daemon's own environment, which a stop followed by a start from
// this shell would not: the caller may not even hold the daemon's env file.
func runRestart() error {
	path := procfile.Path(paths.DataDir())
	rec, running, err := liveDaemonPath(path)
	if err != nil {
		return err
	}
	if !running {
		fmt.Println("Ceraa is not running (no pid file). Start it with ceraa start.")
		return nil
	}
	mark, markErr := os.Stat(path)
	if markErr != nil {
		return fmt.Errorf("stat pid file: %w", markErr)
	}
	if err := syscall.Kill(rec.PID, syscall.SIGUSR1); err != nil {
		return fmt.Errorf("signal daemon (pid %d): %w", rec.PID, err)
	}
	fmt.Printf("Restart signalled (pid %d); waiting for it to come back...\n", rec.PID)
	if err := waitForPidRewrite(path, mark.ModTime(), restartWait); err != nil {
		alive, _, _ := procfile.Probe(rec.PID)
		if !alive {
			return fmt.Errorf("daemon exited without restarting; start it with ceraa start")
		}
		// What is observable from here is only that the restart did not complete
		// in time. Whether the daemon ignored the signal or is still shutting
		// down cannot be told apart from the outside: the pid file is only
		// removed in the final deferred cleanup, so it is still there with its
		// old timestamp while a shutdown is in progress, and the process is still
		// alive. Those two facts were once reported as "the signal was ignored",
		// which sent the reader looking for a binary too old to support restart
		// while the daemon was in fact obeying and simply slow - a run in flight,
		// browsers closing, the long poll unwinding.
		//
		// So the log carries the answer rather than the error. The daemon logs
		// "Shutdown requested" the moment it acts on the signal, so that line is
		// what distinguishes the two cases, and guessing here would only replace
		// one wrong diagnosis with a more confident one.
		return fmt.Errorf("daemon did not restart within %s (pid %d is alive); it may still be shutting down - check the log for \"Shutdown requested\", or run ceraa stop and ceraa start", restartWait, rec.PID)
	}
	// The exec keeps the process, so the record must still match: a pid file
	// that changed hands mid-restart belongs to someone else now.
	if matches, matchErr := procfile.Matches(rec); matchErr != nil || !matches {
		return fmt.Errorf("pid file changed hands during restart; check what holds it before starting anything")
	}
	successf(os.Stdout, "Ceraa restarted (pid %d).", rec.PID)
	return nil
}

// waitForPidRewrite waits until path exists with a modification time after
// since. The old image removes the pid file in its shutdown defer and the new
// image writes it on claim, so a newer file is the restart completing.
func waitForPidRewrite(path string, since time.Time, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(path); err == nil && fi.ModTime().After(since) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("no new pid file within %s", timeout)
}

// configRow is the resolved configuration in machine-readable form. Secrets
// stay masked exactly as they are in the text output.
type configRow struct {
	ProviderURL string `json:"provider_url"`
	Model       string `json:"model"`
	APIKey      string `json:"api_key"`
	Profile     string `json:"profile,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
	Telegram    string `json:"telegram"`
	UserID      int64  `json:"user_id"`
	SessionFile string `json:"session_file"`
	Workspace   string `json:"workspace"`
}

var configOutput outputFlags

var configCmd = &cobra.Command{
	Use:     "config",
	Aliases: []string{"cfg"},
	Short:   "Show resolved configuration",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		// Report the provider that would actually be used, not the base block.
		// Reading cfg.LLM directly reported an empty provider for an install whose
		// provider had been chosen from the Telegram menu, so this command said
		// "no provider" while a session was demonstrably running on one.
		active := cfg.ActiveLLM()
		runtimeProvider := ""
		if state, err := config.LoadRuntimeState(); err == nil {
			runtimeProvider = state.Provider
		}
		out := cmd.OutOrStdout()
		row := configRow{
			ProviderURL: active.URL,
			Model:       active.Model,
			APIKey:      maskKey(active.APIKey),
			Profile:     cfg.ActiveProvider,
			Runtime:     runtimeProvider,
			Telegram:    maskToken(config.Secret(cfg.Telegram.BotToken)),
			UserID:      cfg.Telegram.AllowedUserID,
			SessionFile: cfg.SessionFile,
			Workspace:   cfg.WorkspaceRootPath(),
		}
		if configOutput.json {
			return writeJSON(out, row)
		}
		if configOutput.quiet {
			for _, kv := range [][2]string{
				{"provider_url", row.ProviderURL},
				{"model", row.Model},
				{"api_key", row.APIKey},
				{"profile", row.Profile},
				{"runtime", row.Runtime},
				{"telegram", row.Telegram},
				{"user_id", fmt.Sprint(row.UserID)},
				{"session_file", row.SessionFile},
				{"workspace", row.Workspace},
			} {
				fmt.Fprintf(out, "%s=%s\n", kv[0], kv[1])
			}
			return nil
		}
		if configOutput.verbose {
			fmt.Fprintf(out, "Config:       %s\n", paths.ConfigFile())
		}
		if active.URL == "" {
			fmt.Println("Provider URL: (none configured)")
		} else {
			fmt.Printf("Provider URL: %s\n", active.URL)
		}
		fmt.Printf("Model:        %s\n", active.Model)
		fmt.Printf("API Key:      %s\n", maskKey(active.APIKey))
		if id := cfg.ActiveProvider; id != "" {
			fmt.Printf("Profile:      %s\n", id)
		}
		if runtimeProvider != "" {
			fmt.Printf("Runtime:      %s (set from the Telegram menu)\n", runtimeProvider)
		}
		fmt.Printf("Telegram:     %s\n", maskToken(config.Secret(cfg.Telegram.BotToken)))
		fmt.Printf("User ID:      %d\n", cfg.Telegram.AllowedUserID)
		fmt.Printf("Session File: %s\n", cfg.SessionFile)
		fmt.Printf("Workspace:    %s\n", cfg.WorkspaceRootPath())
		return nil
	},
}

var configInitCmd = &cobra.Command{
	Use:   "config-init",
	Short: "Write a sample config file, refusing to overwrite an existing one",
	RunE: func(cmd *cobra.Command, args []string) error {
		// No workspace_root key. The sample used to carry the literal string
		// "/absolute/path/to/ceraa/workspace", which is a placeholder for a human to
		// replace, not a path: it was written as a real setting and then read back
		// as one, so the install pointed its workspace at a directory that does not
		// exist. Omitting the key leaves the resolved default in place, which is
		// what a fresh install wants anyway.
		sample := fmt.Sprintf(`{
  "llm": {
    "url": "",
    "model": "",
    "api_key": ""
  },
  "telegram": {
    "bot_token": "",
    "allowed_user_id": 0
  },
  "session_file": %q
}
`, paths.SessionDir())
		dir := paths.DataDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		path := filepath.Join(dir, "config.json")
		// Refuse to clobber. A sample file is only useful before there is a real
		// one, and overwriting a live config destroys the provider, the workspace
		// and the session settings with no confirmation and no backup.
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("refusing to overwrite the existing config at %s; edit it, or move it aside first", path)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("check for an existing config: %w", err)
		}
		if err := os.WriteFile(path, []byte(sample), 0o600); err != nil {
			return err
		}
		fmt.Printf("Config written to %s\n", path)
		return nil
	},
}

func maskKey(s string) string {
	if len(s) <= 4 {
		return "***"
	}
	return s[:4] + "..."
}

func maskToken(s string) string {
	if len(s) <= 4 {
		return "not set"
	}
	return "set"
}

// registerSubcommands attaches the built-in subcommands to root.
//
// It is separate from Execute so the wiring is testable: registering inside
// Execute meant the subcommands did not exist until the binary ran, so nothing
// could assert that they still resolve.
//
// It is idempotent because tests call it once per test, and cobra appends
// rather than replaces: a second call used to register every subcommand twice,
// so help listed two asks and two chats.
var subcommandsRegistered bool

func registerSubcommands() {
	if subcommandsRegistered {
		return
	}
	subcommandsRegistered = true
	useWrappedHelp(root)
	root.SetFlagErrorFunc(suggestFlag)
	root.PersistentFlags().BoolVar(&noColorFlag, "no-color", false, "disable colour output")
	root.PersistentFlags().StringVar(&colorFlag, "color", "auto", "colour output: auto, always, never")
	root.Flags().BoolVar(&tuiFlag, "tui", false, "open the interactive terminal session")
	attach := func(command *cobra.Command) {
		root.AddCommand(command)
		useWrappedHelp(command)
		recordSubcommand(command)
	}
	attach(verCmd)
	attach(startCmd)
	attach(stopCmd)
	attach(restartCmd)
	attach(setupCmd)
	attach(doctorCmd)
	attach(healthCmd)
	addOutputFlags(healthCmd, &healthOutput)
	recordSubcommandName("status")
	attach(docsCmd)
	docsMutation.addDryRun(docsCmd)
	addOutputFlags(docsCmd, &docsOutput)
	addOutputFlags(configCmd, &configOutput)
	attach(configCmd)
	attach(configInitCmd)
	attach(updateCmd)
	attach(sessionsCmd)
	attach(mcpCmd)
	attach(memigrateCmd)
	attach(memoryCmd)
	attach(secretCmd)
	attach(auditCmd)
	attach(approvalsCmd)
	attach(backupCmd)
	attach(agentsCmd)
	attach(contextPackCmd)
	attach(metricsCmd)
	attach(rhythmCmd)
	addOutputFlags(metricsListCmd, &metricsOutput)
	addOutputFlags(metricsReportCmd, &metricsOutput)
	addOutputFlags(rhythmCmd, &metricsOutput)
	addOutputFlags(contextPackListCmd, &contextPackListOutput)
	addOutputFlags(contextPackShowCmd, &contextPackListOutput)
	addOutputFlags(contextPackMatchCmd, &contextPackListOutput)
	attach(undoCmd)
	attach(quickstartCmd)
	applySubcommandSuggestions(root)
	applyExamples(root)
	// Register help and completion explicitly rather than leaving them to
	// Execute: then they are part of the command tree everywhere (help,
	// tests, the examples map, and the near-miss list) instead of
	// appearing only in a real run.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	recordSubcommandName("help")
	recordSubcommandName("completion")
}

func Execute() {
	registerSubcommands()
	if err := root.Execute(); err != nil {
		var coded *exitError
		if !(errors.As(err, &coded) && coded.silent) {
			fmt.Fprintln(os.Stderr, colorizeError(os.Stderr, formatError(err)))
		}
		os.Exit(exitCodeFor(err))
	}
}

// formatError is the one-line shape every failure prints: what failed, and
// where to look next when the failure was usage rather than runtime.
func formatError(err error) string {
	line := "Error: " + strings.TrimSpace(err.Error())
	if isUsageError(err) {
		line += "\nRun 'ceraa --help' for usage."
	}
	return line
}

// exitCodeFor keeps the failure kinds apart: a command that carries its
// own code (health's 0/1/2/3) wins, then 2 for a command that was typed
// wrong, 1 for one that ran and failed.
func exitCodeFor(err error) int {
	var coded *exitError
	if errors.As(err, &coded) {
		return coded.code
	}
	if isUsageError(err) {
		return 2
	}
	return 1
}

// isUsageError reports whether the failure is about how the command was
// invoked rather than what it did.
func isUsageError(err error) bool {
	message := err.Error()
	for _, marker := range []string{
		"unknown flag", "unknown shorthand flag", "unknown command",
		"flag needs an argument", "accepts ", "requires at least",
		"invalid argument",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}
