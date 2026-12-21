package miniapp

import (
	"bufio"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setWakeEnv(t *testing.T, splash, relays, wake string) {
	t.Helper()
	t.Setenv("CERAA_WAKE_SPLASH_URL", splash)
	t.Setenv("CERAA_WAKE_RELAYS", relays)
	t.Setenv("CERAA_WAKE", wake)
}

func TestWakeRelayOnByDefault(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	setWakeEnv(t, "", "", "")
	if !WakeRelayConfigured() {
		t.Fatal("wake relay not configured with no splash set: splash must show by default")
	}
	origin := "https://miniapp.abc123.opentunnel.xyz"
	got := WakeMenuURL(origin)
	if !strings.HasPrefix(got, defaultWakeSplash+"/?") {
		t.Fatalf("WakeMenuURL default = %q, want hosted splash", got)
	}
	setWakeEnv(t, "", "", "off")
	if WakeRelayConfigured() {
		t.Fatal("CERAA_WAKE=off must hard-disable the default splash")
	}
	if got := WakeMenuURL(origin); got != origin {
		t.Fatalf("WakeMenuURL disabled = %q, want origin unchanged", got)
	}
}

func TestWakeRelayRefusesBadConfigAndHardOff(t *testing.T) {
	setWakeEnv(t, "http://example.com/splash", "", "")
	if WakeRelayConfigured() {
		t.Fatal("plaintext non-loopback splash must be refused")
	}
	setWakeEnv(t, "https://example.github.io/ceraa-wake", "https://not-a-relay.example", "")
	if WakeRelayConfigured() {
		t.Fatal("relay list with no valid wss entry must disable, not fall back")
	}
	setWakeEnv(t, "https://example.github.io/ceraa-wake", "", "off")
	if WakeRelayConfigured() {
		t.Fatal("CERAA_WAKE=off must hard-disable")
	}
	setWakeEnv(t, "https://example.github.io/ceraa-wake", "wss://relay.example", "")
	if !WakeRelayConfigured() {
		t.Fatal("splash plus valid relay override should enable")
	}
}

func TestWakeMenuURLCarriesTagOriginRelays(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	setWakeEnv(t, "https://example.github.io/ceraa-wake", "", "")
	if !WakeRelayConfigured() {
		t.Fatal("splash alone should enable with default relays")
	}
	origin := "https://miniapp.abc123.opentunnel.xyz"
	raw := WakeMenuURL(origin)
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("menu URL does not parse: %v", err)
	}
	q := u.Query()
	if !wakeTagRe.MatchString(q.Get("tag")) {
		t.Fatalf("tag %q does not match splash shape", q.Get("tag"))
	}
	if q.Get("origin") != origin {
		t.Fatalf("origin param = %q", q.Get("origin"))
	}
	relays := strings.Split(q.Get("relays"), ",")
	if len(relays) != len(defaultWakeRelays) {
		t.Fatalf("relays param = %q, want defaults", q.Get("relays"))
	}
	for _, relay := range relays {
		if !strings.HasPrefix(relay, "wss://") {
			t.Fatalf("default relay %q is not wss", relay)
		}
	}
	// Tag is stable per install.
	if again := WakeMenuURL(origin); again != raw {
		t.Fatalf("menu URL changed between calls: %q vs %q", raw, again)
	}
}

func TestWakePingCooldownAndDesired(t *testing.T) {
	s := New(Config{})
	defer s.baseCancel()
	now := time.Now()
	// Tunnel not desired, listener nil: PrewarmTunnel will try and fail
	// in the background, but the ping itself must act once.
	if !s.handleWakePing(now) {
		t.Fatal("first ping while sleeping should act")
	}
	if s.handleWakePing(now.Add(time.Second)) {
		t.Fatal("ping inside cooldown must be ignored (same event, other relays)")
	}
	// After cooldown, a desired tunnel ignores pings: wake is for
	// sleeping tunnels, and a leaked tag must not extend keep-warm.
	s.tunnelMu.Lock()
	s.tunnelDesired = true
	s.tunnelMu.Unlock()
	if s.handleWakePing(now.Add(wakeCooldown + time.Second)) {
		t.Fatal("ping while tunnel desired must be ignored")
	}
}

