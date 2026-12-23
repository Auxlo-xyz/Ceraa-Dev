// Package secret provides encrypted storage for credentials entered via
// Telegram, so secrets can be passed to agent child processes without being
// persisted in plaintext. Uses AES-256-GCM at rest.
//
// The key file sits beside the database it protects, inside the same
// 0700 session root, and there is no rotation. That is a deliberate,
// documented deferral, not an oversight: the encryption's job today is
// keeping values out of transcripts, exports, and casual file reads,
// not surviving a reader who already holds the whole session directory
// (that reader holds the transcripts too). Moving the key to an OS
// keyring or a passphrase, and rotating it, are product decisions with
// a migration story for every existing install; doing either silently
// here would orphan stores. Names stay plaintext in the database keys
// for the same compat reason: hashing them breaks lookup, rename, and
// the socket protocol, and list_secrets already discloses user names
// to the model by design. What did land: name-bound AAD, purge on
// delete, and refusal to overwrite a malformed key.
package secret

import (
	"bufio"
	"bytes"
	"ceraa/internal/envs"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/harness/redact"
	"ceraa/internal/auditlog"
	faze "ceraa/internal/fazeffi"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
	"ceraa/internal/sessiondb"
)

// Entry is a single encrypted secret.
type Entry struct {
	Encrypted []byte `json:"encrypted"`
	Nonce     []byte `json:"nonce"`
	CreatedAt int64  `json:"created_at"`
	// Internal marks a credential Ceraa resolves for itself. It is absent on
	// entries written before the field existed, which is why IsInternal still
	// classifies those by name prefix: the flag settles the new writes, and the
	// prefixes settle the old ones.
	Internal bool `json:"internal,omitempty"`
	// V is the ciphertext format. Absent (0) is the legacy form, sealed
	// with no additional data; 2 seals the entry name as GCM additional
	// data, so a ciphertext copied under another name (a swap in the
	// database, a restored backup row) fails to open instead of silently
	// becoming that name's value. New writes are always 2; legacy entries
	// keep opening and upgrade on their next write or rename.
	V int `json:"v,omitempty"`
}

// store is the secret store. The entries live in a faze database (durable per
// write, its own transient-error unstick) under the sec\x00 namespace of the
// shared session database when the store is the production one, or in a
// private database when it is pointed anywhere else; the map is the read
// cache every lookup already goes through.
type store struct {
	db      *faze.DB
	key     []byte // 32-byte AES key
	entries map[string]Entry
	// remote is set when the daemon holds the faze directory's flock and
	// this process reaches the same entries over the session socket.
	remote *remoteStore
}

// mu guards the store pointer and everything behind it.
//
// Two parts of one process reach this map and neither knows about the other:
// the chat handlers, and the loopback surface. A map written from both is a
// lost write or a fatal concurrent read, so the lock lives at the boundary
// rather than being left to whichever caller happened to be running.
var mu sync.RWMutex

var defaultStore *store

// absentStore marks a process that looked for the production store,
// found no key at either location, and must not found one as a side
// effect of looking. Doctor and health set it through
// InitDefaultIfPresent; the lazy Ensure then answers "nothing
// stored" instead of minting a key a diagnostic had no business
// creating. An explicit Init clears it.
var absentStore bool

// InitDefault opens the production secret store at the one location
// every surface shares. Doctor, daemon, agent, TUI, and the lazy
// Ensure all come through here so the paths cannot drift apart
// again: doctor once hand-rolled the legacy path, minted a second
// key on fresh installs, and bricked first boot.
func InitDefault() error {
	return Init(paths.SecretKeyPath(), filepath.Join(paths.SessionDir(), "secrets.json"))
}

// InitDefaultIfPresent is the read-mostly open for diagnostics: when
// neither the current nor the legacy key exists, nothing is created
// and it reports false; the store simply has nothing in it yet. When
// a key exists at either location it opens the real store, migrating
// or reconciling as InitDefault does, so credential checks read what
// the daemon wrote.
func InitDefaultIfPresent() (bool, error) {
	for _, keyFile := range []string{paths.SecretKeyPath(), legacyKeyPath()} {
		if _, err := os.Stat(keyFile); err == nil {
			return true, InitDefault()
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("secret store: stat key file %s: %w", keyFile, err)
		}
	}
	mu.Lock()
	if defaultStore == nil {
		absentStore = true
	}
	mu.Unlock()
	return false, nil
}

func legacyKeyPath() string {
	return filepath.Join(paths.DataDir(), "secret.key")
}

// importLegacyEntriesLocked folds entries adopted from the legacy
// store into the live one, never overwriting a name the live store
// already holds. Caller holds mu and defaultStore is set.
func importLegacyEntriesLocked(entries map[string]Entry) {
	for name, entry := range entries {
		if _, exists := defaultStore.entries[name]; exists {
			continue
		}
		defaultStore.entries[name] = entry
		if err := defaultStore.persist(name, entry); err != nil {
			logger.Get().Warn(fmt.Sprintf("secret store: importing legacy entry %q failed: %v", name, err))
			delete(defaultStore.entries, name)
		}
	}
}

