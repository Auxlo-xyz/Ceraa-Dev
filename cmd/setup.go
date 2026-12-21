package cmd

import (
	"bufio"
	"ceraa/harness/llm"
	"ceraa/internal/buddyauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/envs"
	"ceraa/internal/health"
	"ceraa/internal/httppool"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/hermesauth"
	"ceraa/internal/memrie"
	"ceraa/internal/miniapp"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/provision"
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
	if err := secret.Init(filepath.Join(paths.DataDir(), "secret.key"), filepath.Join(paths.DataDir(), "secrets.json")); err != nil {
		return fmt.Errorf("secret store: %w", err)
	}
	report := collectDoctorReport(10 * time.Second)
	report.print()
	if report.failed() {
		return fmt.Errorf("one or more doctor checks failed")
	}
	return nil
}

func collectDoctorReport(timeout time.Duration) doctorReport {
	report := doctorReport{}
	cfg, err := config.Load()
	if err != nil {
		report.Checks = append(report.Checks, doctorCheck{"config", "FAIL", err.Error()})
		return report
	}
	report.Checks = append(report.Checks, doctorCheck{"runtime", "OK", runtime.Version() + " on " + runtime.GOOS + "/" + runtime.GOARCH})
	report.Checks = append(report.Checks, checkConfig(cfg))
	report.Checks = append(report.Checks, checkWorkspace(cfg))
	report.Checks = append(report.Checks, checkProvider(cfg, timeout))
	report.Checks = append(report.Checks, checkTelegram(cfg, timeout))
	report.Checks = append(report.Checks, checkStorage(cfg)...)
	report.Checks = append(report.Checks, checkTunnel())
	report.Checks = append(report.Checks, checkMemrie())
	return report
}

// isSubscriptionProvider reports whether a provider carries a subscription
// credential instead of a stored API key.
//
// One definition for both checks below. They previously each hardcoded "hermes",
// so a Codex install was reported as unconfigured by one check while the other
// quietly probed it unauthenticated and called the result reachable.
func isSubscriptionProvider(subscription string) bool { return llm.IsSubscription(subscription) }

func checkConfig(cfg *config.Config) doctorCheck {
	if cfg == nil {
		return doctorCheck{"config", "FAIL", "configuration is nil"}
	}
	provider := cfg.ActiveLLM()
	// Subscription providers carry no API key in the profile; their credential is
	// resolved from the encrypted store at request time, so demanding one here
	// reported a working Codex install as unconfigured. The same holds for a
	// custom profile, whose key lives in the store rather than the profile.
	subscription := isSubscriptionProvider(provider.Subscription)
	apiKey := provider.APIKey
	if apiKey == "" && !subscription {
		if key, err := secret.ProviderAPIKey(cfg.EffectiveProviderID()); err == nil {
			apiKey = key
		}
	}
	if (provider.URL == "" && !subscription) || provider.Model == "" || (!subscription && apiKey == "" && envs.GetWith("CERAA_API_KEY", "OPENAI_API_KEY") == "") {
		return doctorCheck{"config", "WARN", "provider is not configured; finish onboarding in Telegram"}
	}
	return doctorCheck{"config", "OK", fmt.Sprintf("provider=%s model=%s", cfg.EffectiveProviderID(), provider.Model)}
}

func checkWorkspace(cfg *config.Config) doctorCheck {
	root := cfg.WorkspaceRootPath()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return doctorCheck{"workspace", "FAIL", err.Error()}
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return doctorCheck{"workspace", "FAIL", "workspace root is unavailable"}
	}
	return doctorCheck{"workspace", "OK", root}
}

