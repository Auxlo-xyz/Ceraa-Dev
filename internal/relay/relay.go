// Package relay is a config seam only, for a future branded relay
// hostname. It validates configuration and reports state; it makes
// no network calls, provisions nothing, and buys nothing.
//
// Design notes, deferred on purpose: whether Ceraa gets a branded
// relay hostname at all, which domain it lives on, who operates the
// relay, what it may carry (Mini App reachability, release assets,
// or nothing), its auth model, and its cost and abuse posture are
// owner decisions that have not been made. A previous relay worker
// was deleted at the owner's request over extra subdomains and
// usage burn, so nothing here re-creates one by default.
//
// The seam exists so that decision, when made, lands on validated
// configuration instead of string parsing scattered through callers:
//
//	CERAA_RELAY_API       https base URL of the relay API, no path
//	                      credentials, no query, no fragment.
//	CERAA_RELAY_HOSTNAME  the branded hostname the relay answers on,
//	                      a plain DNS name such as relay.example.com.
//
// Both unset is the normal state: relay disabled, nothing changes.
// One set without the other is a configuration error, reported
// plainly rather than half-enabled.
package relay

import (
	"ceraa/internal/envs"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Config is the validated relay configuration.
type Config struct {
	API      string `json:"api,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Enabled  bool   `json:"enabled"`
	// Provisioned is always false in this slice: configuration is
	// not infrastructure, and reporting it as such would lie.
	Provisioned bool   `json:"provisioned"`
	Note        string `json:"note"`
}

const deferredNote = "relay hostname and infrastructure are deferred owner decisions; this seam validates config only and provisions nothing"

// FromEnv reads CERAA_RELAY_API and CERAA_RELAY_HOSTNAME.
func FromEnv() (Config, error) {
	return Validate(envs.Raw("CERAA_RELAY_API"), envs.Raw("CERAA_RELAY_HOSTNAME"))
}

// Validate checks one pair. Both empty disables the relay cleanly.
func Validate(api, hostname string) (Config, error) {
	api = strings.TrimSpace(api)
	hostname = strings.ToLower(strings.TrimSpace(hostname))
	if api == "" && hostname == "" {
		return Config{Note: deferredNote}, nil
	}
	if api == "" || hostname == "" {
		return Config{}, errors.New("CERAA_RELAY_API and CERAA_RELAY_HOSTNAME must be set together, or both left unset")
	}
	if err := validateHostname(hostname); err != nil {
		return Config{}, err
	}
	parsed, err := url.Parse(api)
	if err != nil {
		return Config{}, fmt.Errorf("CERAA_RELAY_API is not a URL: %w", err)
	}
	if parsed.Scheme != "https" {
		return Config{}, errors.New("CERAA_RELAY_API must be https")
	}
	if parsed.User != nil {
		return Config{}, errors.New("CERAA_RELAY_API must not carry credentials in the URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return Config{}, errors.New("CERAA_RELAY_API must not carry a query or fragment")
	}
	if parsed.Host == "" {
		return Config{}, errors.New("CERAA_RELAY_API needs a host")
	}
	if err := validateHostname(parsed.Hostname()); err != nil {
		return Config{}, fmt.Errorf("CERAA_RELAY_API host: %w", err)
	}
	return Config{
		API: strings.TrimSuffix(api, "/"), Hostname: hostname,
		Enabled: true, Provisioned: false, Note: deferredNote,
	}, nil
}

// validateHostname accepts a plain branded DNS name: labels of
// letters, digits, and hyphens, at least one dot, no IP literal, no
// trailing dot, no wildcard. A relay hostname is a name the owner
// chose and controls; anything cleverer is a mistake or an attack.
func validateHostname(hostname string) error {
	if hostname == "" || len(hostname) > 253 {
		return errors.New("relay hostname is empty or too long")
	}
	if strings.HasSuffix(hostname, ".") || strings.Contains(hostname, "*") {
		return fmt.Errorf("relay hostname %q must be a plain DNS name, no trailing dot or wildcard", hostname)
	}
	if net.ParseIP(hostname) != nil {
		return fmt.Errorf("relay hostname %q is an IP address, not a branded hostname", hostname)
	}
	labels := strings.Split(hostname, ".")
	if len(labels) < 2 {
		return fmt.Errorf("relay hostname %q needs at least one dot, like relay.example.com", hostname)
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return fmt.Errorf("relay hostname %q has an invalid label %q", hostname, label)
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return fmt.Errorf("relay hostname %q has an invalid character %q", hostname, r)
			}
		}
	}
	return nil
}