// Init initializes the default secret store.
// keyFile is the file containing the 32-byte encryption key.
// If keyFile doesn't exist, it's created with random key.
func Init(keyFile, secretFile string) error {
	// The production store reconciles a legacy/current key conflict
	// before either key is used: doctor used to mint a second key at
	// the legacy path on fresh installs, and boot then refused on a
	// conflict Ceraa created itself. An empty side is set aside, a
	// populated legacy side is adopted and imported, and two
	// populated sides still refuse, with counts and a recovery path.
	shared := filepath.Dir(secretFile) == paths.SessionDir()
	var legacyImport map[string]Entry
	if shared && keyFile == paths.SecretKeyPath() {
		imported, rerr := reconcileLegacyKeyConflict(keyFile)
		if rerr != nil {
			return rerr
		}
		legacyImport = imported
	}
	key, err := loadOrCreateKey(keyFile)
	if err != nil {
		return fmt.Errorf("secret store key: %w", err)
	}

	// The production store folds into the shared session database, so the
	// second engine this package used to open (its own WAL, caches, and
	// compaction goroutines) is gone. A store pointed anywhere else — the
	// tests — keeps its own database, which keeps one test's secrets out of
	// another's.
	var db *faze.DB
	if shared {
		db, err = sessiondb.DB()
	} else {
		db, err = faze.Open(faze.Options{Dir: fazeDir(secretFile)})
	}
	if err != nil {
		// The daemon holds the database's flock. It serves the same store
		// over the session socket, so a CLI command works while the service
		// runs instead of failing on the lock.
		if shared {
			if remote, loaded, rerr := dialRemote(); rerr == nil {
				mu.Lock()
				defaultStore = &store{key: key, entries: loaded, remote: remote}
				importLegacyEntriesLocked(legacyImport)
				absentStore = false
				armRedactionLocked()
				mu.Unlock()
				return nil
			}
		}
		return fmt.Errorf("secret store open: %w", err)
	}

	loaded := make(map[string]Entry)
	ents, err := db.Scan(sessiondb.SecBounds())
	if err != nil {
		if !shared {
			db.Close()
		}
		return fmt.Errorf("secret store scan: %w", err)
	}
	for _, e := range ents {
		if e.IsTomb() {
			continue
		}
		var entry Entry
		if err := json.Unmarshal(e.Value, &entry); err == nil {
			loaded[strings.TrimPrefix(string(e.Key), "sec\x00")] = entry
		}
	}

	mu.Lock()
	defaultStore = &store{
		db:      db,
		key:     key,
		entries: loaded,
	}
	importLegacyEntriesLocked(legacyImport)
	absentStore = false
	armRedactionLocked()
	mu.Unlock()

	return nil
}

// armRedactionLocked registers every stored value with the scrubber, here
// in the store itself rather than in each surface: the daemon armed it at
// startup, but a bare CLI or TUI process opened the same store and never
// did, so a value it echoed reached logs and transcripts whole. Init is
// the one door every entrypoint walks through, and set arms each new
// value as it lands, so the list is never behind the store. User secrets
// arm through RegisterSecretValue, which also covers short values at
// word boundaries; internal entries keep the long-only rule, because
// some of them are metadata (expiry stamps, token types) whose masking
// would corrupt ordinary text. Environment credentials the process
// holds outside the store arm here too, for the same reason.
func armRedactionLocked() {
	for _, name := range []string{"TELEGRAM_BOT_TOKEN", "EXA_API_KEY", "OPENAI_API_KEY", "GEMINI_CLIENT_SECRET"} {
		redact.RegisterLiteral(envs.Raw(name))
	}
	if defaultStore == nil {
		return
	}
	for name, entry := range defaultStore.entries {
		value, err := decryptEntry(defaultStore.key, name, entry)
		if err != nil {
			continue
		}
		if isInternalLocked(name) {
			redact.RegisterLiteral(value)
		} else {
			redact.RegisterSecretValue(value)
		}
	}
}

// initOnce backs Ensure, the lazy path surfaces take when nobody upstream
// called Init: the daemon and setup wire the store at boot, but a bare CLI
// invocation must still be able to read and write secrets.
var (
	initOnce sync.Once
	initErr  error
)

// Ensure initializes the default store once per process with the standard
// paths. Explicit Init calls elsewhere keep working: Ensure's once only fills
// the gap for surfaces that never reach one.
func Ensure() error {
	mu.RLock()
	absent := absentStore && defaultStore == nil
	mu.RUnlock()
	if absent {
		return nil
	}
	initOnce.Do(func() {
		initErr = InitDefault()
	})
	return initErr
}

// Lookup resolves one secret by name as (value, ok). It is the adapter config
// resolution wants: a missing name or a closed store is not an error, it is
// just an unresolved reference.
func Lookup(name string) (string, bool) {
	if err := Ensure(); err != nil {
		return "", false
	}
	value, err := Get(name)
	if err != nil {
		return "", false
	}
	return value, true
}

// fazeDir returns the database directory for a secrets.json path.
func fazeDir(secretFile string) string {
	return filepath.Join(filepath.Dir(secretFile), "faze-secrets")
}

// migrateLegacyKey copies the pre-unification key at <data dir>/secret.key
// beside the database it protects, verifying the copy byte for byte
// before removing the legacy file. A failed copy aborts init instead of
// minting a fresh key that would orphan every stored secret.
func migrateLegacyKey(dest string) error {
	legacy := legacyKeyPath()
	if legacy == dest {
		return nil
	}
	if existing, err := os.ReadFile(dest); err == nil {
		// The copy already landed on an earlier boot. A legacy file
		// still beside it is a second plaintext copy of the key with
		// no job left: scrub it when it is the same key, and refuse
		// when it is a different one, because deleting a key that
		// seals something else would orphan that store silently.
		legacyData, lerr := os.ReadFile(legacy)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				return nil
			}
			return lerr
		}
		if !bytes.Equal(existing, legacyData) {
			return fmt.Errorf("secret store: legacy key %s differs from %s; refusing to delete either", legacy, dest)
		}
		return os.Remove(legacy)
	} else if !os.IsNotExist(err) {
		return err
	}
	data, err := os.ReadFile(legacy)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(data) < 32 {
		return fmt.Errorf("secret store: legacy key %s is %d bytes, want at least 32", legacy, len(data))
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(filepath.Dir(dest), 0o700)
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	back, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(back, data) {
		return fmt.Errorf("I could not check the copied secret key, so nothing changed. Try again in a moment.")
	}
	return os.Remove(legacy)
}

