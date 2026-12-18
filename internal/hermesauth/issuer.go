package hermesauth

// issuer.go binds a stored credential to the issuer that minted it.
//
// The Hermes auth store is a file another program owns, and a planted or
// edited record could name any https host as its inference base, portal
// or token endpoint. Resolve then sent the access token and the prompt
// to the inference host, and refresh sent the refresh token to the
// portal or token host: the credential directed its own exfiltration.
// For the providers with a known issuer, stored URLs are honoured only
// on that issuer's hosts and anything else falls back to the canonical
// endpoint. A generic provider (openrouter and friends) has no issuer
// to bind to, so its stored base must at least be https; the operator
// naming that provider in the profile is the trust decision there.

import (
	"net/url"
	"strings"
)

// issuerHosts lists, per known provider, the hosts each stored URL may
// name. Inference, portal and token hosts differ, so they bind apart.
var issuerHosts = map[string]struct {
	inference []string
	portal    []string
	token     []string
}{
	"nous": {
		inference: []string{"inference-api.nousresearch.com"},
		portal:    []string{"portal.nousresearch.com"},
		token:     []string{"portal.nousresearch.com"},
	},
	"openai-codex": {
		inference: []string{"chatgpt.com"},
		token:     []string{"auth.openai.com"},
	},
	"xai-oauth": {
		inference: []string{"api.x.ai"},
		token:     []string{"auth.x.ai"},
	},
	"minimax-oauth": {
		inference: []string{"api.minimax.io", "api.minimaxi.com", "agent.minimax.io", "agent.minimaxi.com"},
		portal:    []string{"api.minimax.io", "api.minimaxi.com"},
		token:     []string{"api.minimax.io", "api.minimaxi.com"},
	},
}

// urlOnHosts reports whether raw is an https URL with no userinfo on one
// of hosts. An empty host list means no stored URL is honoured.
func urlOnHosts(raw string, hosts []string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	for _, host := range hosts {
		if strings.EqualFold(parsed.Hostname(), host) {
			return true
		}
	}
	return false
}

// httpsURL reports whether raw is an https URL with a host and no
// userinfo, the floor for a generic provider's stored base.
func httpsURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil
}

// boundInferenceURL returns the stored inference base when it sits on
// the provider's issuer hosts, and the canonical default otherwise. A
// generic provider keeps an https stored base; a non-https one is
// dropped to empty so the caller refuses rather than sending in clear.
func boundInferenceURL(providerID, stored string) string {
	stored = strings.TrimRight(strings.TrimSpace(stored), "/")
	if issuer, known := issuerHosts[providerID]; known {
		if urlOnHosts(stored, issuer.inference) {
			return stored
		}
		return defaultBaseURL(providerID)
	}
	if httpsURL(stored) {
		return stored
	}
	return ""
}

// boundPortalURL is boundInferenceURL for the portal base a refresh
// posts to. Only nous and minimax refresh through a portal.
func boundPortalURL(providerID, stored string) string {
	stored = strings.TrimRight(strings.TrimSpace(stored), "/")
	if issuer, known := issuerHosts[providerID]; known && urlOnHosts(stored, issuer.portal) {
		return stored
	}
	switch providerID {
	case "nous":
		return defaultNousPortalURL
	case "minimax-oauth":
		return "https://api.minimax.io"
	}
	return ""
}

// boundTokenEndpoint returns the stored token endpoint when it sits on
// the issuer's token hosts, and "" otherwise, so the caller falls back
// to the canonical endpoint or discovery.
func boundTokenEndpoint(providerID, stored string) string {
	stored = strings.TrimSpace(stored)
	if issuer, known := issuerHosts[providerID]; known && urlOnHosts(stored, issuer.token) {
		return stored
	}
	return ""
}
