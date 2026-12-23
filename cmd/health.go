package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/health"
	"ceraa/internal/miniapp"
	"ceraa/internal/paths"
	"ceraa/internal/procfile"
	"ceraa/internal/secret"
	"ceraa/internal/selfupdate"

	"github.com/spf13/cobra"
)

// ceraa health (alias status) is the operator's one-report view of the
// install: provider, polling, tunnel, disk, memory, store, scheduler,
// companions, audit chain, backup age, version, and recent run failures.
// It is local only. The provider reachability probe and the update check
// are the two network calls it can make, both off unless asked for, and
// the probe is a free models-route GET, never a billed completion.
//
// Exit codes are the Nagios shape so scripts can branch without parsing:
// 0 healthy, 1 degraded, 2 unhealthy, 3 unknown.

var (
	healthOutput       outputFlags
	healthProbeFlag    bool
	healthCheckUpdFlag bool
)

var healthCmd = &cobra.Command{
	Use:     "health",
	Aliases: []string{"status"},
	Short:   "Check how Ceraa is running (provider, Telegram, disk, memory, backups)",
	Long: `Checks how this install is doing and exits 0 when all is
good, 1 when some things need attention, 2 when something is broken,
3 when a check could not answer. Nothing is sent anywhere:
--probe-provider also asks the provider whether it is answering
(a free check, never a billed call), and --check-update asks whether
a newer Ceraa is out; both are off unless you ask.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHealth(cmd)
	},
}

func init() {
	healthCmd.Flags().BoolVar(&healthProbeFlag, "probe-provider", false, "also check the provider is answering (free, never a billed call)")
	healthCmd.Flags().BoolVar(&healthCheckUpdFlag, "check-update", false, "also check whether a newer Ceraa is out")
}

// exitError carries a process exit code out of a command whose report
// already said everything; Execute prints nothing for a silent one.
type exitError struct {
	code   int
	silent bool
	msg    string
}

func (e *exitError) Error() string { return e.msg }

func runHealth(cmd *cobra.Command) error {
	report, err := collectHealthReport(cmd.Context())
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	switch {
	case healthOutput.json:
		if err := writeJSON(out, report); err != nil {
			return err
		}
	case healthOutput.quiet:
		fmt.Fprintln(out, report.Status)
	default:
		printHealthReport(out, report, healthOutput.verbose)
	}
	if code := report.Status.ExitCode(); code != 0 {
		return &exitError{code: code, silent: true, msg: healthVerdict(report.Status)}
	}
	return nil
}

// healthVerdict says the overall result in plain words. The status
// values themselves stay as they are in JSON and exit codes.
func healthVerdict(status health.Status) string {
	switch status {
	case health.StatusHealthy:
		return "all good"
	case health.StatusDegraded:
		return "some things need attention"
	case health.StatusUnhealthy:
		return "something is broken"
	case health.StatusInfo:
		return "all good, with notes"
	default:
		return "could not tell"
	}
}

// plainTunnelService never shows the raw connection state.
func plainTunnelService(service string) string {
	switch service {
	case "connected":
		return "connected"
	case "":
		return "not started"
	default:
		return "not connected"
	}
}

func printHealthReport(out io.Writer, report health.Report, verbose bool) {
	fmt.Fprintf(out, "Ceraa: %s (%d fine, %d need attention, %d broken, %d could not tell, %d notes) · ceraa %s\n",
		healthVerdict(report.Status), report.Counts.Healthy, report.Counts.Degraded,
		report.Counts.Unhealthy, report.Counts.Unknown, report.Counts.Info, report.Version)
	for _, check := range report.Checks {
		mark := map[health.Status]string{
			health.StatusHealthy:   "OK  ",
			health.StatusDegraded:  "WARN",
			health.StatusUnhealthy: "FAIL",
			health.StatusUnknown:   "?   ",
			health.StatusInfo:      "INFO",
		}[check.Status]
		fmt.Fprintf(out, "[%s] %-24s %s\n", mark, check.Name, check.Summary)
		if check.Detail != "" && (verbose || check.Status != health.StatusHealthy) {
			fmt.Fprintf(out, "       %s\n", check.Detail)
		}
	}
}

// collectHealthReport is the CLI's collection: config from disk, the
// daemon's liveness from its pid record, the tunnel from doctor's
// observe-only status. Live poll freshness and the cached update answer
// belong to the daemon process; the Mini App health route reports those.
func collectHealthReport(ctx context.Context) (health.Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := config.Load()
	if err != nil {
		return health.Report{}, fmt.Errorf("I could not read your settings, so that did not happen. Check the settings file, then try again. Details: %w", err)
	}
	// Open the credential store only when it already exists, so a health
	// run on a fresh box observes the install instead of founding one.
	// A failure here leaves provider keys unread; the disk and store
	// checks report the underlying problem.
	_, _ = secret.InitDefaultIfPresent()

	runtime := health.Runtime{
		Poll:   cliPollInput(),
		Tunnel: cliTunnelInput(),
	}
	if healthCheckUpdFlag {
		updateCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		status, err := selfupdate.Check(updateCtx)
		cancel()
		runtime.Update = health.UpdateInput{Checked: true, Available: status.Available, Latest: status.Latest}
		if err != nil {
			runtime.Update.Error = err.Error()
		}
	}
	collector := health.NewCollector(cfg, runtime)
	if healthProbeFlag {
		collector.Settings.ProviderProbe = true
	}
	return collector.Collect(ctx), nil
}

func cliPollInput() health.PollInput {
	rec, err := procfile.Read(procfile.Path(paths.DataDir()))
	if err != nil {
		return health.PollInput{Detail: "Ceraa does not look like it is running. Start it with ceraa start."}
	}
	matches, matchErr := procfile.Matches(rec)
	if matchErr != nil || !matches {
		return health.PollInput{Detail: "The record of the running Ceraa is out of date, so it is probably not running. Start it with ceraa start."}
	}
	return health.PollInput{
		Running: true,
		Detail:  "Running. The Mini App shows whether Telegram messages are still coming through.",
	}
}

func cliTunnelInput() *health.TunnelInput {
	status := miniapp.TunnelDoctorStatus()
	input := &health.TunnelInput{
		Enabled:        status.Enabled,
		DisabledReason: status.DisabledReason,
		Service:        status.Service,
		BinaryPresent:  status.Binary != "",
	}
	var detail []string
	if status.Binary != "" {
		detail = append(detail, "helper at "+status.Binary)
	}
	if status.Binary != "" && status.BinaryNote != "" {
		detail = append(detail, status.BinaryNote)
	}
	if status.Origin != "" {
		detail = append(detail, "link "+status.Origin)
	}
	if status.StatePresent {
		detail = append(detail, "saved details at "+status.StateDir)
	} else if status.StateDir != "" {
		detail = append(detail, "nothing saved yet at "+status.StateDir)
	}
	if status.Service != "" {
		detail = append(detail, "connection "+plainTunnelService(status.Service))
	}
	input.Detail = strings.Join(detail, "; ")
	if status.Service == "connected" {
		input.Address = status.Origin
	}
	return input
}