// reconcileLegacyKeyConflict settles the two-key state the old
// doctor path created on fresh installs: a legacy key at
// <data dir>/secret.key and a different current key beside the
// session database. It runs only when both keys exist and differ;
// every other state is migrateLegacyKey's job.
//
// The side whose store holds no entries loses: its key (and the
// legacy database directory, when that is the empty side) is renamed
// aside, never deleted, and boot proceeds. When the current side is
// the empty one, the legacy key is adopted as the current key and
// the legacy entries are returned for import into the live store, so
// nothing the legacy key sealed is orphaned. When both sides hold
// entries the refusal stays, because choosing would orphan one
// store, but it now names both paths, both counts, and the exact
// recovery move. Key material is never printed.
func reconcileLegacyKeyConflict(dest string) (map[string]Entry, error) {
	legacy := legacyKeyPath()
	if legacy == dest {
		return nil, nil
	}
	currentData, err := os.ReadFile(dest)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("secret store: read key file %s: %w", dest, err)
	}
	legacyData, err := os.ReadFile(legacy)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("secret store: read legacy key file %s: %w", legacy, err)
	}
	if bytes.Equal(currentData, legacyData) {
		return nil, nil
	}
	currentCount, err := sessiondb.SecretEntryCount()
	if err != nil {
		return nil, conflictRefusal(legacy, dest, -1, -1, err)
	}
	legacyEntries, err := legacyStoreEntries()
	if err != nil {
		return nil, conflictRefusal(legacy, dest, currentCount, -1, err)
	}
	switch {
	case len(legacyEntries) == 0:
		aside, err := renameAside(legacy)
		if err != nil {
			return nil, fmt.Errorf("secret store: setting empty legacy key aside: %w", err)
		}
		retireLegacyStoreDir()
		logger.Get().Warn(fmt.Sprintf("secret store: legacy key %s differed from %s but its store was empty; set it aside as %s and kept the current key", legacy, dest, aside))
		return nil, nil
	case currentCount == 0:
		aside, err := renameAside(dest)
		if err != nil {
			return nil, fmt.Errorf("secret store: setting empty current key aside: %w", err)
		}
		if err := writeKeyFile(dest, legacyData); err != nil {
			return nil, fmt.Errorf("secret store: adopting legacy key: %w", err)
		}
		legacyAside, err := renameAside(legacy)
		if err != nil {
			return nil, fmt.Errorf("secret store: setting adopted legacy key aside: %w", err)
		}
		retireLegacyStoreDir()
		logger.Get().Warn(fmt.Sprintf("secret store: current key %s differed from legacy key %s but the current store was empty; set it aside as %s, adopted the legacy key (original set aside as %s), and importing %d legacy entries", dest, legacy, aside, legacyAside, len(legacyEntries)))
		return legacyEntries, nil
	default:
		return nil, conflictRefusal(legacy, dest, currentCount, len(legacyEntries), nil)
	}
}

// conflictRefusal is the actionable form of the two-populated-keys
// refusal. A negative count means that side could not be read
// (usually the daemon holding the database lock), which is itself
// part of the recovery instruction.
func conflictRefusal(legacy, dest string, currentCount, legacyCount int, cause error) error {
	count := func(n int) string {
		if n < 0 {
			return "an unknown number of"
		}
		return fmt.Sprint(n)
	}
	msg := fmt.Sprintf("secret store: legacy key %s (%s entries) differs from current key %s (%s entries); refusing to delete either, because each seals its own store. Back up both key files, then move the side you do not use aside (for example: mv %s %s.bak) and start again; entries sealed by the moved key stay unreadable until it is restored", legacy, count(legacyCount), dest, count(currentCount), legacy, legacy)
	if cause != nil {
		msg += fmt.Sprintf(". Counting entries failed (%v); if the daemon is running, stop it and retry so both stores can be read", cause)
	}
	return fmt.Errorf("%s", msg)
}

// legacyStoreEntries reads the pre-unification store at
// <data dir>/faze-secrets without founding it: a missing or empty
// directory holds no entries.
func legacyStoreEntries() (map[string]Entry, error) {
	dir := filepath.Join(paths.DataDir(), "faze-secrets")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	db, err := faze.Open(faze.Options{Dir: dir})
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ents, err := db.Scan(sessiondb.SecBounds())
	if err != nil {
		return nil, err
	}
	loaded := make(map[string]Entry)
	for _, e := range ents {
		if e.IsTomb() {
			continue
		}
		var entry Entry
		if err := json.Unmarshal(e.Value, &entry); err == nil {
			loaded[strings.TrimPrefix(string(e.Key), "sec\x00")] = entry
		} else {
			// An unreadable row still counts as populated: it may
			// be a secret this build cannot parse, and treating
			// the side as empty would orphan it.
			loaded[strings.TrimPrefix(string(e.Key), "sec\x00")] = Entry{V: -1}
		}
	}
	return loaded, nil
}

// retireLegacyStoreDir renames the pre-unification database
// directory aside once its entries are imported or proven absent,
// so later tooling does not mistake it for live state. Best effort:
// a failure leaves a directory nothing reads.
func retireLegacyStoreDir() {
	dir := filepath.Join(paths.DataDir(), "faze-secrets")
	if _, err := os.Stat(dir); err != nil {
		return
	}
	if aside, err := renameAside(dir); err == nil {
		logger.Get().Info(fmt.Sprintf("secret store: retired legacy store directory %s as %s", dir, aside))
	}
}

