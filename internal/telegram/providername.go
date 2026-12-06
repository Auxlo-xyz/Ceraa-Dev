package telegram

// providername.go names a custom provider after its endpoint instead of
// storing every one of them under "custom", where the second one overwrote
// the first.

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"ceraa/internal/config"
)

// providerIDFromURL derives a short name from a base URL:
//
//	https://api.openai.com/v1        -> openai
//	https://openrouter.ai/api/v1     -> openrouter
//	https://api.groq.com/openai/v1   -> groq
//	http://127.0.0.1:8080/v1         -> local
//
// The TLD is dropped whatever it is (.com, .ai, .xyz, .technology), and any
// subdomain (api, www, ...) is ignored: the name is the registrable domain
// label, which is the part a person recognises.
func providerIDFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "custom"
	}
	host := u.Hostname()
	if host == "" {
		return "custom"
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() {
			return "local"
		}
		return "host-" + strings.ReplaceAll(host, ".", "-")
	}
	labels := strings.Split(host, ".")
	if len(labels) > 1 {
		labels = labels[:len(labels)-1] // whatever the TLD is, it is the last label
	}
	name := sanitizeProviderID(labels[len(labels)-1])
	if name == "" {
		return "custom"
	}
	return name
}

// sanitizeProviderID keeps a name usable as a map key, a callback value and a
// secret name: lower-case letters, digits and single dashes.
func sanitizeProviderID(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// uniqueProviderID returns name when nothing else uses it, name-2, name-3 ...
// otherwise. An existing profile for the same endpoint is reused rather than
// duplicated, so re-adding a provider updates it.
func uniqueProviderID(name, rawURL string, profiles map[string]config.ProviderProfile) string {
	if !takenByOther(name, rawURL, profiles) {
		return name
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", name, i)
		if !takenByOther(candidate, rawURL, profiles) {
			return candidate
		}
	}
}

func takenByOther(name, rawURL string, profiles map[string]config.ProviderProfile) bool {
	profile, ok := profiles[name]
	if !ok {
		return false
	}
	return !sameEndpoint(profile.URL, rawURL)
}

// sameEndpoint compares hosts, not paths: /v1 and /v2 on one host are the same
// provider.
func sameEndpoint(a, b string) bool {
	host := endpointHost(a)
	return host != "" && host == endpointHost(b)
}

func endpointHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