func checkProvider(cfg *config.Config, timeout time.Duration) doctorCheck {
	provider := cfg.ActiveLLM()
	if provider.Model == "" || (provider.URL == "" && !isSubscriptionProvider(provider.Subscription)) {
		return doctorCheck{"provider", "WARN", "provider is not configured; finish onboarding in Telegram"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// A subscription provider is checked by resolving its credential, not by
	// probing a URL. The Codex endpoint answers POST /responses and nothing else,
	// so a GET on the base URL returns 403 whatever the credential state, which
	// made the probe meaningless while still reporting a result.
	if isSubscriptionProvider(provider.Subscription) {
		return checkSubscriptionCredential(ctx, provider, timeout)
	}

	apiKey := provider.APIKey
	baseURL := provider.URL
	switch provider.Subscription {
	case llm.HermesSubscription:
		credential, err := hermesauth.NewStore().Resolve(ctx, provider.HermesProvider)
		if err != nil {
			return doctorCheck{"provider", "FAIL", "Hermes credential: " + err.Error()}
		}
		apiKey = credential.AccessToken
		baseURL = credential.BaseURL
	}
	if err := llm.ValidateProviderURL(baseURL); err != nil {
		return doctorCheck{"provider", "FAIL", err.Error()}
	}
	probeURL := strings.TrimRight(baseURL, "/")
	// The /models catalogue exists on plain OpenAI-compatible endpoints and
	// 404s anywhere else, so it is only probed where it means something. A
	// subscription-routed provider keeps the old bare-base probe rather than
	// failing on a route it never serves.
	if provider.Subscription == "" {
		probeURL += "/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return doctorCheck{"provider", "FAIL", err.Error()}
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if err := llm.ScrubProviderRequest(req); err != nil {
		return doctorCheck{"provider", "FAIL", err.Error()}
	}
	resp, err := llm.GuardedProviderClient(httppool.With(timeout)).Do(req)
	if err != nil {
		return doctorCheck{"provider", "FAIL", "cannot reach provider: " + err.Error()}
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode == 404 && probeURL != strings.TrimRight(baseURL, "/"):
		// A 404 on /models means no model catalogue lives under this base
		// URL: a wrong base path, not an unreachable host. Counting it as
		// answered let a misconfigured URL pass the gate.
		return doctorCheck{"provider", "FAIL", "no models route under the base URL (HTTP 404)"}
	case resp.StatusCode >= 200 && resp.StatusCode < 500:
		// Any other 4xx still means the endpoint answered, which is all this
		// proves. Saying "reachable" and nothing more, because that is what
		// was checked.
		return doctorCheck{"provider", "OK", fmt.Sprintf("endpoint answered (HTTP %d)", resp.StatusCode)}
	default:
		return doctorCheck{"provider", "FAIL", fmt.Sprintf("provider returned HTTP %d", resp.StatusCode)}
	}
}

// checkSubscriptionCredential resolves a subscription provider's stored token.
//
// Resolving rather than merely reading also proves the credential is usable: the
// Codex manager refreshes an expired access token against the stored refresh token
// while doing this, so a successful resolve is evidence the login still works.
func checkSubscriptionCredential(ctx context.Context, provider config.LLMProvider, timeout time.Duration) doctorCheck {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch provider.Subscription {
	case llm.CodexSubscription:
		token, err := codexauth.AccessToken(deadline)
		if err != nil {
			return doctorCheck{"provider", "FAIL", "Codex credential: " + err.Error()}
		}
		if strings.TrimSpace(token) == "" {
			return doctorCheck{"provider", "FAIL", "Codex credential is empty; sign in again"}
		}
		return doctorCheck{"provider", "OK", "Codex credential resolves" + codexExpirySuffix()}
	case llm.HermesSubscription:
		if _, err := hermesauth.NewStore().Resolve(deadline, provider.HermesProvider); err != nil {
			return doctorCheck{"provider", "FAIL", "Hermes credential: " + err.Error()}
		}
		return doctorCheck{"provider", "OK", "Hermes credential resolves for " + provider.HermesProvider}
	case llm.OpenCodeSubscription:
		// A static bearer token, so unlike the OAuth providers there is nothing
		// to refresh and a resolve is a presence check rather than proof the
		// grant still works. Proving the key works would mean a completions
		// call, which bills the account, and doctor is not the place for that.
		//
		// An absent key is no longer a failure since the keyless tier: the
		// same route set the CLI itself serves with the "public" bearer
		// resolves by definition, so the check says which grant is in force
		// rather than treating keyless as unresolved.
		credential, err := opencodeauth.CredentialFor(deadline, provider.APIKey)
		if err != nil {
			return doctorCheck{"provider", "FAIL", "OpenCode credential: " + err.Error()}
		}
		detail := "OpenCode Zen credential resolves"
		if credential.FreeTier {
			detail = "OpenCode Zen free tier resolves (no key stored; a key from opencode.ai widens the catalog)"
		} else if credential.ProjectID != "" {
			detail += " (project " + credential.ProjectID + ")"
		}
		return doctorCheck{"provider", "OK", detail}
	case llm.DeepSeekSubscription:
		// Presence, not proof: like the OpenCode key there is nothing to refresh,
		// and a live call would bill the account. The run path resolves the grant
		// itself, so this only answers whether a grant is stored at all.
		if !deepseekauth.SignedIn() {
			return doctorCheck{"provider", "FAIL", "DeepSeek is not signed in; sign in again"}
		}
		return doctorCheck{"provider", "OK", "DeepSeek credential present"}
	case llm.WorkBuddySubscription:
		// Presence, not proof: the token refreshes on use, and doctor does not
		// spend a chat turn to test it. Authenticated also catches a stored
		// token past its expiry, which a bare presence check would not.
		if !buddyauth.NewWorkBuddyManager().Authenticated() {
			return doctorCheck{"provider", "FAIL", "WorkBuddy is not signed in; sign in again"}
		}
		return doctorCheck{"provider", "OK", "WorkBuddy credential present and unexpired"}
	}
	return doctorCheck{"provider", "WARN", "unknown subscription provider: " + provider.Subscription}
}

// codexExpirySuffix names the stored expiry, so the check says how much runway is
// left rather than only that a token exists.
func codexExpirySuffix() string {
	raw, err := secret.Get("codex_expires_at")
	if err != nil || raw == "" {
		return ""
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return ""
	}
	return ", valid until " + time.Unix(seconds, 0).UTC().Format(time.RFC3339)
}

func checkTelegram(cfg *config.Config, timeout time.Duration) doctorCheck {
	token := config.ResolveTelegramBotToken(cfg)
	if token == "" {
		return doctorCheck{"telegram", "FAIL", "TELEGRAM_BOT_TOKEN is missing"}
	}
	allow := envs.Raw("TELEGRAM_ALLOWED_USER_ID")
	if allow != "" {
		if _, err := strconv.ParseInt(allow, 10, 64); err != nil {
			return doctorCheck{"telegram", "FAIL", "TELEGRAM_ALLOWED_USER_ID is not a valid integer"}
		}
	} else if cfg.Telegram.AllowedUserID == 0 {
		return doctorCheck{"telegram", "WARN", "Telegram is configured without an allowlist"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+token+"/getMe", nil)
	if err != nil {
		return doctorCheck{"telegram", "FAIL", err.Error()}
	}
	resp, err := (httppool.With(timeout)).Do(req)
	if err != nil {
		return doctorCheck{"telegram", "FAIL", "cannot reach Telegram: " + err.Error()}
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return doctorCheck{"telegram", "FAIL", fmt.Sprintf("Telegram returned HTTP %d", resp.StatusCode)}
	}
	return doctorCheck{"telegram", "OK", "Telegram token accepted"}
}

// checkTunnel reports the Mini App tunnel as it stands, without provisioning
// a client or starting the service: doctor observes, it does not publish.
// A missing binary is a warning rather than a failure because the client is
// provisioned on first tunnel start, and a stopped service is the ordinary
// state between runs; the stable origin is named either way so the operator
// can see which address the button should carry.
func checkTunnel() doctorCheck {
	status := miniapp.TunnelDoctorStatus()
	if !status.Enabled {
		return doctorCheck{"tunnel", "OK", "disabled: " + status.DisabledReason}
	}
	origin := status.Origin
	if origin == "" {
		origin = "no origin recorded yet"
	}
	state := "no state yet at " + status.StateDir
	if status.StatePresent {
		state = "state at " + status.StateDir
	}
	if status.Binary == "" {
		return doctorCheck{"tunnel", "WARN", fmt.Sprintf("opentunnel %s; %s; %s", status.BinaryNote, origin, state)}
	}
	detail := fmt.Sprintf("binary %s (%s); %s; %s; service %s",
		status.Binary, status.BinaryNote, origin, state, status.Service)
	// The shared verdict, not a doctor-local derivation: doctor used to
	// warn on a stopped tunnel the daemon read as healthy idle sleep.
	// Desired is nil here; the CLI cannot know it.
	address := ""
	if status.Service == "connected" {
		address = status.Origin
	}
	verdict, summary := health.TunnelVerdict(health.TunnelInput{
		Enabled: status.Enabled, DisabledReason: status.DisabledReason,
		Address: address, Service: status.Service, BinaryPresent: status.Binary != "",
	})
	if verdict == health.StatusHealthy {
		return doctorCheck{"tunnel", "OK", detail + "; " + summary}
	}
	return doctorCheck{"tunnel", "WARN", detail + "; " + summary}
}

func checkStorage(cfg *config.Config) []doctorCheck {
	checks := make([]doctorCheck, 0, 5)
	checks = append(checks, checkDirectory("sessions", cfg.SessionFile))
	checks = append(checks, checkDirectory("skills", "/workspace/ceraa/skills"))
	checks = append(checks, checkDirectory("notes", config.NotesDir()))
	checks = append(checks, checkParent("evaluation", cfg.EvaluationFile))
	checks = append(checks, checkParent("scheduler", cfg.SchedulerFile))
	return checks
}

func checkDirectory(name, path string) doctorCheck {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return doctorCheck{name, "FAIL", err.Error()}
	}
	file, err := os.CreateTemp(path, ".doctor-*")
	if err != nil {
		return doctorCheck{name, "FAIL", err.Error()}
	}
	tempName := file.Name()
	_ = file.Close()
	_ = os.Remove(tempName)
	return doctorCheck{name, "OK", path}
}

func checkParent(name, path string) doctorCheck {
	if path == "" {
		return doctorCheck{name, "FAIL", "path is empty"}
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return doctorCheck{name, "FAIL", err.Error()}
	}
	file, err := os.CreateTemp(parent, ".doctor-*")
	if err != nil {
		return doctorCheck{name, "FAIL", err.Error()}
	}
	tempName := file.Name()
	_ = file.Close()
	_ = os.Remove(tempName)
	return doctorCheck{name, "OK", path}
}

// validProviderURL is the doctor's spelling of the egress wall: https,
// or http to loopback only.
func validProviderURL(raw string) bool {
	return llm.ValidateProviderURL(raw) == nil
}

func runSetup(reader io.Reader, writer io.Writer) error {
	// The persisted config, not the resolved one: saving the resolved config would
	// write this shell's CERAA_* overrides into the file and make them permanent.
	cfg, err := config.LoadPersisted()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if writer == nil {
		writer = os.Stdout
	}
	if reader == nil {
		reader = os.Stdin
	}
	input := bufio.NewReader(reader)
	fmt.Fprintln(writer, "Let's set up Ceraa.")
	fmt.Fprintln(writer, "I just need your Telegram bot token here - everything else is chosen later, inside Telegram.")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "To get one: open Telegram, message @BotFather, send /newbot and follow its questions.")
	fmt.Fprintln(writer, "It will hand you a token that looks like 123456:ABC-...")
	fmt.Fprintln(writer)
	current := config.ResolveTelegramBotToken(cfg)
	telegramToken := askSetup(input, writer, "Bot token", current, tokenHint(current), func(value string) error {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("I need a token to continue - paste the one BotFather gave you")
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
		return fmt.Errorf("save config: %w", err)
	}
	fmt.Fprintln(writer, "Saved. Next: run `ceraa start`, then finish onboarding in Telegram.")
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

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// checkMemrie is a warning surface, never a failure: an absent or
// degraded engine serves memory from the Markdown and JSONL
// stores, and doctor says so instead of failing the install.
func checkMemrie() doctorCheck {
	mode := memrie.ModeFromEnv()
	gate := shadowGateSuffix()
	if mode == memrie.ModeOff {
		return doctorCheck{"memory engine", "OK", "off (CERAA_MEMORY_ENGINE=off); Markdown and JSONL stores serve" + gate}
	}
	bin, ok := provision.EnsureMemrie()
	if !ok || bin == "" {
		return doctorCheck{"memory engine", "WARN", fmt.Sprintf("mode=%s memrie not available; memory degrades to Markdown and JSONL stores, turns unaffected%s", mode, gate)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	doc, err := memrie.Shared(bin).Doctor(ctx)
	if err != nil {
		return doctorCheck{"memory engine", "WARN", fmt.Sprintf("mode=%s memrie degraded (%v); cached bond and old stores serve%s", mode, err, gate)}
	}
	return doctorCheck{"memory engine", "OK", fmt.Sprintf("mode=%s memrie %v protocol %v db=%s%s", mode, doc["version"], doc["protocol"], memrie.DBPath(), gate)}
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
	suffix := fmt.Sprintf("; shadow gate records=%d blocked=%d zero_blockers=%v span=%s (sampled quality review manual)",
		gate.Records, gate.Blocked, gate.ZeroBlockers, gate.Span.Round(time.Minute))
	if gate.Truncated {
		suffix += " [tail window]"
	}
	return suffix
}