// renameAside moves a file or directory to a timestamped sibling
// name, unique against earlier asides, and returns the new path.
// Nothing in reconciliation deletes a key.
func renameAside(path string) (string, error) {
	base := path + ".bak-" + time.Now().Format("20060102150405")
	aside := base
	for i := 1; ; i++ {
		if _, err := os.Lstat(aside); os.IsNotExist(err) {
			break
		}
		aside = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(path, aside); err != nil {
		return "", err
	}
	return aside, nil
}

// writeKeyFile writes key bytes to a fresh 0600 file, verifying the
// copy byte for byte, the same discipline migrateLegacyKey uses.
func writeKeyFile(dest string, data []byte) error {
	if len(data) < 32 {
		return fmt.Errorf("secret store: key is %d bytes, want at least 32", len(data))
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(filepath.Dir(dest), 0o700)
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	back, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(back, data) {
		return fmt.Errorf("I could not check the copied secret key, so nothing changed. Try again in a moment.")
	}
	return nil
}

func loadOrCreateKey(path string) ([]byte, error) {
	if path == paths.SecretKeyPath() {
		if err := migrateLegacyKey(path); err != nil {
			return nil, err
		}
	}
	// An existing key file is never overwritten. A truncated or corrupt
	// key used to fall through to minting a fresh one, which orphaned
	// every stored secret while looking like a clean start; refuse and
	// let the operator restore or deliberately remove it instead.
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if len(data) < 32 {
			return nil, fmt.Errorf("secret store: key file %s is %d bytes, want at least 32; refusing to overwrite it", path, len(data))
		}
		// A key that decrypts everything must not be readable by anyone
		// else. Files written before this check, or copied with a loose
		// umask, are tightened here instead of staying open forever.
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(path, 0o600)
		}
		return data[:32], nil
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("secret store: read key file %s: %w", path, err)
	}

	// Create directory and generate new key
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create key directory: %w", err)
		}
		_ = os.Chmod(dir, 0o700)
	}

	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}

	// O_EXCL: two processes racing a first boot must not each mint a key
	// and have the loser overwrite the winner's, orphaning whatever the
	// winner already sealed. The loser re-reads the winner's key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return loadOrCreateKey(path)
		}
		return nil, fmt.Errorf("write key: %w", err)
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, fmt.Errorf("write key: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("write key: %w", err)
	}

	return key, nil
}

// Set encrypts and stores a credential Ceraa resolves for itself.
//
// Writes are internal unless a surface says otherwise, because the store cannot
// tell one kind from the other by looking at the name alone. A provider that
// lands a new credential outside the reserved prefixes used to be exposed the
// moment it was stored; now the exposure takes an explicit SetUser, which only
// the surfaces a person owns call.
func Set(name, value string) error { return set(name, value, true) }

// SetUser encrypts and stores a secret the person owns, for display and for
// offering to the agent by name.
//
// A reserved name is refused rather than stored under the wrong owner: Ceraa's
// own provider tokens and bot tokens live at those names, and a surface that
// could write one could replace the credential the process authenticates with.
func SetUser(name, value string) error {
	if IsInternal(name) {
		return fmt.Errorf("secret %q is reserved by Ceraa", name)
	}
	return set(name, value, false)
}

func set(name, value string, internal bool) error {
	if name == "" {
		return fmt.Errorf("secret name required")
	}

	key, err := storeKey()
	if err != nil {
		return err
	}
	// The key is read under its own short lock and the write taken after, so a
	// slow encrypt does not sit on the lock a reader is waiting for. The store
	// can only have been closed underneath us in that window, and if it was,
	// the entry belongs nowhere.
	// Arm before the value can travel anywhere else: a secret created
	// after startup (Mini App, CLI put, provider onboarding) must be
	// scrubbed from the next log line on, not from the next restart.
	if internal {
		redact.RegisterLiteral(value)
	} else {
		redact.RegisterSecretValue(value)
	}
	encrypted, nonce, err := encrypt(key, name, value)
	if err != nil {
		return fmt.Errorf("encrypt: %w", err)
	}

	mu.Lock()
	if defaultStore == nil {
		mu.Unlock()
		return fmt.Errorf("secret store not initialized")
	}

	entry := Entry{
		Encrypted: encrypted,
		Nonce:     nonce,
		CreatedAt: time.Now().Unix(),
		Internal:  internal,
		V:         2,
	}
	defaultStore.entries[name] = entry

	// persist runs under the write lock rather than taking its own: two
	// entries written together must be the same bytes on disk as the ones
	// in memory.
	err = defaultStore.persist(name, entry)
	mu.Unlock()
	if err == nil {
		auditSecret("secret.set", name, map[string]string{
			"internal":      fmt.Sprint(internal),
			"secret_length": fmt.Sprint(len(value)),
		})
	}
	return err
}

// auditSecret records secret metadata changes: the name and length, never
// the value. It runs after the store lock is released, because the audit
// append fsyncs and a slow disk must not stall secret readers.
func auditSecret(eventType, name string, detail map[string]string) {
	if detail == nil {
		detail = map[string]string{}
	}
	detail["secret_name"] = name
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    eventType,
		Actor:   auditlog.Actor{ID: "local", Role: "operator", Source: "secret"},
		Scope:   "owner",
		Outcome: "saved",
		Summary: name,
		Detail:  detail,
	})
}

// Get decrypts and returns a secret.
// ProviderAPIKey reads a provider profile key from the store, under the
// profile's own name only.
func ProviderAPIKey(providerID string) (string, error) {
	if value, err := Get("provider_api_key_" + providerID); err == nil {
		return value, nil
	}
	return "", fmt.Errorf("secret %q not found", "provider_api_key_"+providerID)
}

func Get(name string) (string, error) {
	mu.RLock()
	defer mu.RUnlock()
	if defaultStore == nil {
		return "", fmt.Errorf("secret store not initialized")
	}

	entry, ok := defaultStore.entries[name]
	if !ok {
		return "", fmt.Errorf("secret %q not found", name)
	}

	value, err := decryptEntry(defaultStore.key, name, entry)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}

	return value, nil
}

