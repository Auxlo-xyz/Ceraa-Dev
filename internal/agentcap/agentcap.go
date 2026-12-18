// Package agentcap is the scoped capability an agent shell carries instead
// of an unauthenticated admin CLI. The daemon mints a short-lived token
// per shell call, bound to one session and a small op set; the CLI
// presents it over the session socket and the daemon, which holds the
// registry in memory, decides. The token alone grants nothing: it cannot
// be widened, replayed against another session, or used after expiry,
// and minting is not a socket op, so a shell cannot ask for a bigger one.
package agentcap

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"

	"ceraa/internal/paths"
)

// Ops a capability may carry. Everything else an agent shell asks the CLI
// for (secret, mcp, undo, config, session listing) is denied outright:
// those belong to the operator, or to owner-approved tools.
const (
	OpExportOwn    = "sessions.export.own"
	OpImportDryRun = "sessions.import.dry-run"
	OpImport       = "sessions.import"
)

// EnvName is the variable the harness stamps into agent shells.
const EnvName = "CERAA_AGENT_CAP"

const ttl = time.Hour

type capability struct {
	session string
	ops     map[string]bool
	expires time.Time
}

var (
	mu       sync.Mutex
	registry = map[string]capability{}
)

// OpsForScope is the op set a run scope earns. Owner scope may also run a
// real import (the prompt recipe already requires the user to agree to an
// overwrite first); any other scope, group members included, may export
// its own session and dry-run an import, nothing more.
func OpsForScope(scope string) []string {
	if scope == "owner" {
		return []string{OpExportOwn, OpImportDryRun, OpImport}
	}
	return []string{OpExportOwn, OpImportDryRun}
}

// Mint creates a capability for one session and returns the token to
// stamp into the shell. Only the hash is kept.
func Mint(session, scope string) string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	token := hex.EncodeToString(raw)
	ops := map[string]bool{}
	for _, op := range OpsForScope(scope) {
		ops[op] = true
	}
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	for k, c := range registry {
		if now.After(c.expires) {
			delete(registry, k)
		}
	}
	registry[hash(token)] = capability{session: session, ops: ops, expires: now.Add(ttl)}
	return token
}

func hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Check reports whether token grants op against target. Export is bound
// to the capability's own session; import ops name no target session.
func Check(token, op, target string) bool {
	if token == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	c, ok := registry[hash(token)]
	if !ok || time.Now().After(c.expires) || !c.ops[op] {
		return false
	}
	if op == OpExportOwn {
		return target != "" && target == c.session
	}
	return true
}

// CheckViaSocket asks the daemon whether token grants op. The CLI runs in
// its own process and holds no registry; a daemon that does not answer
// means no grant, never a fallback to trusting the token's shape.
func CheckViaSocket(token, op, target string) bool {
	conn, err := net.DialTimeout("unix", paths.SocketPath(), time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	header, _ := json.Marshal(map[string]string{
		"op": "cap-check", "name": token, "path": op, "id": target,
	})
	frame := make([]byte, 4+len(header))
	frame[0] = byte(len(header) >> 24)
	frame[1] = byte(len(header) >> 16)
	frame[2] = byte(len(header) >> 8)
	frame[3] = byte(len(header))
	copy(frame[4:], header)
	if _, err := conn.Write(frame); err != nil {
		return false
	}
	var lenBuf [4]byte
	if _, err := readFull(conn, lenBuf[:]); err != nil {
		return false
	}
	n := int(lenBuf[0])<<24 | int(lenBuf[1])<<16 | int(lenBuf[2])<<8 | int(lenBuf[3])
	if n <= 0 || n > 1<<20 {
		return false
	}
	body := make([]byte, n)
	if _, err := readFull(conn, body); err != nil {
		return false
	}
	var resp struct {
		OK    bool `json:"ok"`
		Found bool `json:"found"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return false
	}
	return resp.OK && resp.Found
}

func readFull(conn net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if err != nil {
			return total, fmt.Errorf("read: %w", err)
		}
	}
	return total, nil
}

// Session returns the session a capability is bound to, when the token
// is live. The socket layer uses it to scope document reads to the
// capability's own session without widening the op set.
func Session(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	mu.Lock()
	defer mu.Unlock()
	c, ok := registry[hash(token)]
	if !ok || time.Now().After(c.expires) {
		return "", false
	}
	return c.session, true
}