func wakeEventFrame(tag string, createdAt int64) []byte {
	pubkey := strings.Repeat("ab", 32)
	tags := [][]string{{"t", tag}}
	serialized, _ := json.Marshal([]any{0, pubkey, createdAt, wakeEventKind, tags, "wake"})
	sum := sha256.Sum256(serialized)
	frame, _ := json.Marshal([]any{"EVENT", "ceraa-wake", map[string]any{
		"id": hex.EncodeToString(sum[:]), "pubkey": pubkey,
		"created_at": createdAt, "kind": wakeEventKind,
		"tags": tags, "content": "wake", "sig": strings.Repeat("cd", 64),
	}})
	return frame
}

func TestValidWakeEvent(t *testing.T) {
	tag := "ceraa-wake-0123456789abcdef0123456789abcdef0123"
	now := time.Now()
	if !validWakeEvent(wakeEventFrame(tag, now.Unix()), tag, now) {
		t.Fatal("fresh event with our tag must validate")
	}
	if validWakeEvent(wakeEventFrame("ceraa-wake-ffffffffffffffffffffffffffffffffffff", now.Unix()), tag, now) {
		t.Fatal("event with another install's tag must not validate")
	}
	if validWakeEvent(wakeEventFrame(tag, now.Add(-time.Hour).Unix()), tag, now) {
		t.Fatal("stale event must not validate")
	}
	if validWakeEvent([]byte(`["EOSE","ceraa-wake"]`), tag, now) {
		t.Fatal("non-event frame must not validate")
	}
}

// Fake relay: websocket upgrade, read the REQ, then push a wrong-tag
// event, a stale event, and a valid one. Only the valid one may wake.
func TestWakeSubscribeFakeRelay(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	tag := "ceraa-wake-0123456789abcdef0123456789abcdef0123"
	var sawREQ atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(sum[:]))
		rw.Flush()
		payload := readTestFrame(t, rw.Reader)
		var req []json.RawMessage
		if err := json.Unmarshal(payload, &req); err != nil || len(req) != 3 {
			t.Errorf("REQ frame malformed: %s", payload)
			return
		}
		var filter struct {
			Kinds []int    `json:"kinds"`
			Tags  []string `json:"#t"`
		}
		if err := json.Unmarshal(req[2], &filter); err != nil ||
			len(filter.Kinds) != 1 || filter.Kinds[0] != wakeEventKind ||
			len(filter.Tags) != 1 || filter.Tags[0] != tag {
			t.Errorf("REQ filter = %s, want kind %d tag %s", req[2], wakeEventKind, tag)
			return
		}
		sawREQ.Store(true)
		now := time.Now()
		writeTestFrame(rw, wakeEventFrame("ceraa-wake-ffffffffffffffffffffffffffffffffffff", now.Unix()))
		writeTestFrame(rw, wakeEventFrame(tag, now.Add(-time.Hour).Unix()))
		writeTestFrame(rw, wakeEventFrame(tag, now.Unix()))
		rw.Flush()
		// Hold the socket until the client goes away.
		_, _ = io.Copy(io.Discard, rw.Reader)
	}))
	defer srv.Close()

	s := New(Config{})
	defer s.baseCancel()
	relay := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	done := make(chan error, 1)
	go func() { done <- s.wakeSubscribe(relay, tag) }()

	deadline := time.Now().Add(5 * time.Second)
	acted := false
	for time.Now().Before(deadline) {
		s.wakeMu.Lock()
		acted = !s.lastWake.IsZero()
		s.wakeMu.Unlock()
		if acted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawREQ.Load() {
		t.Fatal("fake relay never saw the REQ subscription")
	}
	if !acted {
		t.Fatal("valid wake event never reached handleWakePing")
	}
	s.baseCancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("subscription did not end on shutdown")
	}
}

func readTestFrame(t *testing.T, r *bufio.Reader) []byte {
	t.Helper()
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		t.Errorf("read frame head: %v", err)
		return nil
	}
	length := uint64(head[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		_, _ = io.ReadFull(r, ext[:])
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		_, _ = io.ReadFull(r, ext[:])
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if head[1]&0x80 != 0 {
		_, _ = io.ReadFull(r, mask[:])
	}
	payload := make([]byte, length)
	_, _ = io.ReadFull(r, payload)
	if head[1]&0x80 != 0 {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload
}

func writeTestFrame(w *bufio.ReadWriter, payload []byte) {
	header := []byte{0x81}
	switch n := len(payload); {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xffff:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		header = append(header, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	}
	_, _ = w.Write(header)
	_, _ = w.Write(payload)
}