// internalPrefixes mark credentials the harness resolves for itself.
//
// The store holds two kinds of secret in one file: the ones a person set for the
// agent to use, and Ceraa's own provider tokens. Both are credentials, and the
// second kind must not be reachable by anything the model can call — a tool that
// can read `ceraa_minimax_global` can read the account, and one that could read a
// bot token would own the host. The code that already has them keeps having them.
var internalPrefixes = []string{
	"ceraa_",
	// The OAuth providers whose credentials do not ride the ceraa_ namespace.
	// Each of these was a live exposure until it was named here: gemini_ and
	// workbuddy_ were readable through list_secrets, which is the
	// reason writes are internal by default now.
	"gemini_",
	"workbuddy_",
	"buddy_",
	// Provider onboarding writes this name (internal/telegram/commands.go), and the
	// agent bridge reads it back to authenticate every request. It was not reserved,
	// so a provider key stored this way was a user secret: list_secrets named it and
	// run_command_with_secret would inject it into a command of the model's
	// choosing. The prefix list reads as if it were enumerated from the credentials
	// that existed when it was written, and a writer that lands outside it does so
	// silently — so this one is reserved by the name onboarding actually uses.
	"provider_api_key_",
	"codex_",
	"hermes_",
	"xai_",
	"cline_",
	"minimax_",
}

// ReservedPrefixes returns the prefixes Ceraa keeps for itself, for surfaces
// that validate names before sending them. A copy quoted in a UI would drift
// from this list without anyone noticing, so the dashboard asks instead.
func ReservedPrefixes() []string {
	out := append([]string(nil), internalPrefixes...)
	return out
}

// IsInternal reports whether a name is Ceraa's own rather than a user's.
//
// Two answers, because the store has two generations in it. An entry written
// since Set defaulted to internal carries the flag, and that flag is the truth
// for it. An entry written before then has no flag, so the name is matched
// against the prefixes: the same list a surface validates against, kept for the
// credentials that were already on disk when the flag arrived.
func IsInternal(name string) bool {
	mu.RLock()
	defer mu.RUnlock()
	return isInternalLocked(name)
}

func isInternalLocked(name string) bool {
	for _, prefix := range internalPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	if defaultStore == nil {
		return false
	}
	return defaultStore.entries[name].Internal
}

// UserSecret is the metadata a surface may show about a person's secret:
// its name, and nothing else. Length and creation date used to ride along
// for telling a truncated paste from a whole one, but the listing's main
// reader is the model, and a value's length plus its age is exactly the
// fingerprint an attacker wants and the model never needs. The owner
// surfaces that show a length (the Mini App) compute it server-side from
// Get, behind owner authentication.
type UserSecret struct {
	Name string
}

// Describe renders one listing line: the name alone.
func (m UserSecret) Describe() string {
	return "- " + m.Name
}

