package llm

// egress.go is the wall every provider request leaves through.
//
// Three leaks shaped it:
//
//   - A prompt, a tool result or a file the agent read can carry a secret
//     this process holds (the operator pasted it, a tool echoed it).
//     Persistence redacted it, but the provider send did not, so the one
//     copy that left the machine was the unredacted one. Bodies are now
//     scrubbed for registered secret values at send time. Only
//     registered values: pattern masking would corrupt legitimate code
//     and discussion about credentials on its way to the model.
//   - Go's redirect handling strips only the credential headers it
//     knows (Authorization, Cookie). x-api-key, x-goog-api-key and the
//     gateway header sets rode a cross-host 307 to whoever it named,
//     with the prompt body behind them. Provider redirects now stay on
//     the same host, and credential headers are stripped before any
//     hop that would leave it, which is then refused outright: a chat
//     endpoint has no legitimate cross-host redirect, and stripping
//     headers alone would still hand the prompt to the new host.
//   - A plain http provider URL sent the key and the prompt in
//     cleartext to any host that was not this machine. Providers are
//     https, with one explicit exception: loopback, where a local
//     model server legitimately speaks http and the traffic never
//     leaves the box.

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"ceraa/harness/redact"
)

// credentialHeaders are the header names that carry a provider credential
// or a gateway grant. Go strips Authorization itself on a cross-host hop;
// the rest are this client's own contract and Go has never heard of them.
var credentialHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"X-Api-Key",
	"X-Goog-Api-Key",
	"X-Dsh-Auth-Token",
	"X-One-Secret",
}

// IsLoopbackHost reports whether a host names this machine: localhost, a
// .localhost name, or a loopback address in either family.
func IsLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateProviderURL refuses a provider endpoint that would send a
// credential or a prompt in cleartext: https anywhere, http only to
// loopback, and no userinfo ever (a credential in the URL is copied into
// logs, errors and redirect targets).
func ValidateProviderURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return fmt.Errorf("provider URL %q is not a URL with a host", raw)
	}
	if parsed.User != nil {
		return fmt.Errorf("provider URL carries userinfo; credentials belong in the key field, not the URL")
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if IsLoopbackHost(parsed.Hostname()) {
			return nil
		}
		return fmt.Errorf("provider URL %s is plain http to a non-loopback host; the key and the prompt would travel in cleartext (use https, or a loopback address for a local model)", parsed.Redacted())
	default:
		return fmt.Errorf("provider URL must use https (http only for loopback)")
	}
}

// GuardedProviderClient clones client with the provider redirect policy
// installed. The caller's client is never mutated: a shared pooled
// client carrying this policy into unrelated callers would be its own
// surprise. A nil client gets the default transport.
func GuardedProviderClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	guarded := *client
	guarded.CheckRedirect = providerRedirect
	return &guarded
}

// providerRedirect is the redirect policy for credential-and-prompt
// traffic: same host only, never a downgrade, and credential headers
// stripped before a cross-host hop is refused, so even the refusal path
// has already dropped them from the request object.
func providerRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if err := ValidateProviderURL(req.URL.String()); err != nil {
		return err
	}
	prev := via[len(via)-1].URL
	if !strings.EqualFold(prev.Host, req.URL.Host) {
		for _, name := range credentialHeaders {
			req.Header.Del(name)
		}
		// Extra gateway headers can carry grants too; anything the
		// original request set beyond the transport's own pair goes.
		for name := range req.Header {
			switch http.CanonicalHeaderKey(name) {
			case "Content-Type", "Accept", "User-Agent":
			default:
				req.Header.Del(name)
			}
		}
		return fmt.Errorf("refusing provider redirect from %s to %s: credentials and prompt do not follow a cross-host redirect", prev.Host, req.URL.Host)
	}
	if prev.Scheme == "https" && req.URL.Scheme != "https" && !IsLoopbackHost(req.URL.Hostname()) {
		return fmt.Errorf("refusing provider redirect that downgrades https to %s", req.URL.Scheme)
	}
	return nil
}

// ScrubProviderRequest applies the send-time wall to one built request:
// the URL must clear ValidateProviderURL, and the body is scrubbed for
// registered secret values. The credential headers are untouched: they
// are the one place the key is supposed to be. Exported for the probe
// and catalogue callers outside this package that send provider traffic
// without going through StreamingClient.
func ScrubProviderRequest(request *http.Request) error {
	if err := ValidateProviderURL(request.URL.String()); err != nil {
		return err
	}
	if request.Body == nil || request.Body == http.NoBody {
		return nil
	}
	raw, err := io.ReadAll(request.Body)
	_ = request.Body.Close()
	if err != nil {
		return fmt.Errorf("read provider request body: %w", err)
	}
	scrubbed := redact.RegisteredInText(string(raw))
	request.Body = io.NopCloser(strings.NewReader(scrubbed))
	request.ContentLength = int64(len(scrubbed))
	request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte(scrubbed))), nil
	}
	return nil
}
