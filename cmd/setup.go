package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/envs"
	"ceraa/internal/health"
	"ceraa/internal/httppool"
	"ceraa/internal/memrie"
	"ceraa/internal/paths"
	"ceraa/internal/provision"
	"ceraa/internal/secret"
)

type doctorCheck struct {
	Name   string
	Status string
	Detail string
}

type doctorReport struct {
	Checks []doctorCheck
}

func (r doctorReport) print() {
	for _, check := range r.Checks {
		fmt.Printf("[%s] %-18s %s\n", check.Status, check.Name, check.Detail)
	}
}

func (r doctorReport) failed() bool {
	for _, check := range r.Checks {
		if check.Status == "FAIL" {
			return true
		}
	}
	return false
}

func runDoctor() error {
	// Open the encrypted store first. Every credential check reads from it, and
	// without this the checks silently saw an empty store: doctor reported a
	// working Codex install as having no credential, because the file was never
	// decrypted rather than because anything was missing.
	// Read-mostly: on a never-started install there is no store to
	// open, and doctor must not mint one. InitDefaultIfPresent opens
	// the daemon's store when a key exists and creates nothing when
	// none does. Doctor once opened the legacy path here, minted a
	// second key on fresh installs, and bricked first boot.
	if _, err := secret.InitDefaultIfPresent(); err != nil {
		return fmt.Errorf("I could not open where secrets are kept, so setup did not finish. Try again in a moment. Details: %w", err)
	}
	report := collectDoctorReport(10 * time.Second)
	report.print()
	if report.failed() {
		return fmt.Errorf("some checks need attention, see above")
	}
	return nil
}

// collectDoctorReport is doctor's report. The shared checks (provider,
// tunnel, disk, store) come from the health collector, the one
// definition doctor, `ceraa health` and the daemon monitor all read,
// so the three surfaces cannot disagree about whether the provider is
// configured or the tunnel is up. Doctor adds only what health does
// not judge: the Go runtime, the workspace, the Telegram token, and
// the memory engine. The provider probe is always on here: doctor is
// the command an operator runs to prove the install works, and the
// probe is a free models GET or a credential resolve, never a billed
// completion.
func collectDoctorReport(timeout time.Duration) doctorReport {
	report := doctorReport{}
	cfg, err := config.Load()
	if err != nil {
		report.Checks = append(report.Checks, doctorCheck{"settings", "FAIL", err.Error()})
		return report
	}
	// Doctor founds what it checks: a fresh install's data and session
	// directories are created here, as the old storage checks created
	// them, rather than reported unwritable for not existing yet. The
	// collector itself only observes.
	_ = os.MkdirAll(paths.DataDir(), 0o700)
	_ = os.MkdirAll(cfg.SessionFile, 0o700)

	collector := health.NewCollector(cfg, health.Runtime{Tunnel: cliTunnelInput()})
	collector.Settings.ProviderProbe = true
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	shared := map[string]doctorCheck{}
	for _, check := range collector.Collect(ctx).Checks {
		shared[check.ID] = doctorCheckFromHealth(check)
	}

	report.Checks = append(report.Checks, doctorCheck{"this computer", "OK", runtime.GOOS + "/" + runtime.GOARCH})
	report.Checks = append(report.Checks, shared["provider"])
	report.Checks = append(report.Checks, checkWorkspace(cfg))
	report.Checks = append(report.Checks, checkTelegram(cfg, timeout))
	report.Checks = append(report.Checks, shared["disk"])
	report.Checks = append(report.Checks, shared["store"])
	report.Checks = append(report.Checks, shared["tunnel"])
	report.Checks = append(report.Checks, checkMemrie())
	return report
}