// ListUserMeta returns the secrets a person set, sorted by name. Ceraa's
// own credentials are excluded rather than shown, since a menu that lists
// them invites picking one.
func ListUserMeta() []UserSecret {
	mu.RLock()
	defer mu.RUnlock()
	if defaultStore == nil {
		return nil
	}
	out := make([]UserSecret, 0, len(defaultStore.entries))
	for name := range defaultStore.entries {
		if isInternalLocked(name) {
			continue
		}
		out = append(out, UserSecret{Name: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListUser returns the stored names a person set, for display and for offering as
// choices. Ceraa's own credentials are excluded rather than shown, since a menu
// that lists them invites picking one.
func ListUser() []string {
	metas := ListUserMeta()
	out := make([]string, 0, len(metas))
	for _, meta := range metas {
		out = append(out, meta.Name)
	}
	return out
}

// SimilarUser returns up to limit stored user secrets whose names are most
// similar to query, best first. Ranking is lexical and deterministic:
// exact, then prefix, then substring, then shared name tokens, then token
// initials (gak for github_api_key), then a subsequence match in the fzf
// style (gh and ghtkn for github_token), then small edit distance,
// case-insensitive throughout, with name as the stable tie-break. The
// initials and subsequence tiers need at least two query letters, so a
// one-letter query cannot match half the store. Reserved names are never
// candidates: the candidate set is ListUserMeta, so a suggestion can never
// name one of Ceraa's own credentials. A query nothing resembles returns
// nothing rather than the least-bad names in the store.
func SimilarUser(query string, limit int) []UserSecret {
	query = strings.TrimSpace(query)
	if query == "" || limit <= 0 {
		return nil
	}
	type scored struct {
		meta  UserSecret
		tier  int
		score float64
	}
	lowerQuery := strings.ToLower(query)
	queryTokens := secretNameTokens(lowerQuery)
	var ranked []scored
	for _, meta := range ListUserMeta() {
		lowerName := strings.ToLower(meta.Name)
		var s scored
		s.meta = meta
		switch {
		case lowerName == lowerQuery:
			s.tier = 0
		case strings.HasPrefix(lowerName, lowerQuery) || strings.HasPrefix(lowerQuery, lowerName):
			s.tier = 1
			s.score = float64(len(lowerName))
		case strings.Contains(lowerName, lowerQuery) || strings.Contains(lowerQuery, lowerName):
			s.tier = 2
			s.score = float64(len(lowerName))
		default:
			if shared, jaccard := tokenOverlap(queryTokens, secretNameTokens(lowerName)); shared > 0 {
				s.tier = 3
				// More shared tokens first, then the tighter token set.
				s.score = -float64(shared)*10 - jaccard
			} else if score, ok := initialsScore(lowerQuery, meta.Name); ok {
				s.tier = 4
				s.score = score
			} else if score, ok := subsequenceScore(lowerQuery, meta.Name); ok {
				s.tier = 5
				// subsequenceScore rewards tightness, so higher is
				// better; the tier sort wants lower first.
				s.score = -score
			} else if distance := editDistance(lowerQuery, lowerName); distance <= editDistanceLimit(lowerQuery, lowerName) {
				s.tier = 6
				s.score = float64(distance)
			} else {
				continue
			}
		}
		ranked = append(ranked, s)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].tier != ranked[j].tier {
			return ranked[i].tier < ranked[j].tier
		}
		if ranked[i].score != ranked[j].score {
			return ranked[i].score < ranked[j].score
		}
		return ranked[i].meta.Name < ranked[j].meta.Name
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]UserSecret, 0, len(ranked))
	for _, s := range ranked {
		out = append(out, s.meta)
	}
	return out
}

// secretNameTokens splits a lowercased secret name on the separators people
// actually use, so github_token and github-api share the github token.
func secretNameTokens(name string) map[string]bool {
	tokens := map[string]bool{}
	for _, token := range strings.FieldsFunc(name, func(r rune) bool {
		return r == '_' || r == '-' || r == '.'
	}) {
		if token != "" {
			tokens[token] = true
		}
	}
	return tokens
}

func tokenOverlap(a, b map[string]bool) (shared int, jaccard float64) {
	for token := range a {
		if b[token] {
			shared++
		}
	}
	if shared == 0 {
		return 0, 0
	}
	union := len(a) + len(b) - shared
	return shared, float64(shared) / float64(union)
}

// isSecretNameSeparator reports the characters people use to join words in
// a secret name. They carry no identity of their own, so the fuzzy tiers
// ignore them in both the query and the name.
func isSecretNameSeparator(r rune) bool {
	return r == '_' || r == '-' || r == '.' || r == ' '
}

// secretNameRunes returns the name lowercased with separators removed, plus
// a parallel flag for each rune that starts a word: the first rune, one
// after a separator, or a camelCase hump. The word starts are what the
// initials tier reads and what subsequence scoring rewards landing on.
func secretNameRunes(name string) (runes []rune, wordStart []bool) {
	original := []rune(name)
	nextIsStart := true
	for i, r := range original {
		if isSecretNameSeparator(r) {
			nextIsStart = true
			continue
		}
		start := nextIsStart
		if !start && i > 0 && isUpperRune(r) {
			prev := original[i-1]
			// A lower-to-upper step is a hump (gitHub). So is the last
			// capital of an acronym run before a lowercase letter
			// (APIKey splits as API, Key).
			if isLowerRune(prev) || isDigitRune(prev) ||
				(isUpperRune(prev) && i+1 < len(original) && isLowerRune(original[i+1])) {
				start = true
			}
		}
		runes = append(runes, lowerRune(r))
		wordStart = append(wordStart, start)
		nextIsStart = false
	}
	return runes, wordStart
}

func isUpperRune(r rune) bool { return r >= 'A' && r <= 'Z' }
func isLowerRune(r rune) bool { return r >= 'a' && r <= 'z' }
func isDigitRune(r rune) bool { return r >= '0' && r <= '9' }

func lowerRune(r rune) rune {
	if isUpperRune(r) {
		return r + ('a' - 'A')
	}
	return r
}

// fuzzyQueryRunes is the query as the fuzzy tiers see it: lowercased,
// separators dropped. Both fuzzy tiers require at least two letters, since
// a single letter is a subsequence of nearly every name in the store.
func fuzzyQueryRunes(query string) []rune {
	var out []rune
	for _, r := range query {
		if !isSecretNameSeparator(r) {
			out = append(out, lowerRune(r))
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// initialsScore matches the query against the first letters of the name's
// words: gak is github_api_key, oak is openai_api_key. An exact initials
// match beats a query that is only a prefix of the initials, and fewer
// words beats more. Lower score is better, matching the tier sort.
func initialsScore(query, name string) (float64, bool) {
	letters := fuzzyQueryRunes(query)
	if letters == nil {
		return 0, false
	}
	runes, wordStart := secretNameRunes(name)
	var initials []rune
	for i, r := range runes {
		if wordStart[i] {
			initials = append(initials, r)
		}
	}
	if len(letters) > len(initials) {
		return 0, false
	}
	for i, r := range letters {
		if initials[i] != r {
			return 0, false
		}
	}
	score := float64(len(initials)) * 0.01
	if len(letters) < len(initials) {
		score += 1
	}
	return score, true
}

// subsequenceScore matches the whole query as a subsequence of the name, in
// order, the way fzf matches file names: gh, ghtkn, oai and tg find
// github_token, openai_key and telegram_bot_token. The best alignment is
// scored, not the first greedy one: landing on a word start pays most,
// consecutive letters pay next, and skipped letters cost, the first skip
// of a gap more than the rest, so a tight match beats a scattered one and
// a match starting at the first letter beats one buried mid-name. Higher
// score is better. The full query must match; a partial subsequence is a
// different name, not an abbreviation of this one.
func subsequenceScore(query, name string) (float64, bool) {
	letters := fuzzyQueryRunes(query)
	if letters == nil {
		return 0, false
	}
	runes, wordStart := secretNameRunes(name)
	const (
		matchScore       = 10.0
		wordStartBonus   = 8.0
		consecutiveBonus = 4.0
		gapStartPenalty  = 3.0
		gapExtendPenalty = 1.0
		impossible       = -1e18
	)
	// solve(qi, ni, prevMatched, inGap) is the best score for matching
	// letters[qi:] inside runes[ni:]. Names are short, so a memoised
	// search over every alignment is cheap and exact.
	type state struct {
		qi, ni             int
		prevMatched, inGap bool
	}
	memo := map[state]float64{}
	var solve func(qi, ni int, prevMatched, inGap bool) float64
	solve = func(qi, ni int, prevMatched, inGap bool) float64 {
		if qi == len(letters) {
			return 0
		}
		if ni == len(runes) {
			return impossible
		}
		key := state{qi, ni, prevMatched, inGap}
		if best, seen := memo[key]; seen {
			return best
		}
		// Skip this rune: opening a gap costs more than extending one.
		penalty := gapExtendPenalty
		if !inGap {
			penalty = gapStartPenalty
		}
		best := solve(qi, ni+1, false, true) - penalty
		if runes[ni] == letters[qi] {
			gain := matchScore
			if wordStart[ni] {
				gain += wordStartBonus
			}
			if prevMatched {
				gain += consecutiveBonus
			}
			if rest := solve(qi+1, ni+1, true, false); rest > impossible/2 {
				if total := gain + rest; total > best {
					best = total
				}
			}
		}
		memo[key] = best
		return best
	}
	score := solve(0, 0, false, false)
	if score < impossible/2 {
		return 0, false
	}
	// A shorter name is the tighter fit for the same alignment.
	return score - float64(len(runes))*0.01, true
}

// editDistanceLimit bounds the typo tier: a couple of edits on a short name,
// up to a third of the longer name on a long one. Past that the names are
// different secrets, not a misremembering of one.
func editDistanceLimit(a, b string) int {
	longer := len([]rune(a))
	if n := len([]rune(b)); n > longer {
		longer = n
	}
	if limit := longer / 3; limit > 2 {
		return limit
	}
	return 2
}

// editDistance is the Levenshtein distance between two names, in runes.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// List returns all stored secret names.
func List() []string {
	mu.RLock()
	defer mu.RUnlock()
	if defaultStore == nil {
		return nil
	}
	names := make([]string, 0, len(defaultStore.entries))
	for name := range defaultStore.entries {
		names = append(names, name)
	}
	return names
}

// RenameUser moves a user secret to a new name. The value is decrypted
// and re-sealed under the new name, because the ciphertext binds its
// name as additional data: moving the bytes as-is would leave an entry
// that no longer opens. The new name is written first, then the old is
// purged, so a failure mid-move leaves the secret reachable under at
// least one name. Reserved names are refused on both sides, and an
// existing target is never overwritten.
func RenameUser(oldName, newName string) error {
	err := renameUser(oldName, newName)
	if err == nil {
		auditSecret("secret.renamed", newName, map[string]string{"previous_name": oldName})
	}
	return err
}

func renameUser(oldName, newName string) error {
	mu.Lock()
	defer mu.Unlock()
	if defaultStore == nil {
		return fmt.Errorf("secret store not initialized")
	}
	if isInternalLocked(oldName) || isInternalLocked(newName) {
		return fmt.Errorf("secret name is reserved by Ceraa")
	}
	entry, ok := defaultStore.entries[oldName]
	if !ok {
		return fmt.Errorf("secret %q not found", oldName)
	}
	if _, exists := defaultStore.entries[newName]; exists {
		return fmt.Errorf("secret %q already exists", newName)
	}
	value, err := decryptEntry(defaultStore.key, oldName, entry)
	if err != nil {
		return fmt.Errorf("secret store rename: %w", err)
	}
	encrypted, nonce, err := encrypt(defaultStore.key, newName, value)
	if err != nil {
		return fmt.Errorf("secret store rename: %w", err)
	}
	moved := Entry{Encrypted: encrypted, Nonce: nonce, CreatedAt: entry.CreatedAt, Internal: entry.Internal, V: 2}
	if err := defaultStore.persist(newName, moved); err != nil {
		return err
	}
	if err := defaultStore.purgeLocked(oldName); err != nil {
		// Roll the new name back so the store is not left with two copies.
		_ = defaultStore.purgeLocked(newName)
		return fmt.Errorf("secret store rename: %w", err)
	}
	delete(defaultStore.entries, oldName)
	defaultStore.entries[newName] = moved
	return nil
}

// Delete removes a secret.
func Delete(name string) error {
	err := deleteSecret(name)
	if err == nil {
		auditSecret("secret.deleted", name, nil)
	}
	return err
}

func deleteSecret(name string) error {
	mu.Lock()
	defer mu.Unlock()
	if defaultStore == nil {
		return fmt.Errorf("secret store not initialized")
	}
	if err := defaultStore.purgeLocked(name); err != nil {
		return fmt.Errorf("secret store delete: %w", err)
	}
	delete(defaultStore.entries, name)
	return nil
}

// purgeLocked removes one entry and overwrites it first. A bare delete
// in an LSM store is a tombstone: the ciphertext stays readable in the
// older tables until compaction happens to reach it, so a deleted
// secret was deleted in name only. Writing a scrub entry (random bytes
// that open under no name) before the tombstone means the newest
// version of the row carries nothing, and any later compaction or
// snapshot carries the scrub, not the secret. Physical erasure of the
// pre-scrub tables still waits on engine compaction, which the faze
// FFI does not expose; that limit is documented rather than papered
// over. Caller holds mu.
func (s *store) purgeLocked(name string) error {
	scrub := Entry{V: 2}
	scrub.Encrypted = make([]byte, 32)
	scrub.Nonce = make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, scrub.Encrypted); err != nil {
		return err
	}
	if _, err := io.ReadFull(rand.Reader, scrub.Nonce); err != nil {
		return err
	}
	if err := s.persist(name, scrub); err != nil {
		return err
	}
	if s.remote != nil {
		_, err := s.remote.call("secret-delete", name, nil)
		return err
	}
	if s.db == nil {
		return fmt.Errorf("secret store not initialized")
	}
	return s.db.Delete(sessiondb.SecKey(name))
}

// storeKey returns the encryption key for a caller about to encrypt. It takes
// the read lock for the length of one map lookup and nothing longer.
func storeKey() ([]byte, error) {
	mu.RLock()
	defer mu.RUnlock()
	if defaultStore == nil {
		return nil, fmt.Errorf("secret store not initialized")
	}
	return defaultStore.key, nil
}

// persist writes one entry through to the database.
func (s *store) persist(name string, entry Entry) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if s.remote != nil {
		if _, err := s.remote.call("secret-put", name, raw); err != nil {
			return fmt.Errorf("secret store write: %w", err)
		}
		return nil
	}
	if err := s.db.Put(sessiondb.SecKey(name), raw); err != nil {
		return fmt.Errorf("secret store write: %w", err)
	}
	return nil
}

// entryAAD is the additional data a v2 entry seals: its own name, so
// the ciphertext only opens under the name it was written for.
func entryAAD(name string) []byte {
	return []byte("ceraa-secret-v2\x00" + name)
}

func encrypt(key []byte, name, plaintext string) (encrypted, nonce []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, err
	}
	encrypted = gcm.Seal(nil, nonce, []byte(plaintext), entryAAD(name))
	return encrypted, nonce, nil
}

// decryptEntry opens one entry under its name. A v2 entry only opens
// with its name as additional data; a legacy entry (no V) opens the old
// way, so stores written before the binding keep working untouched and
// upgrade entry by entry on rewrite. An unknown future version refuses
// rather than guessing.
func decryptEntry(key []byte, name string, entry Entry) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	var aad []byte
	switch entry.V {
	case 0:
	case 2:
		aad = entryAAD(name)
	default:
		return "", fmt.Errorf("secret store: unsupported entry version %d", entry.V)
	}
	plaintext, err := gcm.Open(nil, entry.Nonce, entry.Encrypted, aad)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// Snapshot returns every stored entry as JSON. It is the daemon's side of the
// session socket: the entries are still encrypted, and the caller decrypts
// with the same key file a direct open would use, so plaintext never crosses
// the socket.
func Snapshot() ([]byte, error) {
	mu.RLock()
	defer mu.RUnlock()
	if defaultStore == nil {
		return nil, fmt.Errorf("secret store not initialized")
	}
	return json.Marshal(defaultStore.entries)
}

// PutEntry stores one entry received over the session socket. The caller has
// already encrypted it; this process owns the database and writes it through.
func PutEntry(name string, raw []byte) error {
	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return fmt.Errorf("secret store entry: %w", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if defaultStore == nil {
		return fmt.Errorf("secret store not initialized")
	}
	defaultStore.entries[name] = entry
	// A value arriving over the socket was created after this process
	// started; arm it here or the daemon scrubs everything except the
	// newest secret. A scrub entry from a purge does not decrypt and
	// arms nothing.
	if value, err := decryptEntry(defaultStore.key, name, entry); err == nil {
		if isInternalLocked(name) {
			redact.RegisterLiteral(value)
		} else {
			redact.RegisterSecretValue(value)
		}
	}
	return defaultStore.persist(name, entry)
}

// DeleteEntry removes one entry received over the session socket.
func DeleteEntry(name string) error {
	mu.Lock()
	defer mu.Unlock()
	if defaultStore == nil {
		return fmt.Errorf("secret store not initialized")
	}
	if err := defaultStore.purgeLocked(name); err != nil {
		return fmt.Errorf("secret store delete: %w", err)
	}
	delete(defaultStore.entries, name)
	return nil
}

// remoteStore speaks the session socket protocol (harness/sessionstore owns
// the server side) so a CLI process can read and write the daemon's secrets.
// The wire is the same framing: a 4-byte big-endian header length, the JSON
// header, then the raw payload.
type remoteStore struct{ sock string }

type remoteRequest struct {
	Op   string `json:"op"`
	Name string `json:"name,omitempty"`
	DLen int    `json:"dlen,omitempty"`
}

type remoteResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	DLen  int    `json:"dlen,omitempty"`
}

// dialRemote connects to the daemon and fetches the encrypted entries. It
// fails when no daemon answers, leaving the direct open as the fallback.
func dialRemote() (*remoteStore, map[string]Entry, error) {
	r := &remoteStore{sock: paths.SocketPath()}
	raw, err := r.call("secret-snapshot", "", nil)
	if err != nil {
		return nil, nil, err
	}
	loaded := make(map[string]Entry)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return nil, nil, fmt.Errorf("decode secret snapshot: %w", err)
		}
	}
	return r, loaded, nil
}

