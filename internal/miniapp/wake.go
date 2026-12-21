package miniapp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"ceraa/internal/envs"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
)

// Wake relay: tap the menu button, see a splash, tunnel wakes, mini app
// opens. Shape: the splash is static (GitHub Pages), at 2 to 3 seconds
// into its loading animation it publishes a signed ephemeral Nostr event
// to a few public relays, and this daemon holds idle websocket
// subscriptions to the same relays filtered on a per-install random wake
// tag. No account, no backend, no worker: public relays forward the
// event the way they forward any other. Wake is not access: the ping
// starts the tunnel, mini app auth still gates everything behind the
// splash, and anyone who learns the tag can ring the doorbell and
// nothing more.
//
// Configuration:
//   CERAA_WAKE_SPLASH_URL  static splash page; unset uses the hosted
//                          default below so the splash shows out of the
//                          box. An invalid value disables the relay
//                          rather than silently falling back.
//   CERAA_WAKE_RELAYS      optional comma-separated wss:// relay list,
//                          replacing the defaults.
//   CERAA_WAKE=off         hard disable: menu button points straight
//                          at the tunnel origin, no splash, no relay.

const wakeEventKind = 24134 // ephemeral range 20000-29999: forwarded, not stored

// defaultWakeSplash is the hosted splash used when none is configured.
// The Auxlo-xyz Pages copy is blocked at account level (404), so the
// live EmperorMK Pages copy is the default until that clears; both
// serve the same wake-splash folder. Wake is not access, so pointing
// every install at one static page leaks nothing: the per-install tag
// in the menu URL is the only credential and it never leaves the
// owner's chat.
const defaultWakeSplash = "https://emperormk.github.io/ceraa-wake-splash"

var defaultWakeRelays = []string{
	"wss://relay.damus.io",
	"wss://nos.lol",
	"wss://relay.primal.net",
	"wss://relay.nostr.band",
}

// wakeCooldown bounds wake starts. The splash republishes once and a
// leaked tag must not be able to churn the tunnel, so pings inside the
// window, and any ping while the tunnel is already desired, are ignored.
// The same event also arrives once per relay, which this absorbs.
const wakeCooldown = 10 * time.Second

var wakeTagRe = regexp.MustCompile(`^ceraa-wake-[0-9a-f]{36}$`)

type wakeConfig struct {
	splash string
	relays []string
}

// validWakeSplash checks the configured splash URL: https anywhere, http
// only on loopback so a local test works without blessing plaintext to
// the internet. No credentials, query, or fragment: the daemon appends
// its own parameters.
func validWakeSplash(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", false
		}
	default:
		return "", false
	}
	return strings.TrimSuffix(u.String(), "/"), true
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validWakeRelay checks one relay URL: wss anywhere, ws only on loopback
// (the fake relay in tests). No credentials in the URL.
func validWakeRelay(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", false
	}
	switch u.Scheme {
	case "wss":
	case "ws":
		if !isLoopbackHost(u.Hostname()) {
			return "", false
		}
	default:
		return "", false
	}
	return strings.TrimSuffix(u.String(), "/"), true
}

// loadWakeConfig reads the relay configuration. ok is false unless a
// valid splash is configured and the relay is not hard-disabled: a menu
// button pointing at a splash that can never wake anything is worse than
// the plain origin button it replaces. A configured relay list with no
// valid entry also disables, rather than silently falling back.
func loadWakeConfig() (wakeConfig, bool) {
	if strings.EqualFold(strings.TrimSpace(envs.Get("WAKE")), "off") {
		return wakeConfig{}, false
	}
	rawSplash := strings.TrimSpace(envs.Get("WAKE_SPLASH_URL"))
	if rawSplash == "" {
		rawSplash = defaultWakeSplash
	}
	splash, ok := validWakeSplash(rawSplash)
	if !ok {
		return wakeConfig{}, false
	}
	relays := defaultWakeRelays
	if raw := strings.TrimSpace(envs.Get("WAKE_RELAYS")); raw != "" {
		relays = nil
		for _, part := range strings.Split(raw, ",") {
			if relay, ok := validWakeRelay(part); ok {
				relays = append(relays, relay)
			}
		}
		if len(relays) == 0 {
			return wakeConfig{}, false
		}
	}
	return wakeConfig{splash: splash, relays: relays}, true
}

