// Package auditlog is Ceraa's append-only audit trail: who asked for a run,
// which tools ran and how they ended, which permission decisions were made,
// and which configuration, group, schedule and secret-metadata changes
// landed. It is the record a business admin exports to answer "who did
// what, when" without handing over transcripts.
//
// Records are JSON lines in <data dir>/audit/audit.jsonl (0600 inside a
// 0700 directory), hash-chained: every record carries the previous
// record's sha256, so editing, deleting or reordering a retained record
// breaks verification from that point on. The chain is tamper-evident, not
// tamper-proof: someone with write access to the whole directory can
// rewrite the file and recompute the chain, which is why the head hash is
// worth copying somewhere else (ceraa audit verify prints it).
//
// Nothing raw lands here. Prompts and tool arguments are stored as a
// redacted, truncated preview plus a hash of the redacted form; secret
// values never appear at all, only secret names and lengths. Every field
// passes the shared redactor on the way in, so a caller that hands over an
// error quoting a credential cannot persist it.
//
// The active file rotates at CERAA_AUDIT_MAX_BYTES (default 16 MiB, 0
// disables) into timestamped segments beside it; the chain continues
// across segments. Segments older than CERAA_AUDIT_RETENTION_DAYS
// (default 365, 0 keeps forever) are pruned at rotation. Verification
// anchors on the oldest retained record, whose prev_hash names a pruned
// predecessor. CERAA_AUDIT_FILE overrides the active file path;
// CERAA_AUDIT_DISABLED=1 turns recording off (exports then read whatever
// history exists).
package auditlog

import (
	"bufio"
	"ceraa/internal/envs"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"ceraa/harness/redact"
	"ceraa/internal/paths"
)

// Actor identifies who an event is attributed to. ID is the transport
// identity (a Telegram user id, "local" for the operator's own terminal),
// Role is owner, member or operator, Source is the surface it arrived on
// (telegram, miniapp, cli, scheduler, subagent, config, secret, ...).
type Actor struct {
	ID     string `json:"id,omitempty"`
	Role   string `json:"role,omitempty"`
	Source string `json:"source,omitempty"`
}

// Event is one audit record. Seq, Time, PrevHash and Hash are assigned by
// Record; callers fill the rest.
type Event struct {
	Seq        int64             `json:"seq"`
	Time       time.Time         `json:"time"`
	Type       string            `json:"type"`
	Actor      Actor             `json:"actor"`
	Scope      string            `json:"scope,omitempty"`
	ChatID     string            `json:"chat_id,omitempty"`
	SessionID  string            `json:"session_id,omitempty"`
	RunID      string            `json:"run_id,omitempty"`
	Tool       string            `json:"tool,omitempty"`
	Outcome    string            `json:"outcome,omitempty"`
	DurationMS int64             `json:"duration_ms,omitempty"`
	Summary    string            `json:"summary,omitempty"`
	Detail     map[string]string `json:"detail,omitempty"`
	PrevHash   string            `json:"prev_hash,omitempty"`
	Hash       string            `json:"hash"`
}

// Filter narrows a read or export. Limit keeps the most recent matches,
// returned in chronological order; zero means no limit. Scope matches
// exactly, so a group-scoped export can never carry owner events.
type Filter struct {
	Since     time.Time
	Until     time.Time
	Type      string
	ActorID   string
	Scope     string
	SessionID string
	Limit     int
}

func (f Filter) matches(e Event) bool {
	if !f.Since.IsZero() && e.Time.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && e.Time.After(f.Until) {
		return false
	}
	if f.Type != "" && e.Type != f.Type {
		return false
	}
	if f.ActorID != "" && e.Actor.ID != f.ActorID {
		return false
	}
	if f.Scope != "" && e.Scope != f.Scope {
		return false
	}
	if f.SessionID != "" && e.SessionID != f.SessionID {
		return false
	}
	return true
}

const (
	defaultMaxBytes      = 16 << 20
	defaultRetentionDays = 365
	maxSummaryRunes      = 512
	maxFieldRunes        = 128
	maxDetailEntries     = 16
	maxDetailValueRunes  = 256
)

