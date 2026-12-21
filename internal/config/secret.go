package config

// secret.go resolves the "$secret:<name>" reference form a config file may hold
// in place of a plaintext secret. The file keeps the reference through a Save
// round-trip, so the plaintext exists only inside the faze database, and
// whether it is sealed at rest is the database's own posture (CERAA_FAZE_KEY).

import (
	"strings"

	"ceraa/internal/envs"
)

// SecretPrefix marks a secret reference in a config field.
const SecretPrefix = "$secret:"

// SecretResolver resolves one reference name to its stored value. The daemon
// wires it to the faze-backed lookup at startup; tests wire their own. A nil
// resolver leaves references unresolved.
var SecretResolver func(name string) (string, bool)

// IsSecretRef reports whether a config value is a secret reference.
func IsSecretRef(v string) bool {
	return strings.HasPrefix(strings.TrimSpace(v), SecretPrefix)
}

// Secret resolves a stored secret value. A plaintext value passes through
// untouched. A "$secret:<name>" reference resolves through SecretResolver; a nil
// resolver or a name nothing holds resolves to empty, so a misconfigured
// reference fails closed (the provider call fails on the empty key) instead of
// silently running on whatever plaintext the file used to carry.
func Secret(v string) string {
	trimmed := strings.TrimSpace(v)
	if !strings.HasPrefix(trimmed, SecretPrefix) {
		return v
	}
	name := strings.TrimPrefix(trimmed, SecretPrefix)
	if name == "" || SecretResolver == nil {
		return ""
	}
	value, ok := SecretResolver(name)
	if !ok {
		return ""
	}
	return value
}

// SecretRef is the reference form a config field holds in place of a value.
func SecretRef(name string) string {
	return SecretPrefix + name
}

// CredentialValues returns every credential value the config currently
// holds, resolved through Secret refs: the Telegram bot token, the active
// and profile provider keys, and subscription keys. It exists so the
// process can register them all with the redactor at startup and on every
// config change; a value the process holds but never registered is one
// raw error line away from the log. Values only, never names or refs.
func (c *Config) CredentialValues() []string {
	if c == nil {
		return nil
	}
	var out []string
	add := func(v string) {
		if resolved := Secret(v); resolved != "" {
			out = append(out, resolved)
		}
	}
	add(c.Telegram.BotToken)
	add(c.LLM.APIKey)
	for _, profile := range c.ProviderProfiles {
		add(profile.APIKey)
	}
	for _, sub := range c.Subscriptions.Providers {
		add(sub.APIKey)
	}
	return out
}

// ResolveTelegramBotToken is the one bot-token resolution: environment
// first, then the config value with any secret reference resolved. Five
// surfaces used to reimplement this with different reference handling,
// so a stale config value could shadow a working environment one on
// one surface and not another.
func ResolveTelegramBotToken(cfg *Config) string {
	if token := strings.TrimSpace(envs.Raw("TELEGRAM_BOT_TOKEN")); token != "" {
		return token
	}
	if cfg == nil {
		return ""
	}
	return Secret(cfg.Telegram.BotToken)
}