// WakeRelayConfigured reports whether the wake relay is fully configured.
func WakeRelayConfigured() bool {
	_, ok := loadWakeConfig()
	return ok
}

func wakeTagPath() string {
	return filepath.Join(paths.DataDir(), "wake-tag")
}

// wakeTag returns the per-install wake tag, generating and storing it on
// first use. The tag is the wake credential: knowing it is the ability
// to wake, nothing more, so it is long, random, and stored 0600 beside
// the tunnel identity it wakes. Deleting the file rotates it; the menu
// button is repointed on the next publish. Never log it.
func wakeTag() (string, error) {
	if raw, err := os.ReadFile(wakeTagPath()); err == nil {
		tag := strings.TrimSpace(string(raw))
		if wakeTagRe.MatchString(tag) {
			return tag, nil
		}
	}
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tag := "ceraa-wake-" + hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(wakeTagPath()), 0o700); err != nil {
		return "", err
	}
	tmp := wakeTagPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(tag+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, wakeTagPath()); err != nil {
		return "", err
	}
	return tag, nil
}

// WakeMenuURL is the URL the menu button should carry for an origin: the
// splash URL with tag, origin, and relays when the relay is configured,
// the origin itself otherwise. Callers log the origin, never this URL:
// it carries the wake tag.
func WakeMenuURL(origin string) string {
	cfg, ok := loadWakeConfig()
	if !ok || origin == "" {
		return origin
	}
	tag, err := wakeTag()
	if err != nil {
		logger.Warn("Mini App wake tag unavailable: " + err.Error())
		return origin
	}
	q := url.Values{}
	q.Set("tag", tag)
	q.Set("origin", origin)
	q.Set("relays", strings.Join(cfg.relays, ","))
	return cfg.splash + "/?" + q.Encode()
}

// handleWakePing is one wake request arriving over a relay subscription.
// It starts the tunnel exactly like prewarm, subject to the cooldown and
// to the tunnel not already being desired. Reports whether it acted.
func (s *Server) handleWakePing(now time.Time) bool {
	s.wakeMu.Lock()
	if now.Sub(s.lastWake) < wakeCooldown {
		s.wakeMu.Unlock()
		return false
	}
	s.lastWake = now
	s.wakeMu.Unlock()

	s.tunnelMu.Lock()
	desired := s.tunnelDesired
	s.tunnelMu.Unlock()
	if desired {
		return false
	}
	logger.Info("Mini App wake ping received; starting tunnel")
	s.PrewarmTunnel()
	return true
}

// startWakeRelay launches one subscription loop per relay when
// configured. Called from Start; the loops hang off the server context,
// so Close ends them. Several relays because they are volunteers'
// servers with no SLA: any one delivering the event is enough.
func (s *Server) startWakeRelay() {
	cfg, ok := loadWakeConfig()
	if !ok || !TunnelEnabled() {
		return
	}
	tag, err := wakeTag()
	if err != nil {
		logger.Warn("Mini App wake relay disabled: " + err.Error())
		return
	}
	for _, relay := range cfg.relays {
		if u, err := url.Parse(relay); err == nil {
			logger.Info("Mini App wake relay subscribing via " + u.Host)
		}
		go s.wakeRelayLoop(relay, tag)
	}
}