// Path is the active audit file: CERAA_AUDIT_FILE when set, else
// <data dir>/audit/audit.jsonl. Resolved per call, never cached, so a
// changed CERAA_HOME takes effect immediately.
func Path() string {
	if override := strings.TrimSpace(envs.Raw("CERAA_AUDIT_FILE")); override != "" {
		return override
	}
	return filepath.Join(paths.DataDir(), "audit", "audit.jsonl")
}

// Disabled reports whether recording is switched off.
func Disabled() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Raw("CERAA_AUDIT_DISABLED"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func maxBytes() int64 {
	if raw := strings.TrimSpace(envs.Raw("CERAA_AUDIT_MAX_BYTES")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return defaultMaxBytes
}

func retentionDays() int {
	if raw := strings.TrimSpace(envs.Raw("CERAA_AUDIT_RETENTION_DAYS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return defaultRetentionDays
}

// Preview renders text safe to store: credential shapes and registered
// secret values masked, whitespace collapsed, truncated to limit runes.
func Preview(text string, limit int) string {
	clean := strings.Join(strings.Fields(redact.SecretsInText(text)), " ")
	return truncateRunes(clean, limit)
}

// HashText is a short sha256 fingerprint of text, for correlating a
// preview with the full prompt or argument set it came from.
func HashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}

// internalArgKeys are stamped by the runner, not chosen by the model; they
// name local paths and scopes and add nothing an audit reader needs.
var internalArgKeys = map[string]bool{
	"session_id": true, "request_id": true, "goal_dir": true,
	"memory_dir": true, "sessionstore_dir": true, "operator_hosts": true,
	"recent_scope": true, "memory_scope": true, "memory_tier": true, "workdir": true,
}

// contentArgKeys carry bulk content (a file body, a prompt) whose audit
// value is that it was sent, not what it said. They are hashed, never
// previewed.
var contentArgKeys = map[string]bool{
	"content": true, "new_text": true, "old_text": true, "text": true,
	"prompt": true, "task": true, "body": true, "query_string": true,
	"message": true, "summary": true,
}

// SummarizeArgs renders tool arguments as a redacted, truncated preview
// plus the hash of the full redacted form. Secret-named values are masked
// by the shared redactor, bulk content fields are replaced by length and
// hash, and runner-stamped internal keys are dropped.
func SummarizeArgs(args map[string]any) (preview, hash string) {
	if len(args) == 0 {
		return "", HashText("{}")
	}
	clean := make(map[string]any, len(args))
	for key, value := range args {
		if internalArgKeys[key] {
			continue
		}
		if contentArgKeys[key] {
			if s, ok := value.(string); ok && s != "" {
				clean[key] = fmt.Sprintf("[%d chars, sha256 %s]", len(s), HashText(s))
				continue
			}
		}
		clean[key] = value
	}
	redacted, _ := redact.Secrets(clean).(map[string]any)
	encoded, err := json.Marshal(redacted)
	if err != nil {
		encoded = []byte("{}")
	}
	return Preview(string(encoded), 240), HashText(string(encoded))
}

// sanitize scrubs and caps every caller-supplied field. The sink does it,
// not the callers, for the same reason the logger redacts at write time:
// one caller that forgets is a credential in a permanent record.
func sanitize(e *Event) {
	e.Type = truncateRunes(Preview(e.Type, maxFieldRunes), maxFieldRunes)
	e.Actor.ID = Preview(e.Actor.ID, maxFieldRunes)
	e.Actor.Role = Preview(e.Actor.Role, maxFieldRunes)
	e.Actor.Source = Preview(e.Actor.Source, maxFieldRunes)
	e.Scope = Preview(e.Scope, maxFieldRunes)
	e.ChatID = Preview(e.ChatID, maxFieldRunes)
	e.SessionID = Preview(e.SessionID, maxFieldRunes)
	e.RunID = Preview(e.RunID, maxFieldRunes)
	e.Tool = Preview(e.Tool, maxFieldRunes)
	e.Outcome = Preview(e.Outcome, maxFieldRunes)
	e.Summary = Preview(e.Summary, maxSummaryRunes)
	if len(e.Detail) > 0 {
		keys := make([]string, 0, len(e.Detail))
		for k := range e.Detail {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		detail := make(map[string]string, len(keys))
		for _, k := range keys {
			if len(detail) >= maxDetailEntries {
				break
			}
			key := Preview(k, 64)
			value := e.Detail[k]
			// A detail value under a credential-shaped key is masked
			// outright; name/id keys (secret_name) are metadata and pass.
			lower := strings.ToLower(key)
			if (strings.Contains(lower, "value") || strings.Contains(lower, "token") ||
				strings.Contains(lower, "password") || strings.Contains(lower, "secret")) &&
				!strings.HasSuffix(lower, "_name") && !strings.HasSuffix(lower, "_id") &&
				!strings.HasSuffix(lower, "_length") && !strings.HasSuffix(lower, "_hash") {
				value = redact.Mask(value)
			}
			detail[key] = Preview(value, maxDetailValueRunes)
		}
		e.Detail = detail
	}
}

func hashEvent(e Event) string {
	e.Hash = ""
	encoded, err := json.Marshal(e)
	if err != nil {
		encoded = []byte("{}")
	}
	sum := sha256.Sum256(append([]byte(e.PrevHash+"\n"), encoded...))
	return hex.EncodeToString(sum[:])
}

// tailState caches the chain head per path so the common append does not
// rescan the file. The cached size is checked against the file on every
// append; a mismatch (another process appended, a rotation happened)
// falls back to reading the tail under the lock.
type tailState struct {
	size int64
	seq  int64
	hash string
}

var (
	mu    sync.Mutex
	tails = map[string]tailState{}
	// openLogCache keeps the active file and its lock file open between
	// records, so the common append pays neither MkdirAll/Chmod nor two
	// open/close pairs. One entry only: the path is configuration, and a
	// changed path closes the previous handles instead of leaking one
	// pair per path a test or a config flip names. Guarded by mu.
	openLogCache *openLog
)

// openLog is the kept-open append handle for one audit path.
type openLog struct {
	path string
	file *os.File // append handle, nil until first write or after rotation
	lock *os.File // lock file handle; flocked per record, never held between
}

func (o *openLog) close() {
	if o.file != nil {
		_ = o.file.Close()
		o.file = nil
	}
	if o.lock != nil {
		_ = o.lock.Close()
		o.lock = nil
	}
}

// sameFileAt reports whether an open handle still names the file at
// path. An externally rotated, deleted or replaced file fails the check
// and the handle is reopened, so appends never land in an unlinked
// inode and the flock always covers the lock file other writers open.
func sameFileAt(f *os.File, path string) bool {
	if f == nil {
		return false
	}
	handle, err := f.Stat()
	if err != nil {
		return false
	}
	atPath, err := os.Stat(path)
	return err == nil && os.SameFile(handle, atPath)
}

// ensureOpenLog returns the kept-open handles for path, opening them (and
// creating the directory) only when the path changed or the lock file
// was replaced underneath us. Caller holds mu.
func ensureOpenLog(path string) (*openLog, error) {
	if openLogCache != nil && openLogCache.path == path && sameFileAt(openLogCache.lock, path+".lock") {
		return openLogCache, nil
	}
	if openLogCache != nil {
		openLogCache.close()
		openLogCache = nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create audit directory: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock audit log: %w", err)
	}
	openLogCache = &openLog{path: path, lock: lock}
	return openLogCache, nil
}

// appendFile returns the kept-open append handle, reopening it when the
// file at path is no longer the one the handle names (external rotation
// or deletion, or our own rotation just renamed it away).
func (o *openLog) appendFile() (*os.File, error) {
	if sameFileAt(o.file, o.path) {
		return o.file, nil
	}
	if o.file != nil {
		_ = o.file.Close()
		o.file = nil
	}
	f, err := os.OpenFile(o.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}
	_ = f.Chmod(0o600)
	o.file = f
	return f, nil
}

// Record appends one event, assigning Seq, Time and the hash chain. It is
// safe across goroutines and processes (an flock serializes writers, so
// the daemon and a CLI command cannot interleave a record or fork the
// chain). A disabled log records nothing and returns no error.
func Record(e Event) error {
	if Disabled() {
		return nil
	}
	if strings.TrimSpace(e.Type) == "" {
		return fmt.Errorf("audit event type is required")
	}
	sanitize(&e)
	path := Path()

	mu.Lock()
	defer mu.Unlock()
	open, err := ensureOpenLog(path)
	if err != nil {
		return err
	}
	// The flock is still taken per record on the kept-open lock file:
	// cross-process writers serialize exactly as before, and the chain
	// head is revalidated against the file size under it. Only the
	// open/close and directory work moved out of the per-record path.
	if err := syscall.Flock(int(open.lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock audit log: %w", err)
	}
	defer func() { _ = syscall.Flock(int(open.lock.Fd()), syscall.LOCK_UN) }()

	state, err := chainHead(path)
	if err != nil {
		return err
	}
	if limit := maxBytes(); limit > 0 && state.size >= limit && state.size > 0 {
		// Close the append handle before the rename, or later appends
		// would keep landing in the rotated segment.
		if open.file != nil {
			_ = open.file.Close()
			open.file = nil
		}
		if err := rotate(path, state.seq); err != nil {
			return err
		}
		state.size = 0
		pruneSegments(path)
	}

	e.Seq = state.seq + 1
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	} else {
		e.Time = e.Time.UTC()
	}
	e.PrevHash = state.hash
	e.Hash = hashEvent(e)
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encode audit event: %w", err)
	}
	line = append(line, '\n')

	f, err := open.appendFile()
	if err != nil {
		return err
	}
	// fsync per record, as before: durability semantics are unchanged,
	// only the handle stays open. On a write or sync failure the handle
	// and the cached chain head are dropped, so the next record
	// reopens and re-reads the tail (truncating any torn line) instead
	// of extending a chain whose last write may not have landed.
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		open.file = nil
		delete(tails, path)
		return fmt.Errorf("append audit event: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		open.file = nil
		delete(tails, path)
		return fmt.Errorf("sync audit log: %w", err)
	}
	tails[path] = tailState{size: state.size + int64(len(line)), seq: e.Seq, hash: e.Hash}
	return nil
}

// RecordBestEffort records and reports a failure on stderr instead of
// failing the operation being audited. An audit write must never take
// down a run, a tool call or a config save; it must also never fail
// silently, or the gap would read as "nothing happened".
func RecordBestEffort(e Event) {
	if err := Record(e); err != nil {
		fmt.Fprintf(os.Stderr, "ceraa: audit log: %v\n", err)
	}
}

// chainHead returns the seq, hash and size of the active file's last
// record. A torn final line (a crash mid-append) is truncated under the
// lock so one interrupted write cannot brick the chain; a complete but
// unparseable line is an error, because extending a chain that no longer
// verifies would launder the damage.
func chainHead(path string) (tailState, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		// No active file: the chain head is the newest segment's tail,
		// so a deleted or rotated-away active file continues the chain
		// instead of restarting it.
		segments, segErr := segmentPaths(path)
		if segErr != nil || len(segments) == 0 {
			return tailState{}, nil
		}
		state, err := readTail(segments[len(segments)-1])
		state.size = 0
		return state, err
	}
	if err != nil {
		return tailState{}, fmt.Errorf("stat audit log: %w", err)
	}
	if cached, ok := tails[path]; ok && cached.size == info.Size() {
		return cached, nil
	}
	state, err := readTail(path)
	if err != nil {
		return tailState{}, err
	}
	tails[path] = state
	return state, nil
}

func readTail(path string) (tailState, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return tailState{}, fmt.Errorf("open audit log: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return tailState{}, err
	}
	size := info.Size()
	if size == 0 {
		return tailState{}, nil
	}
	// Read backwards in chunks until the last complete line is in hand.
	// Records are capped well under a chunk, so one read is the norm.
	const chunk = 64 << 10
	var buf []byte
	end := size
	for end > 0 {
		start := end - chunk
		if start < 0 {
			start = 0
		}
		part := make([]byte, end-start)
		if _, err := f.ReadAt(part, start); err != nil && err != io.EOF {
			return tailState{}, fmt.Errorf("read audit log tail: %w", err)
		}
		buf = append(part, buf...)
		end = start
		trimmed := strings.TrimRight(string(buf), "\n")
		if idx := strings.LastIndex(trimmed, "\n"); idx >= 0 || start == 0 {
			last := trimmed[idx+1:]
			var e Event
			if err := json.Unmarshal([]byte(last), &e); err == nil && e.Hash != "" {
				return tailState{size: size, seq: e.Seq, hash: e.Hash}, nil
			}
			// Unparseable tail. If the file does not end in a newline
			// the last write was torn: truncate it and retry from the
			// previous complete line. A newline-terminated bad line
			// is corruption and stops the chain here.
			if buf[len(buf)-1] != '\n' {
				cut := size - int64(len(last))
				if err := f.Truncate(cut); err != nil {
					return tailState{}, fmt.Errorf("truncate torn audit record: %w", err)
				}
				if cut == 0 {
					return tailState{}, nil
				}
				return readTail(path)
			}
			return tailState{}, fmt.Errorf("audit log %s: last record does not parse; refusing to extend a broken chain", path)
		}
	}
	return tailState{}, nil
}

func segmentPrefix(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base)) + "-"
}

