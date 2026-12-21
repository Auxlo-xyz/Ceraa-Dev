package memrie

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ceraa/internal/logger"
)

// Dual-write reconciliation. Harvest and forget mirrors used to be
// fire-and-forget: async, errors swallowed, no-op before a client
// connected. In cutover a dropped forget resurrects the claim in
// recall while the tool reported forgotten. Every mirror now lands
// in a durable outbox beside the database first, then a flush
// delivers it with bounded retry; an op leaves the outbox only
// after the engine accepts it. A mirror queued before any client
// exists flushes when one connects (Shared triggers a flush).

type dualOp struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"` // harvest | forget
	Session  string `json:"session,omitempty"`
	Scope    string `json:"scope"`
	Summary  string `json:"summary,omitempty"`
	AuthorID string `json:"author_id,omitempty"`
	IDOrText string `json:"id_or_text,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
}

var dualMu sync.Mutex

// dualRetryDelays bounds one flush's retries per op. A var so tests
// do not sleep through production backoff.
var dualRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

// DualWritePath is the outbox file beside the engine database.
func DualWritePath() string {
	return filepath.Join(filepath.Dir(DBPath()), "memrie-dualwrite.jsonl")
}

func dualOpID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("dual-%d", time.Now().UnixNano())
	}
	return "dual-" + hex.EncodeToString(b[:])
}

// queueDual appends one mirror op durably, then kicks a flush.
func queueDual(op dualOp) {
	if ModeFromEnv() == ModeOff {
		return
	}
	op.ID = dualOpID()
	dualMu.Lock()
	err := appendDualOp(op)
	dualMu.Unlock()
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie dual-write queue failed (%s): %v", op.Kind, err))
		return
	}
	go FlushDualWrites()
}

func appendDualOp(op dualOp) error {
	path := DualWritePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(op)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

func readDualOps() []dualOp {
	raw, err := os.ReadFile(DualWritePath())
	if err != nil {
		return nil
	}
	var ops []dualOp
	for _, line := range splitLines(string(raw)) {
		if line == "" {
			continue
		}
		var op dualOp
		if json.Unmarshal([]byte(line), &op) == nil && op.Kind != "" {
			ops = append(ops, op)
		}
	}
	return ops
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func writeDualOps(ops []dualOp) error {
	path := DualWritePath()
	if len(ops) == 0 {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	for _, op := range ops {
		raw, err := json.Marshal(op)
		if err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.Write(append(raw, '\n')); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var dualFlushing sync.Mutex

// FlushDualWrites delivers queued mirrors to the shared client,
// retrying each with backoff. Ops that still fail stay queued for
// the next flush; nothing is dropped silently. No client yet means
// the queue simply waits: migration plus the next flush converge.
func FlushDualWrites() {
	if ModeFromEnv() == ModeOff {
		return
	}
	if !dualFlushing.TryLock() {
		return
	}
	defer dualFlushing.Unlock()
	sharedMu.Lock()
	client := sharedClient
	sharedMu.Unlock()
	if client == nil {
		return
	}
	dualMu.Lock()
	ops := readDualOps()
	dualMu.Unlock()
	if len(ops) == 0 {
		return
	}
	var remaining []dualOp
	for _, op := range ops {
		if err := deliverDual(client, op); err != nil {
			op.Attempts++
			logger.Get().Info(fmt.Sprintf("memrie dual-write %s still queued after %d attempt(s): %v", op.Kind, op.Attempts, err))
			remaining = append(remaining, op)
		}
	}
	dualMu.Lock()
	// Preserve ops queued while this flush was delivering.
	current := readDualOps()
	seen := map[string]bool{}
	for _, op := range ops {
		seen[op.ID] = true
	}
	for _, op := range current {
		if !seen[op.ID] {
			remaining = append(remaining, op)
		}
	}
	err := writeDualOps(remaining)
	dualMu.Unlock()
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie dual-write outbox rewrite failed: %v", err))
	}
}

func deliverDual(client *Client, op dualOp) error {
	var err error
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		switch op.Kind {
		case "harvest":
			_, err = client.Harvest(ctx, op.Session, op.Scope, op.Summary, op.AuthorID)
		case "forget":
			_, err = client.Forget(ctx, op.Scope, op.IDOrText)
		default:
			cancel()
			return fmt.Errorf("unknown dual-write kind %q", op.Kind)
		}
		cancel()
		if err == nil {
			return nil
		}
		if attempt >= len(dualRetryDelays) {
			return err
		}
		time.Sleep(dualRetryDelays[attempt])
	}
}

// PendingDualWrites counts queued mirrors, for doctor and tests.
func PendingDualWrites() int {
	dualMu.Lock()
	defer dualMu.Unlock()
	return len(readDualOps())
}
