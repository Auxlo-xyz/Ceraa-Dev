package telegram

import (
	"ceraa/internal/envs"

	"ceraa/harness/redact"
	"ceraa/internal/config"
	"ceraa/internal/secret"
)

// armSecretRedaction registers every stored value with the scrubber, so anything
// leaving the process is filtered against what the process holds rather than
// against a list of guesses about what a credential looks like.
//
// Called once at startup, and again whenever a secret is set, so the list is
// never behind the store. Secrets are set through the Mini App now; this
// stays so Mini App-set values are scrubbed from logs and transcripts too.
func armSecretRedaction(cfg *config.Config) {
	// The bot token and provider keys are credentials the process holds
	// outside the secret store, and the bot token rides in every Bot API
	// URL an error can quote. Register them with the same scrubber.
	redact.RegisterLiteral(envs.Raw("TELEGRAM_BOT_TOKEN"))
	for _, value := range cfg.CredentialValues() {
		redact.RegisterLiteral(value)
	}
	for _, name := range secret.List() {
		if value, err := secret.Get(name); err == nil {
			redact.RegisterLiteral(value)
		}
	}
}