// segmentPaths lists rotated segments oldest first.
func segmentPaths(path string) ([]string, error) {
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	prefix := segmentPrefix(path)
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	sort.Strings(out)
	return out, nil
}

func rotate(path string, lastSeq int64) error {
	stamp := time.Now().UTC().Format("20060102T150405.000000000")
	segment := filepath.Join(filepath.Dir(path),
		fmt.Sprintf("%s%s-%012d.jsonl", segmentPrefix(path), stamp, lastSeq))
	if err := os.Rename(path, segment); err != nil {
		return fmt.Errorf("rotate audit log: %w", err)
	}
	_ = os.Chmod(segment, 0o600)
	delete(tails, path)
	return nil
}

// pruneSegments deletes segments past the retention window. The active
// file is never pruned. Best effort: a segment that cannot be removed is
// left for the next rotation.
func pruneSegments(path string) {
	days := retentionDays()
	if days <= 0 {
		return
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	segments, err := segmentPaths(path)
	if err != nil {
		return
	}
	for _, segment := range segments {
		if info, err := os.Stat(segment); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(segment)
		}
	}
}

// files returns every retained file oldest first: segments, then active.
func files(path string) ([]string, error) {
	segments, err := segmentPaths(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err == nil {
		segments = append(segments, path)
	}
	return segments, nil
}

// Read returns the events matching the filter, oldest first.
func Read(filter Filter) ([]Event, error) {
	var out []Event
	err := scan(func(e Event) error {
		if filter.matches(e) {
			out = append(out, e)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[len(out)-filter.Limit:]
	}
	return out, nil
}

func scan(fn func(Event) error) error {
	names, err := files(Path())
	if err != nil {
		return err
	}
	for _, name := range names {
		f, err := os.Open(name)
		if err != nil {
			return fmt.Errorf("open audit log %s: %w", name, err)
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var e Event
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				_ = f.Close()
				return fmt.Errorf("audit log %s line %d does not parse: %w", name, lineNo, err)
			}
			if err := fn(e); err != nil {
				_ = f.Close()
				return err
			}
		}
		scanErr := scanner.Err()
		_ = f.Close()
		if scanErr != nil {
			return fmt.Errorf("read audit log %s: %w", name, scanErr)
		}
	}
	return nil
}

// Verify recomputes the hash chain over every retained record and
// returns the record count and the head hash. The oldest retained record
// anchors the chain: its prev_hash may name a pruned predecessor, but its
// own hash must still recompute, and every later record must link to its
// predecessor with the next sequence number.
func Verify() (count int, head string, err error) {
	var prev Event
	err = scan(func(e Event) error {
		if count > 0 {
			if e.Seq != prev.Seq+1 {
				return fmt.Errorf("audit chain broken at seq %d: previous seq is %d", e.Seq, prev.Seq)
			}
			if e.PrevHash != prev.Hash {
				return fmt.Errorf("audit chain broken at seq %d: prev_hash does not match seq %d", e.Seq, prev.Seq)
			}
		}
		if hashEvent(e) != e.Hash {
			return fmt.Errorf("audit record seq %d does not recompute its hash; it was edited after the fact", e.Seq)
		}
		prev = e
		head = e.Hash
		count++
		return nil
	})
	return count, head, err
}

// Snapshot is the health monitor's one-pass view of the trail: the chain
// verdict plus recent run outcomes, gathered in the same scan Verify
// already pays for instead of a second read of every segment.
type Snapshot struct {
	Count             int
	Head              string
	Disabled          bool
	RecentRuns        int
	RecentRunFailures int
	LastRunFailureAt  time.Time
}

// HealthSnapshot verifies the chain and counts run.finished outcomes at
// or after since (failed and interrupted count as failures; a cancelled
// run was the owner's decision, not a fault). A broken chain returns the
// partial snapshot with the error, so the caller can report both.
func HealthSnapshot(since time.Time) (Snapshot, error) {
	snap := Snapshot{Disabled: Disabled()}
	var prev Event
	err := scan(func(e Event) error {
		if snap.Count > 0 {
			if e.Seq != prev.Seq+1 {
				return fmt.Errorf("audit chain broken at seq %d: previous seq is %d", e.Seq, prev.Seq)
			}
			if e.PrevHash != prev.Hash {
				return fmt.Errorf("audit chain broken at seq %d: prev_hash does not match seq %d", e.Seq, prev.Seq)
			}
		}
		if hashEvent(e) != e.Hash {
			return fmt.Errorf("audit record seq %d does not recompute its hash; it was edited after the fact", e.Seq)
		}
		prev = e
		snap.Head = e.Hash
		snap.Count++
		if e.Type == "run.finished" && !e.Time.Before(since) {
			snap.RecentRuns++
			if e.Outcome == "failed" || e.Outcome == "interrupted" {
				snap.RecentRunFailures++
				if e.Time.After(snap.LastRunFailureAt) {
					snap.LastRunFailureAt = e.Time
				}
			}
		}
		return nil
	})
	return snap, err
}

// Export writes matching events as JSON lines or CSV.
func Export(w io.Writer, filter Filter, format string) (int, error) {
	events, err := Read(filter)
	if err != nil {
		return 0, err
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "jsonl", "json":
		enc := json.NewEncoder(w)
		for _, e := range events {
			if err := enc.Encode(e); err != nil {
				return 0, err
			}
		}
	case "csv":
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"seq", "time", "type", "actor_id", "actor_role", "actor_source",
			"scope", "chat_id", "session_id", "run_id", "tool", "outcome", "duration_ms",
			"summary", "detail", "prev_hash", "hash"})
		for _, e := range events {
			detail, _ := json.Marshal(e.Detail)
			_ = cw.Write([]string{
				strconv.FormatInt(e.Seq, 10), e.Time.UTC().Format(time.RFC3339), e.Type,
				e.Actor.ID, e.Actor.Role, e.Actor.Source, e.Scope, e.ChatID, e.SessionID,
				e.RunID, e.Tool, e.Outcome, strconv.FormatInt(e.DurationMS, 10),
				e.Summary, string(detail), e.PrevHash, e.Hash,
			})
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			return 0, err
		}
	default:
		return 0, fmt.Errorf("unknown audit export format %q (want jsonl or csv)", format)
	}
	return len(events), nil
}