func (r *remoteStore) call(op, name string, data []byte) ([]byte, error) {
	conn, err := net.DialTimeout("unix", r.sock, 300*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, err
	}
	header, err := json.Marshal(remoteRequest{Op: op, Name: name, DLen: len(data)})
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriter(conn)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(header)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return nil, err
	}
	if _, err := w.Write(header); err != nil {
		return nil, err
	}
	if len(data) > 0 {
		if _, err := w.Write(data); err != nil {
			return nil, err
		}
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	resp, payload, err := readRemoteResponse(bufio.NewReaderSize(conn, 64*1024))
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("session socket: %s", resp.Error)
	}
	if !resp.OK {
		return nil, fmt.Errorf("session socket: %s refused", op)
	}
	return payload, nil
}

func readRemoteResponse(r *bufio.Reader) (remoteResponse, []byte, error) {
	var resp remoteResponse
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return resp, nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n > 1<<20 {
		return resp, nil, fmt.Errorf("session socket: header too large: %d", n)
	}
	header := make([]byte, n)
	if _, err := io.ReadFull(r, header); err != nil {
		return resp, nil, err
	}
	if err := json.Unmarshal(header, &resp); err != nil {
		return resp, nil, err
	}
	if resp.DLen == 0 {
		return resp, nil, nil
	}
	if resp.DLen > 1<<29 {
		return resp, nil, fmt.Errorf("session socket: payload too large: %d", resp.DLen)
	}
	payload := make([]byte, resp.DLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return resp, nil, err
	}
	return resp, payload, nil
}
