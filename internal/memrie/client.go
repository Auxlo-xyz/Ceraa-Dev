// Package memrie is the Ceraa client for the Memrie memory engine
// sidecar. Memrie owns claims, bond, matching, hot delta, notes and
// episodes behind a stdio JSON-lines protocol (protocol 1); Ceraa
// keeps its Markdown/JSONL stores as the fallback and the rollback
// path. Every call here degrades: an absent binary, a crash, a
// timeout or a protocol mismatch returns an error the caller turns
// into the old behaviour, never a blocked turn.
package memrie

import (
	"bufio"
	"ceraa/internal/envs"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/logger"
)

// Mode is the cutover flag. CERAA_MEMORY_ENGINE selects it:
//   - off:    never spawn Memrie, old stores only (rollback).
//   - shadow: dual-run, inject the old blocks, log the diffs.
//   - memrie: inject Memrie blocks, old stores stay as fallback.
//
// Shadow is the default so a fresh install measures the engine
// before trusting it; the flip to memrie is one env var, and the
// flip back is the same var.
type Mode string

const (
	ModeOff    Mode = "off"
	ModeShadow Mode = "shadow"
	ModeEngine Mode = "memrie"
)

func ModeFromEnv() Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(envs.Raw("CERAA_MEMORY_ENGINE")))) {
	case ModeOff, "legacy", "none":
		return ModeOff
	case ModeEngine, "on", "cutover":
		return ModeEngine
	default:
		return ModeShadow
	}
}

func legModeEnv(key string) string {
	if strings.EqualFold(strings.TrimSpace(envs.Raw(key)), "active") {
		return "active"
	}
	return "shadow"
}

// RequiredCapabilities are the protocol methods this client calls.
// Hello must advertise every one; a sidecar missing any is version
// skew and degrades to the old stores instead of failing mid-turn
// on the first call that needs the missing method.
var RequiredCapabilities = []string{
	"hello", "match", "bond", "hot_delta", "harvest", "forget",
	"recall", "feedback", "doctor", "stats", "consolidate",
	"claim", "bond_manual", "note", "episode", "export", "media_put",
}

// checkCapabilities returns the first required capability hello did
// not advertise, or "" when the sidecar covers the client.
func checkCapabilities(hello Hello) string {
	have := make(map[string]bool, len(hello.Capabilities))
	for _, c := range hello.Capabilities {
		have[c] = true
	}
	for _, want := range RequiredCapabilities {
		if !have[want] {
			return want
		}
	}
	return ""
}

// sidecarEnv is the scrubbed environment the engine child receives:
// a whitelist, never the daemon's full environment. The bot token
// and every other CERAA secret stay out; only process basics, the
// leg gates, and the engine's own documented embedder settings ride.
func sidecarEnv() []string {
	env := make([]string, 0, 20)
	for _, key := range []string{
		"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "TERM", "TZ",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		// The engine's own embedder configuration, when the
		// operator set it for the engine.
		"MEMRIE_EMBEDDER", "GOOGLE_EMBED_MODEL",
		"GOOGLE_API_KEY", "OPENAI_API_KEY",
		"OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_MODEL_EMBED",
	} {
		if v, ok := envs.Lookup(key); ok {
			env = append(env, key+"="+v)
		}
	}
	// Next-four leg gates: shadow unless the operator activates a
	// leg after its soak gate passes.
	return append(env,
		"MEMRIE_EDGE_MODE="+legModeEnv("CERAA_MEMRIE_EDGE_MODE"),
		"MEMRIE_ALIAS_MODE="+legModeEnv("CERAA_MEMRIE_ALIAS_MODE"),
		"MEMRIE_FEEDBACK_MODE="+legModeEnv("CERAA_MEMRIE_FEEDBACK_MODE"),
	)
}

// ProtocolVersion is the sidecar protocol this client speaks. A
// hello that names anything else degrades to the old stores.
const ProtocolVersion = 1