// doctorCheckFromHealth maps one collector verdict onto doctor's
// OK/WARN/FAIL vocabulary. The mapping preserves doctor's exit
// contract: a provider that cannot be reached or whose credential
// does not resolve fails doctor, an unconfigured provider or a
// stopped tunnel only warns, and storage fails only when it is
// actually unwritable or unreadable.
func doctorCheckFromHealth(check health.Check) doctorCheck {
	status := "WARN"
	switch check.Status {
	case health.StatusHealthy:
		status = "OK"
	case health.StatusUnhealthy:
		status = "FAIL"
	case health.StatusDegraded:
		if check.ID == "provider" {
			status = "FAIL"
		}
	}
	detail := check.Summary
	if check.Detail != "" {
		detail += "; " + check.Detail
	}
	return doctorCheck{check.Name, status, detail}
}

// checkProvider is the provider line of the doctor report for one
// config, through the same collector collectDoctorReport uses.
func checkProvider(cfg *config.Config, timeout time.Duration) doctorCheck {
	collector := health.NewCollector(cfg, health.Runtime{})
	collector.Settings.ProviderProbe = true
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, check := range collector.Collect(ctx).Checks {
		if check.ID == "provider" {
			return doctorCheckFromHealth(check)
		}
	}
	return doctorCheck{"provider", "FAIL", "could not check the provider"}
}

func checkWorkspace(cfg *config.Config) doctorCheck {
	root := cfg.WorkspaceRootPath()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return doctorCheck{"workspace", "FAIL", err.Error()}
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return doctorCheck{"workspace", "FAIL", "the workspace folder is not there"}
	}
	return doctorCheck{"workspace", "OK", root}
}

func checkTelegram(cfg *config.Config, timeout time.Duration) doctorCheck {
	token := config.ResolveTelegramBotToken(cfg)
	if token == "" {
		return doctorCheck{"telegram", "FAIL", "no Telegram bot token yet. Run ceraa setup."}
	}
	allow := envs.Raw("TELEGRAM_ALLOWED_USER_ID")
	if allow != "" {
		if _, err := strconv.ParseInt(allow, 10, 64); err != nil {
			return doctorCheck{"telegram", "FAIL", "TELEGRAM_ALLOWED_USER_ID is not a number"}
		}
	} else if cfg.Telegram.AllowedUserID == 0 {
		return doctorCheck{"telegram", "WARN", "anyone could message this bot. Set TELEGRAM_ALLOWED_USER_ID to your Telegram id."}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+token+"/getMe", nil)
	if err != nil {
		return doctorCheck{"telegram", "FAIL", err.Error()}
	}
	resp, err := (httppool.With(timeout)).Do(req)
	if err != nil {
		return doctorCheck{"telegram", "FAIL", "cannot reach Telegram just now: " + err.Error()}
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return doctorCheck{"telegram", "FAIL", "Telegram would not accept that bot token. Check it with @BotFather."}
	}
	return doctorCheck{"telegram", "OK", "Telegram accepted the bot token"}
}

func runSetup(reader io.Reader, writer io.Writer) error {
	// The persisted config, not the resolved one: saving the resolved config would
	// write this shell's CERAA_* overrides into the file and make them permanent.
	cfg, err := config.LoadPersisted()
	if err != nil {
		return fmt.Errorf("I could not read your settings, so that did not happen. Check the settings file, then try again. Details: %w", err)
	}
	if writer == nil {
		writer = os.Stdout
	}
	if reader == nil {
		reader = os.Stdin
	}
	input := bufio.NewReader(reader)
	fmt.Fprintln(writer, "Let's set up Ceraa.")
	fmt.Fprintln(writer, "I just need your Telegram bot token here. Everything else is chosen later, inside Telegram.")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "To get one: open Telegram, message @BotFather, send /newbot and follow its questions.")
	fmt.Fprintln(writer, "It will hand you a token that looks like 123456:ABC-...")
	fmt.Fprintln(writer)
	current := config.ResolveTelegramBotToken(cfg)
	telegramToken := askSetup(input, writer, "Bot token", current, tokenHint(current), func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("I need a token to continue. Paste the one BotFather gave you.")
		}
		return nil
	})
	envTelegramToken := envs.Raw("TELEGRAM_BOT_TOKEN")
	if envTelegramToken != "" && telegramToken == envTelegramToken {
		telegramToken = ""
	}
	cfg.Telegram.BotToken = telegramToken
	// Only the token is written, under the Store lock against the
	// stored document: saving the whole loaded copy would overwrite a
	// concurrent daemon edit with this process's stale view.
	if err := config.NewStore().Update(func(stored *config.Config) error {
		stored.Telegram.BotToken = telegramToken
		return nil
	}); err != nil {
		return fmt.Errorf("I could not save your settings, so setup did not finish. Try again in a moment. Details: %w", err)
	}
	fmt.Fprintln(writer, "Saved. Next: run `ceraa start`, then pick your provider in Telegram.")
	return nil
}