// wakeRelayLoop keeps one relay subscription up with backoff.
func (s *Server) wakeRelayLoop(relay, tag string) {
	backoff := time.Second
	for {
		err := s.wakeSubscribe(relay, tag)
		if s.base.Err() != nil {
			return
		}
		if err != nil {
			host := relay
			if u, perr := url.Parse(relay); perr == nil {
				host = u.Host
			}
			logger.Warn("Mini App wake subscription " + host + ": " + err.Error())
		}
		select {
		case <-s.base.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

// wakeSubscribe is one relay connection: subscribe to the wake kind and
// tag, then read events until the connection dies or the server closes.
// A client ping every 45s keeps NAT and relay idle timers honest; no
// frame at all for 120s means a zombie socket, so it reconnects.
func (s *Server) wakeSubscribe(relay, tag string) error {
	ctx, cancel := context.WithCancel(s.base)
	defer cancel()
	ws, err := dialWakeWS(ctx, relay)
	if err != nil {
		return err
	}
	defer ws.close()
	go func() {
		<-ctx.Done()
		ws.close()
	}()

	req, _ := json.Marshal([]any{"REQ", "ceraa-wake", map[string]any{
		"kinds": []int{wakeEventKind},
		"#t":    []string{tag},
		"since": time.Now().Add(-time.Minute).Unix(),
	}})
	if err := ws.writeText(req); err != nil {
		return err
	}

	go func() {
		ticker := time.NewTicker(45 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := ws.writeFrame(0x9, nil); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		_ = ws.conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		payload, err := ws.readMessage()
		if err != nil {
			if s.base.Err() != nil {
				return nil
			}
			return err
		}
		if validWakeEvent(payload, tag, time.Now()) {
			s.handleWakePing(time.Now())
		}
	}
}

type wakeEvent struct {
	ID        string     `json:"id"`
	Pubkey    string     `json:"pubkey"`
	CreatedAt int64      `json:"created_at"`
	Kind      int        `json:"kind"`
	Tags      [][]string `json:"tags"`
	Content   string     `json:"content"`
	Sig       string     `json:"sig"`
}

// validWakeEvent checks one relay frame is a fresh wake event for this
// install: right kind, our tag, recent timestamp, and an id that is the
// hash of the event as NIP-01 defines. The signature is not re-verified:
// relays validate it before forwarding, the splash signs with a
// throwaway key, and the tag is the credential, so a verified signature
// would prove nothing about the sender that the tag does not.
func validWakeEvent(frame []byte, tag string, now time.Time) bool {
	var msg []json.RawMessage
	if err := json.Unmarshal(frame, &msg); err != nil || len(msg) != 3 {
		return false
	}
	var verb string
	if err := json.Unmarshal(msg[0], &verb); err != nil || verb != "EVENT" {
		return false
	}
	var ev wakeEvent
	if err := json.Unmarshal(msg[2], &ev); err != nil {
		return false
	}
	if ev.Kind != wakeEventKind || len(ev.Pubkey) != 64 || len(ev.Sig) != 128 {
		return false
	}
	if ev.CreatedAt < now.Add(-15*time.Minute).Unix() || ev.CreatedAt > now.Add(5*time.Minute).Unix() {
		return false
	}
	found := false
	for _, t := range ev.Tags {
		if len(t) >= 2 && t[0] == "t" && t[1] == tag {
			found = true
		}
	}
	if !found {
		return false
	}
	serialized, err := json.Marshal([]any{0, ev.Pubkey, ev.CreatedAt, ev.Kind, ev.Tags, ev.Content})
	if err != nil {
		return false
	}
	sum := sha256.Sum256(serialized)
	return hex.EncodeToString(sum[:]) == ev.ID
}

// Minimal RFC 6455 client, stdlib only: the tree vendors no websocket
// library and a wake subscription does not justify one. Client frames
// are masked as the RFC requires; server frames are reassembled across
// fragments, ping is answered, close ends the connection.

type wakeWS struct {
	conn net.Conn
	r    *bufio.Reader
	mu   sync.Mutex // serializes frame writes: REQ, ping, pong
}

func dialWakeWS(ctx context.Context, raw string) (*wakeWS, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if u.Scheme == "wss" {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}
		conn, err = tlsDialer.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	}
	if err != nil {
		return nil, err
	}
	ws := &wakeWS{conn: conn, r: bufio.NewReader(conn)}
	if err := ws.handshake(u); err != nil {
		conn.Close()
		return nil, err
	}
	return ws, nil
}

func (ws *wakeWS) handshake(u *url.URL) error {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	_ = ws.conn.SetDeadline(time.Now().Add(15 * time.Second))
	defer ws.conn.SetDeadline(time.Time{})
	fmt.Fprintf(ws.conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nUser-Agent: ceraa-wake\r\n\r\n", path, u.Host, key)
	resp, err := readHTTPResponseHead(ws.r)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resp, "HTTP/1.1 101") && !strings.HasPrefix(resp, "HTTP/1.0 101") {
		return errors.New("relay refused websocket upgrade: " + firstLine(resp))
	}
	accept := ""
	for _, line := range strings.Split(resp, "\r\n")[1:] {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(name), "Sec-WebSocket-Accept") {
			accept = strings.TrimSpace(value)
		}
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if accept != base64.StdEncoding.EncodeToString(sum[:]) {
		return errors.New("relay websocket accept mismatch")
	}
	return nil
}

func readHTTPResponseHead(r *bufio.Reader) (string, error) {
	var sb strings.Builder
	for sb.Len() < 16*1024 {
		line, err := r.ReadString('\n')
		sb.WriteString(line)
		if err != nil {
			return "", err
		}
		if line == "\r\n" || line == "\n" {
			return sb.String(), nil
		}
	}
	return "", errors.New("relay handshake response too large")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func (ws *wakeWS) close() {
	_ = ws.conn.Close()
}

func (ws *wakeWS) writeText(payload []byte) error {
	return ws.writeFrame(0x1, payload)
}

func (ws *wakeWS) writeFrame(opcode byte, payload []byte) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	header := []byte{0x80 | opcode}
	switch n := len(payload); {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xffff:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	}
	header = append(header, mask[:]...)
	frame := make([]byte, 0, len(header)+len(payload))
	frame = append(frame, header...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	_ = ws.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_, err := ws.conn.Write(frame)
	return err
}

// readMessage returns the next complete text or binary message,
// answering pings along the way.
func (ws *wakeWS) readMessage() ([]byte, error) {
	var assembled []byte
	for {
		fin, opcode, payload, err := ws.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x9: // ping
			_ = ws.writeFrame(0xA, payload)
		case 0xA: // pong: liveness only, deadline already reset by caller loop
		case 0x8:
			return nil, errors.New("relay closed websocket")
		case 0x1, 0x2:
			assembled = append(assembled[:0], payload...)
			if fin {
				return assembled, nil
			}
		case 0x0: // continuation
			assembled = append(assembled, payload...)
			if len(assembled) > 256*1024 {
				return nil, errors.New("relay frame too large")
			}
			if fin {
				return assembled, nil
			}
		}
	}
}

func (ws *wakeWS) readFrame() (bool, byte, []byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(ws.r, head); err != nil {
		return false, 0, nil, err
	}
	fin := head[0]&0x80 != 0
	opcode := head[0] & 0x0f
	masked := head[1]&0x80 != 0
	length := uint64(head[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(ws.r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(ws.r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 256*1024 {
		return false, 0, nil, errors.New("relay frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(ws.r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(ws.r, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}

// RecordedTunnelOrigin is the stable origin a previous run persisted, or
// "" when none. With the wake relay configured the boot path can point
// the menu button at the splash for this origin immediately, before the
// boot handshake finishes: the splash wakes and waits, which is its job.
func RecordedTunnelOrigin() string {
	return recordedTunnelOrigin()
}
