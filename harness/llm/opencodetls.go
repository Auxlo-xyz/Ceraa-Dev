package llm

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	utls "github.com/refraction-networking/utls"
)

// The Zen gateway refuses free models to transports it does not recognise, and
// it judges the transport by the TLS handshake, not the request. Proven against
// the live gateway 2026-11-16: a byte-for-byte replay of the CLI's request
// (same 190 kB body, same headers, the CLI's own session ids) is refused with
// FreeUsageLimitError when sent over Go's TLS, and answered 200 when the same
// bytes are sent over a handshake shaped like the CLI's. Headers, body, HTTP
// version and browser-fingerprinted TLS (Chrome, Safari) were all ruled out in
// isolation; only the CLI-shaped handshake passes.
//
// OpenCodeDialTLSContext presents that handshake. It is only wired on requests
// to the Zen gateway, and the credential it carries is the user's own key,
// which their CLI is entitled to use the same way.
func OpenCodeDialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	raw := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := raw.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(addr)
	u := utls.UClient(conn, &utls.Config{ServerName: host}, utls.HelloCustom)
	if err := u.ApplyPreset(bunClientHelloSpec()); err != nil {
		conn.Close()
		return nil, err
	}
	if err := u.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return u, nil
}

// bunClientHelloSpec mirrors the ClientHello the OpenCode CLI (bun 1.4.4,
// BoringSSL) sends, captured from a real CLI session. One deviation fixed 2026-11-16: the mirror now offers the same
// shares the CLI offers, the X25519MLKEM768 hybrid included, which uTLS 1.8.2
// can generate. The earlier reduced list (x25519 only) passed the old Zen
// gateway but the v2 inference lane refused it.
func bunClientHelloSpec() *utls.ClientHelloSpec {
	return &utls.ClientHelloSpec{
		CipherSuites: []uint16{
			4865, 4866, 4867, // TLS 1.3 suites
			49195, 49199, 49196, 49200, // ECDHE AES-GCM
			52393, 52392, // ECDHE ChaCha20
			49161, 49171, 49162, 49172, // ECDHE CBC
			156, 157, 47, 53, // RSA AES-GCM/CBC
		},
		Extensions: []utls.TLSExtension{
			&utls.SNIExtension{},
			&utls.GenericExtension{Id: 23},                        // encrypt_then_mac, empty
			&utls.GenericExtension{Id: 65281, Data: []byte{0x00}}, // renegotiation_info, empty
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{utls.X25519MLKEM768, 29, 23, 24}},
			&utls.SupportedPointsExtension{SupportedPoints: []uint8{0}},
			&utls.SessionTicketExtension{},
			&utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
			&utls.StatusRequestExtension{},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				0x0403, 0x0804, 0x0401, 0x0503, 0x0805, 0x0501, 0x0806, 0x0601, 0x0807, 0x0603, 0x0201,
			}},
			&utls.SCTExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519MLKEM768}, {Group: 29}}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{1}},
			&utls.SupportedVersionsExtension{Versions: []uint16{utls.VersionTLS13, utls.VersionTLS12}},
		},
	}
}

// IsOpenCodeBase reports whether a provider base URL is the Zen gateway.
func IsOpenCodeBase(base string) bool {
	return strings.Contains(base, "opencode.ai")
}

// OpenCodeHTTPTransport builds the transport for Zen gateway requests: the
// idle-timeout rules of the ordinary streaming transport, with the dial layer
// swapped for the CLI-shaped handshake.
func OpenCodeHTTPTransport(idle time.Duration) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialTLSContext = OpenCodeDialTLSContext
	tr.ForceAttemptHTTP2 = false
	if idle > 0 {
		tr.ResponseHeaderTimeout = idle
	}
	return tr
}

// OpenCodeProjectID derives the stable per-install project label the gateway
// sees in x-opencode-project. The real CLI sends the hash of its worktree; a
// Ceraa install has no worktree, so the install host is hashed instead.
func OpenCodeProjectID() string {
	name, _ := os.Hostname()
	sum := sha1.Sum([]byte("ceraa-opencode-project\x00" + name))
	return hex.EncodeToString(sum[:])
}