// tokenHint keeps the token recognisable without printing the secret: the bot
// id and the last four characters.
func tokenHint(token string) string {
	if token == "" {
		return ""
	}
	if i := strings.Index(token, ":"); i > 0 && len(token) > i+5 {
		return token[:i] + ":\u2026" + token[len(token)-4:]
	}
	if len(token) > 4 {
		return "\u2026" + token[len(token)-4:]
	}
	return "\u2026"
}

// askSetup reads one answer, offering display (not necessarily the value
// itself) as the default: pressing Enter keeps current, and the prompt never
// has to show a secret to do it.
func askSetup(input *bufio.Reader, writer io.Writer, label, current, display string, validate func(string) error) string {
	for {
		if display == "" {
			fmt.Fprintf(writer, "%s: ", label)
		} else {
			fmt.Fprintf(writer, "%s [%s]: ", label, display)
		}
		line, err := input.ReadString('\n')
		if err != nil && strings.TrimSpace(line) == "" {
			return current
		}
		value := strings.TrimSpace(line)
		if value == "" {
			value = current
		}
		if validate != nil {
			if err := validate(value); err != nil {
				fmt.Fprintf(writer, "%s\n", err)
				continue
			}
		}
		return value
	}
}

// checkMemrie is a warning surface, never a failure: an absent or
// degraded engine serves memory from the Markdown and JSONL
// stores, and doctor says so instead of failing the install.
func checkMemrie() doctorCheck {
	mode := memrie.ModeFromEnv()
	gate := shadowGateSuffix()
	if mode == memrie.ModeOff {
		return doctorCheck{"memory", "OK", "the extra memory engine is off (CERAA_MEMORY_ENGINE=off), so plain files carry your memory and replies are unaffected" + gate}
	}
	bin, ok := provision.EnsureMemrie()
	if !ok || bin == "" {
		return doctorCheck{"memory", "WARN", fmt.Sprintf("the extra memory engine is not available, so plain files carry your memory and replies are unaffected%s", gate)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	doc, err := memrie.Shared(bin).Doctor(ctx)
	if err != nil {
		return doctorCheck{"memory", "WARN", fmt.Sprintf("the extra memory engine is having trouble (%v), so plain files carry your memory and replies are unaffected%s", err, gate)}
	}
	return doctorCheck{"memory", "OK", fmt.Sprintf("extra memory engine %v is working%s", doc["version"], gate)}
}

// shadowGateSuffix is the cutover soak at a glance: records
// measured, records blocked, and whether the window is
// zero-blocker. No soak thresholds are invented here; the
// required record count and span are the operator's call, and
// sampled quality review of the expected diffs stays manual.
func shadowGateSuffix() string {
	gate, err := memrie.CutoverGateSummary(0, 0)
	if err != nil || gate.Records == 0 {
		return ""
	}
	suffix := fmt.Sprintf(". While it runs alongside: %d records checked, %d would have been blocked, none blocked so far: %v, over %s (a person still spot-checks the quality)",
		gate.Records, gate.Blocked, gate.ZeroBlockers, gate.Span.Round(time.Minute))
	if gate.Truncated {
		suffix += " (recent stretch only)"
	}
	return suffix
}