const (
	defaultTimeout   = 1500 * time.Millisecond
	backoffBase      = time.Second
	backoffCap       = 30 * time.Second
	maxResponseBytes = 4 << 20
)

// DBPath is the engine database: CERAA_MEMRIE_DB overrides, else
// memrie.db beside claims.jsonl so one data root holds both.
func DBPath() string {
	if f := strings.TrimSpace(envs.Raw("CERAA_MEMRIE_DB")); f != "" {
		return f
	}
	return filepath.Join(filepath.Dir(config.ClaimsFile()), "memrie.db")
}

// helloDeadline bounds spawn+hello on a turn. The background
// kick normally warms the engine first; an explicit timeout env
// wins so operators can tighten it.
func helloDeadline() time.Duration {
	if strings.TrimSpace(envs.Raw("CERAA_MEMRIE_TIMEOUT_MS")) != "" {
		return callTimeout()
	}
	return 2 * time.Second
}

func callTimeout() time.Duration {
	if v := strings.TrimSpace(envs.Raw("CERAA_MEMRIE_TIMEOUT_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return defaultTimeout
}

// Hit is one matched memory from the engine.
type Hit struct {
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	Text       string  `json:"text"`
	Scope      string  `json:"scope"`
	Status     string  `json:"status"`
	Score      float64 `json:"score"`
	Source     string  `json:"source"`
	Session    string  `json:"session"`
	AuthorID   string  `json:"author_id,omitempty"`
	RecordedAt int64   `json:"recorded_at"`
	// Media rides media descriptor claims only (Memrie 0.7.0);
	// older engines and ordinary claims leave it nil.
	Media *MediaRef `json:"media,omitempty"`
	// Temporal validity window (Memrie 0.8.0); Historical marks
	// as-of hits, Leg names the admitting leg (lexical, semantic,
	// entity, edge).
	ValidFrom  int64  `json:"valid_from,omitempty"`
	ValidTo    int64  `json:"valid_to,omitempty"`
	Historical bool   `json:"historical,omitempty"`
	Leg        string `json:"leg,omitempty"`
	// Entity is the normalized entity a claim hit is about
	// (generic "user" excluded); empty for notes, episodes, and
	// older engines. Feeds the session entity hint carry.
	Entity string `json:"entity,omitempty"`
}

// EntityHint is the session's current entity plus turns since
// it was last the top hit. The engine applies a soft decaying
// prior behind its shadow gate; empty Entity sends nothing, so
// older engines never see unknown params.
type EntityHint struct {
	Entity   string
	TurnsAgo int
}

func (h EntityHint) params() map[string]any {
	if h.Entity == "" {
		return nil
	}
	turns := h.TurnsAgo
	if turns < 0 {
		turns = 0
	}
	return map[string]any{"entity_hint": h.Entity, "entity_hint_turns_ago": turns}
}

type MatchResult struct {
	Hits   []Hit  `json:"hits"`
	Text   string `json:"text"`
	Tokens int    `json:"tokens"`
	// ShadowEdgeHits are context-linker neighbours the engine
	// would add in active edge mode; reported, never injected,
	// while the edge leg is in shadow.
	ShadowEdgeHits []Hit `json:"shadow_edge_hits,omitempty"`
	Historical     bool  `json:"historical,omitempty"`
}

type BondResult struct {
	Text      string `json:"text"`
	Hash      string `json:"hash"`
	Tokens    int    `json:"tokens"`
	Watermark int64  `json:"watermark"`
}

type HotDeltaResult struct {
	Text   string `json:"text"`
	Tokens int    `json:"tokens"`
	// Claims carry the overlay ids plus, when the engine stamps
	// them, the kind/status/scope the shadow classifier needs.
	// Absent stamps stay empty and classify as unknown, never
	// as a fabricated scope.
	Claims []struct {
		ID     string `json:"id"`
		Kind   string `json:"kind"`
		Text   string `json:"text"`
		Status string `json:"status"`
		Scope  string `json:"scope"`
	} `json:"claims"`
}

type Hello struct {
	Protocol     int      `json:"protocol"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

// Client supervises one sidecar process. Calls are serialized on
// the pipe; a failure kills the process (the pipe may be desynced)
// and arms an exponential backoff before the next spawn attempt, so
// a crash-looping engine costs one failed call per backoff window,
// not one per turn.
type Client struct {
	bin string
	db  string

	mu        sync.Mutex
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *bufio.Reader
	nextID    int64
	failures  int
	retryAt   time.Time
	lastError string
	hello     *Hello
	// spawn is a seam for tests.
	spawn func() (*exec.Cmd, io.WriteCloser, io.ReadCloser, error)
}

func NewClient(bin, db string) *Client {
	if db == "" {
		db = DBPath()
	}
	return &Client{bin: bin, db: db}
}

// Status is the doctor/health view: mode, binary, last failure.
type Status struct {
	Mode      Mode
	Bin       string
	DB        string
	Running   bool
	Version   string
	Protocol  int
	LastError string
	RetryIn   time.Duration
}

func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := Status{Mode: ModeFromEnv(), Bin: c.bin, DB: c.db, Running: c.cmd != nil, LastError: c.lastError}
	if c.hello != nil {
		st.Version = c.hello.Version
		st.Protocol = c.hello.Protocol
	}
	if d := time.Until(c.retryAt); d > 0 {
		st.RetryIn = d
	}
	return st
}

// ErrDegraded marks every failure the caller should treat as
// "use the old stores", which is all of them.
var ErrDegraded = errors.New("memrie degraded")

func (c *Client) failLocked(err error) error {
	c.teardownLocked()
	c.failures++
	backoff := backoffBase << min(c.failures-1, 5)
	if backoff > backoffCap {
		backoff = backoffCap
	}
	c.retryAt = time.Now().Add(backoff)
	c.lastError = err.Error()
	logger.Get().Info(fmt.Sprintf("memrie: degraded (%v); old memory stores serve, retry in %s", err, backoff))
	return fmt.Errorf("%w: %v", ErrDegraded, err)
}

func (c *Client) teardownLocked() {
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		go func(cmd *exec.Cmd) { _ = cmd.Wait() }(c.cmd)
	}
	c.cmd, c.stdin, c.stdout, c.hello = nil, nil, nil, nil
}

// Close stops the sidecar. Safe to call repeatedly.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.teardownLocked()
}

func (c *Client) startLocked(ctx context.Context) error {
	if c.cmd != nil {
		return nil
	}
	if c.bin == "" {
		return c.failLocked(errors.New("memrie binary not resolved"))
	}
	if wait := time.Until(c.retryAt); wait > 0 {
		return fmt.Errorf("%w: backing off %s after %s", ErrDegraded, wait.Round(time.Millisecond), c.lastError)
	}
	spawn := c.spawn
	if spawn == nil {
		spawn = func() (*exec.Cmd, io.WriteCloser, io.ReadCloser, error) {
			if err := os.MkdirAll(filepath.Dir(c.db), 0o755); err != nil {
				return nil, nil, nil, err
			}
			cmd := exec.Command(c.bin, "engine", "--db", c.db)
			cmd.Env = sidecarEnv()
			cmd.Stderr = os.Stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				return nil, nil, nil, err
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return nil, nil, nil, err
			}
			if err := cmd.Start(); err != nil {
				return nil, nil, nil, err
			}
			return cmd, stdin, stdout, nil
		}
	}
	cmd, stdin, stdout, err := spawn()
	if err != nil {
		return c.failLocked(fmt.Errorf("spawn %s: %w", c.bin, err))
	}
	c.cmd, c.stdin = cmd, stdin
	c.stdout = bufio.NewReaderSize(stdout, 64<<10)
	var hello Hello
	if err := c.callLocked(ctx, helloDeadline(), "hello", nil, &hello); err != nil {
		return err // callLocked already armed the backoff
	}
	if hello.Protocol != ProtocolVersion {
		return c.failLocked(fmt.Errorf("protocol mismatch: engine speaks %d, client speaks %d", hello.Protocol, ProtocolVersion))
	}
	if missing := checkCapabilities(hello); missing != "" {
		return c.failLocked(fmt.Errorf("capability mismatch: engine %s does not advertise %q", hello.Version, missing))
	}
	c.hello = &hello
	c.failures = 0
	c.lastError = ""
	return nil
}

type wireRequest struct {
	ID     int64          `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

type wireResponse struct {
	ID     int64           `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

// Call runs one protocol method under the degrade deadline. The
// deadline is the contract: memory never blocks a turn past it.
func (c *Client) Call(ctx context.Context, method string, params map[string]any, out any) error {
	return c.call(ctx, callTimeout(), method, params, out)
}

// CallLong is Call with an explicit deadline, for migration and
// consolidation where the caller is background work, not a turn.
func (c *Client) CallLong(ctx context.Context, timeout time.Duration, method string, params map[string]any, out any) error {
	return c.call(ctx, timeout, method, params, out)
}

func (c *Client) call(ctx context.Context, timeout time.Duration, method string, params map[string]any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.startLocked(ctx); err != nil {
		return err
	}
	return c.callLocked(ctx, timeout, method, params, out)
}

func (c *Client) callLocked(ctx context.Context, timeout time.Duration, method string, params map[string]any, out any) error {
	c.nextID++
	id := c.nextID
	line, err := json.Marshal(wireRequest{ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	type outcome struct {
		resp wireResponse
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		if _, err := c.stdin.Write(append(line, '\n')); err != nil {
			done <- outcome{err: fmt.Errorf("write: %w", err)}
			return
		}
		raw, err := readLine(c.stdout, maxResponseBytes)
		if err != nil {
			done <- outcome{err: fmt.Errorf("read: %w", err)}
			return
		}
		var resp wireResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			done <- outcome{err: fmt.Errorf("bad response line: %w", err)}
			return
		}
		done <- outcome{resp: resp}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return c.failLocked(fmt.Errorf("%s: %w", method, ctx.Err()))
	case <-timer.C:
		// A late answer would desync the pipe; kill and respawn.
		return c.failLocked(fmt.Errorf("%s: timeout after %s", method, timeout))
	case o := <-done:
		if o.err != nil {
			return c.failLocked(fmt.Errorf("%s: %w", method, o.err))
		}
		if o.resp.ID != id {
			return c.failLocked(fmt.Errorf("%s: response id %d, want %d", method, o.resp.ID, id))
		}
		if !o.resp.OK {
			// A method error is the engine answering, not dying:
			// keep the process, surface the error.
			return fmt.Errorf("memrie %s: %s", method, o.resp.Error)
		}
		if out != nil && len(o.resp.Result) > 0 {
			if err := json.Unmarshal(o.resp.Result, out); err != nil {
				return c.failLocked(fmt.Errorf("%s: decode result: %w", method, err))
			}
		}
		return nil
	}
}

func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > limit {
			return nil, fmt.Errorf("response over %d bytes", limit)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, err
	}
}

// Typed calls. Scope is the Ceraa privacy scope verbatim (owner,
// shared, telegram-group:<id>, none): the engine filters in SQL
// before ranking, so isolation matches the old stores.

func (c *Client) Match(ctx context.Context, query, scope, tier, session string, shown []string) (MatchResult, error) {
	return c.MatchHint(ctx, query, scope, tier, session, shown, EntityHint{})
}

// MatchHint is Match with a session entity hint for pronoun
// follow-ups; the engine prior stays shadow-gated engine-side.
func (c *Client) MatchHint(ctx context.Context, query, scope, tier, session string, shown []string, hint EntityHint) (MatchResult, error) {
	params := map[string]any{
		"query": query, "scope": scope, "tier": tier, "session": session, "shown": shown,
	}
	for k, v := range hint.params() {
		params[k] = v
	}
	var out MatchResult
	err := c.Call(ctx, "match", params, &out)
	return out, err
}

func (c *Client) Bond(ctx context.Context, scope, tier string) (BondResult, error) {
	var out BondResult
	err := c.Call(ctx, "bond", map[string]any{"scope": scope, "tier": tier}, &out)
	return out, err
}

func (c *Client) HotDelta(ctx context.Context, scope, tier string, sinceMs int64, shown []string) (HotDeltaResult, error) {
	var out HotDeltaResult
	err := c.Call(ctx, "hot_delta", map[string]any{
		"scope": scope, "tier": tier, "since": sinceMs, "shown": shown,
	}, &out)
	return out, err
}

// Harvest mirrors one compaction summary into the engine.
// authorID is the speaker when the caller knows it ("" when it
// does not); the engine stamps it on the harvested claims without
// widening their scope.
func (c *Client) Harvest(ctx context.Context, session, scope, summary, authorID string) (map[string]any, error) {
	params := map[string]any{
		"session": session, "scope": scope, "summary": summary,
	}
	if authorID != "" {
		params["author_id"] = authorID
	}
	var out map[string]any
	err := c.CallLong(ctx, 30*time.Second, "harvest", params, &out)
	return out, err
}

func (c *Client) Forget(ctx context.Context, scope, idOrText string) (map[string]any, error) {
	var out map[string]any
	err := c.Call(ctx, "forget", map[string]any{"scope": scope, "id_or_text": idOrText}, &out)
	return out, err
}

func (c *Client) Recall(ctx context.Context, query, scope, tier string) (MatchResult, error) {
	return c.RecallHint(ctx, query, scope, tier, EntityHint{})
}

// RecallHint is Recall with a session entity hint.
func (c *Client) RecallHint(ctx context.Context, query, scope, tier string, hint EntityHint) (MatchResult, error) {
	return c.recallAsOfHint(ctx, query, scope, tier, 0, false, hint)
}

// RecallAsOf asks what was valid at asOfMs (0 = current). History
// explicitly includes forgotten claims, labelled forgotten.
func (c *Client) RecallAsOf(ctx context.Context, query, scope, tier string, asOfMs int64, history bool) (MatchResult, error) {
	return c.recallAsOfHint(ctx, query, scope, tier, asOfMs, history, EntityHint{})
}

func (c *Client) recallAsOfHint(ctx context.Context, query, scope, tier string, asOfMs int64, history bool, hint EntityHint) (MatchResult, error) {
	params := map[string]any{"query": query, "scope": scope, "tier": tier}
	for k, v := range hint.params() {
		params[k] = v
	}
	if asOfMs > 0 {
		params["as_of"] = asOfMs
		params["history"] = history
	}
	var out MatchResult
	err := c.Call(ctx, "recall", params, &out)
	return out, err
}

// Feedback records a retrieval outcome (cited, opened, corrected)
// for ranking feedback. Degrades silently like every call.
func (c *Client) Feedback(ctx context.Context, scope, memoryID, outcome string) error {
	var out map[string]any
	return c.Call(ctx, "feedback", map[string]any{
		"scope": scope, "memory_id": memoryID, "outcome": outcome,
	}, &out)
}

func (c *Client) Doctor(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Call(ctx, "doctor", nil, &out)
	return out, err
}

func (c *Client) Stats(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.Call(ctx, "stats", nil, &out)
	return out, err
}

// Consolidate runs the engine maintenance pass. Verified against
// the engine source: it writes only inside its own database
// (bond_docs generated cores, FTS/vector pruning, exact-duplicate
// supersession) and never touches bond.md or the notes tree, so
// shadow mode may run it for comparison while the old store keeps
// sole ownership of the files. Background work, hence CallLong:
// vector backfill is bounded but not turn-shaped.
func (c *Client) Consolidate(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.CallLong(ctx, 2*time.Minute, "consolidate", nil, &out)
	return out, err
}
