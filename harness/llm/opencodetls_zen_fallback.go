//go:build no_opencode_tls

package llm

import (
	"context"
	"crypto/tls"
	"net"
	"time"
)

// OpenCodeDialTLSContext, size-capped build: the CLI-shaped handshake lives
// behind the !no_opencode_tls tag, and a plain crypto/tls handshake stands
// in when the binary is built with -tags no_opencode_tls to leave utls and
// brotli out. The Zen gateway is expected to refuse such a handshake on the
// free-model lane (that is the whole reason the mirror exists); everything
// else on the gateway keeps working. Use the tag only for builds that will
// never touch opencode free tiers.
func OpenCodeDialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	raw := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := raw.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(addr)
	tc := tls.Client(conn, &tls.Config{ServerName: host})
	if err := tc.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return tc, nil
}
