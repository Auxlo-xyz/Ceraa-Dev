// Package sessionbundle moves a whole session between Ceraa installs: the
// full record (messages, runs, operations), the sidecars that sit
// beside it, and the files the session touched.
//
// A bundle is a tar.gz with a manifest.json first, one JSON record per
// session, the sidecar documents, and file contents named by hash. Absolute
// paths never decide where an import writes: each file is recorded as a root
// name plus a relative path, and an import resolves that against its own
// roots, so a bundle made on one machine restores into the right tree on
// another and can never escape it.
package sessionbundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"
	"ceraa/internal/archivesafety"
	"ceraa/internal/pathguard"
)

// Format identifies a Ceraa session bundle, and Version is the schema this
// build writes and the newest it reads. A newer bundle is refused rather than
// half-understood.
const (
	Format  = "ceraa-session-bundle"
	Version = 1
)

// Import and export caps. A bundle is a session and the files it
// touched, not a disk image: entries, per-file size and total unpacked
// size are all bounded so a crafted archive cannot fill the disk or
// exhaust memory on the way in.
const (
	defaultMaxImportBytes = 512 << 20
	maxBundleEntries      = 10000
	maxBundleFileBytes    = 256 << 20
	maxExportFileBytes    = 256 << 20
)

// sidecarSuffixes are the documents kept beside a session record. They are
// exported with it because a session restored without its goal, todos, or
// compaction archive is not the session that was exported. The goal entry
// is the bundle's name for the goal document: current goals live in the
// faze doc namespace, not in a <id>.goal.json file, so Export reads it
// through the goal store and Import writes it back there. The plain file
// is only a fallback for records written before that move.
var sidecarSuffixes = []string{".memory.json", ".compacted.json", ".todos.json", ".goal.json"}

// Store is the part of sessionstore.Store a bundle needs. It is an interface
// so the bundle logic can be tested against an in-memory store, and
// *sessionstore.Store satisfies it.
type Store interface {
	Exists(id string) bool
	Load(id string) (*sessionstore.Session, error)
	Save(sess *sessionstore.Session) error
	Dir() string
}

// Root names one tree files may be exported from and imported into. The name
// is what travels in the manifest; the path is local to this install.
type Root struct {
	Name string
	Path string
}

// Options controls what an export carries.
type Options struct {
	// WithFiles includes the contents of the associated files. Without it the
	// manifest still lists them, so an import knows what it is missing.
	WithFiles bool
	// Roots are the only trees a file may be read from, in priority order.
	Roots []Root
	// IncludeSensitive includes credential material (.env, key files,
	// the data and session trees) among the touched files. Off by
	// default: a session that merely read .env must not export it
	// because file inclusion was left on.
	IncludeSensitive bool
}

// FileEntry is one file a session touched. Root and Rel are the portable
// address; Path is the exporting machine's absolute path, for the report only.
type FileEntry struct {
	Root     string `json:"root"`
	Rel      string `json:"rel"`
	Path     string `json:"path,omitempty"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256,omitempty"`
	Included bool   `json:"included"`
}

// SessionEntry describes one record in the bundle without carrying it.
type SessionEntry struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	ParentID string `json:"parent_id,omitempty"`
	Kind     string `json:"kind,omitempty"`
}

// Manifest is the bundle index.
type Manifest struct {
	Format    string         `json:"format"`
	Version   int            `json:"version"`
	CreatedAt time.Time      `json:"created_at"`
	Session   string         `json:"session"`
	Sessions  []SessionEntry `json:"sessions"`
	Sidecars  []string       `json:"sidecars,omitempty"`
	Files     []FileEntry    `json:"files,omitempty"`
}

// ImportOptions controls what an import writes.
type ImportOptions struct {
	// Roots are this install's trees, matched to the manifest by name.
	Roots []Root
	// Force overwrites an existing session, its sidecars and files. Without
	// it a collision aborts the import before anything is written.
	Force bool
	// TempDir is where the bundle is unpacked before any of it is committed.
	// Empty uses the system temporary directory.
	TempDir string
	// MaxBytes bounds the unpacked bundle. Zero means the default cap;
	// there is no unbounded import, because the archive is untrusted
	// input and a gzip bomb is a disk-filling request.
	MaxBytes int64
}

// ImportResult reports what an import wrote and what it left alone.
type ImportResult struct {
	Sessions      []string `json:"sessions"`
	FilesRestored []string `json:"files_restored,omitempty"`
	FilesSkipped  []string `json:"files_skipped,omitempty"`
}

// Inspection is a dry-run import report: what the bundle carries and what
// an import would restore, skip, or collide with, computed without writing.
type Inspection struct {
	Manifest     *Manifest `json:"manifest"`
	Existing     []string  `json:"existing_sessions,omitempty"`
	FilesRestore []string  `json:"files_restore,omitempty"`
	FilesSkip    []string  `json:"files_skip,omitempty"`
	NeedsForce   bool      `json:"needs_force"`
}

// ExistsError says an import would overwrite sessions that already exist.
type ExistsError struct{ IDs []string }

func (e *ExistsError) Error() string {
	return fmt.Sprintf("session already exists: %s (use force to overwrite)", strings.Join(e.IDs, ", "))
}

// Export writes one session and the files it touched to w.
func Export(store Store, id string, w io.Writer, opts Options) (*Manifest, error) {
	if !store.Exists(id) {
		return nil, fmt.Errorf("session %q not found", id)
	}
	sess, err := store.Load(id)
	if err != nil {
		return nil, err
	}
	manifest := &Manifest{
		Format:    Format,
		Version:   Version,
		CreatedAt: time.Now().UTC(),
		Session:   id,
		Sessions: []SessionEntry{{
			ID:       sess.ID,
			Title:    sess.DisplayTitle(),
			ParentID: sess.ParentID,
			Kind:     sess.Kind,
		}},
	}

	sidecars := map[string][]byte{}
	for _, suffix := range sidecarSuffixes {
		name := id + suffix
		raw, readErr := os.ReadFile(filepath.Join(store.Dir(), name))
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			return nil, fmt.Errorf("read sidecar %s: %w", name, readErr)
		}
		sidecars[name] = raw
		manifest.Sidecars = append(manifest.Sidecars, name)
	}
	// The goal lives in the faze doc namespace keyed by the session
	// directory, which is also the goal store's directory in production.
	// Reading only the <id>.goal.json sidecar file exported nothing for
	// every current session, so a restored session lost its goal and plan
	// while the manifest claimed completeness. The doc read wins over any
	// plain file the loop above found; failing to read it fails the
	// export rather than silently dropping the goal again.
	goalStore, goalErr := goal.New(store.Dir())
	if goalErr != nil {
		return nil, fmt.Errorf("open goal store: %w", goalErr)
	}
	goalRaw, goalOK, goalErr := goalStore.Raw(goal.SessionKey(id))
	if goalErr != nil {
		return nil, fmt.Errorf("read goal for session %s: %w", id, goalErr)
	}
	if goalOK {
		name := id + ".goal.json"
		if _, seen := sidecars[name]; !seen {
			manifest.Sidecars = append(manifest.Sidecars, name)
		}
		sidecars[name] = goalRaw
	}
	sort.Strings(manifest.Sidecars)

	type pendingFile struct {
		entry FileEntry
		path  string
	}
	var pending []pendingFile
	seen := map[string]bool{}
	for _, candidate := range associatedPaths(sess) {
		root, rel, abs, ok := classify(candidate, opts.Roots)
		if !ok || seen[abs] {
			continue
		}
		seen[abs] = true
		if !opts.IncludeSensitive && pathguard.Sensitive(abs) {
			continue
		}
		info, statErr := os.Stat(abs)
		if statErr != nil {
			continue
		}
		if info.Size() > maxExportFileBytes {
			continue
		}
		entry := FileEntry{Root: root, Rel: rel, Path: abs, Size: info.Size()}
		if opts.WithFiles {
			sum, hashErr := hashFile(abs)
			if hashErr != nil {
				return nil, hashErr
			}
			entry.SHA256 = sum
			entry.Included = true
		}
		manifest.Files = append(manifest.Files, entry)
		pending = append(pending, pendingFile{entry: entry, path: abs})
	}
	sort.Slice(manifest.Files, func(i, j int) bool {
		if manifest.Files[i].Root != manifest.Files[j].Root {
			return manifest.Files[i].Root < manifest.Files[j].Root
		}
		return manifest.Files[i].Rel < manifest.Files[j].Rel
	})

	index, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	sessionJSON, err := json.Marshal(sess)
	if err != nil {
		return nil, fmt.Errorf("encode session %s: %w", id, err)
	}
	// The bundle is unencrypted, so the record and sidecars are scrubbed
	// on the way out: a legacy record written before save-time redaction
	// must not carry a credential into an export. Included file contents
	// are the user's files verbatim, minus sensitive ones above.
	sessionJSON = redactJSON(sessionJSON)
	for name, raw := range sidecars {
		sidecars[name] = redactJSON(raw)
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	if err := writeBytes(tw, "manifest.json", index); err != nil {
		return nil, err
	}
	if err := writeBytes(tw, "sessions/"+id+".json", sessionJSON); err != nil {
		return nil, err
	}
	for _, name := range manifest.Sidecars {
		if err := writeBytes(tw, "sidecars/"+name, sidecars[name]); err != nil {
			return nil, err
		}
	}
	written := map[string]bool{}
	for _, file := range pending {
		if !file.entry.Included || written[file.entry.SHA256] {
			continue
		}
		written[file.entry.SHA256] = true
		if err := writeFile(tw, "files/"+file.entry.SHA256, file.path); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return manifest, nil
}

// redactJSON scrubs a JSON document structurally: string values and
// keys pass through the text redactor, numbers and structure are never
// touched. Running the text redactor over the serialized document
// masked bare numbers whose keys matched a credential shape
// (input_tokens and kin), producing a bundle whose session record no
// longer parsed. A document that is not JSON falls back to plain text
// scrubbing, which is what a sidecar of unknown shape needs.
func redactJSON(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return []byte(redact.SecretsInText(string(raw)))
	}
	encoded, err := json.Marshal(redactJSONValue(doc))
	if err != nil {
		return []byte(redact.SecretsInText(string(raw)))
	}
	return encoded
}

func redactJSONValue(value any) any {
	switch v := value.(type) {
	case string:
		return redact.SecretsInText(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[redact.SecretsInText(k)] = redactJSONValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactJSONValue(item)
		}
		return out
	default:
		return value
	}
}

// unpackBundle extracts and validates a bundle without writing anywhere
// outside its temp dir. The caller removes tmp.
func unpackBundle(r io.Reader, opts ImportOptions) (tmp string, manifest *Manifest, sessions []*sessionstore.Session, ids map[string]bool, err error) {
	tmp, err = os.MkdirTemp(opts.TempDir, "ceraa-session-import-")
	if err != nil {
		return "", nil, nil, nil, err
	}
	fail := func(e error) (string, *Manifest, []*sessionstore.Session, map[string]bool, error) {
		os.RemoveAll(tmp)
		return "", nil, nil, nil, e
	}
	if err := extract(r, tmp, opts.MaxBytes); err != nil {
		return fail(err)
	}
	rawManifest, err := os.ReadFile(filepath.Join(tmp, "manifest.json"))
	if err != nil {
		return fail(fmt.Errorf("bundle has no manifest: %w", err))
	}
	manifest = &Manifest{}
	if err := json.Unmarshal(rawManifest, manifest); err != nil {
		return fail(fmt.Errorf("decode manifest: %w", err))
	}
	if manifest.Format != Format {
		return fail(fmt.Errorf("not a Ceraa session bundle: %q", manifest.Format))
	}
	if manifest.Version < 1 || manifest.Version > Version {
		return fail(fmt.Errorf("bundle version %d is not supported (this build reads up to %d)", manifest.Version, Version))
	}
	if len(manifest.Sessions) == 0 {
		return fail(errors.New("bundle carries no sessions"))
	}
	ids = map[string]bool{}
	for _, entry := range manifest.Sessions {
		if !validSessionID(entry.ID) {
			return fail(fmt.Errorf("invalid session id %q", entry.ID))
		}
		if ids[entry.ID] {
			return fail(fmt.Errorf("session %q appears twice", entry.ID))
		}
		ids[entry.ID] = true
		raw, readErr := os.ReadFile(filepath.Join(tmp, "sessions", entry.ID+".json"))
		if readErr != nil {
			return fail(fmt.Errorf("bundle is missing session %s: %w", entry.ID, readErr))
		}
		var sess sessionstore.Session
		if jsonErr := json.Unmarshal(raw, &sess); jsonErr != nil {
			return fail(fmt.Errorf("decode session %s: %w", entry.ID, jsonErr))
		}
		if sess.ID != entry.ID {
			return fail(fmt.Errorf("session file %s carries id %q", entry.ID, sess.ID))
		}
		sessions = append(sessions, &sess)
	}
	seenSidecars := map[string]bool{}
	for _, name := range manifest.Sidecars {
		if !validSidecar(name, ids) || seenSidecars[name] {
			return fail(fmt.Errorf("invalid sidecar name %q", name))
		}
		seenSidecars[name] = true
		if _, statErr := os.Stat(filepath.Join(tmp, "sidecars", name)); statErr != nil {
			return fail(fmt.Errorf("bundle is missing sidecar %s: %w", name, statErr))
		}
	}
	if len(manifest.Files) > maxBundleEntries {
		return fail(fmt.Errorf("bundle lists %d files, over the %d cap", len(manifest.Files), maxBundleEntries))
	}
	seenFiles := map[string]bool{}
	for _, entry := range manifest.Files {
		key := entry.Root + "\x00" + entry.Rel
		if entry.Root == "" || seenFiles[key] {
			return fail(fmt.Errorf("bundle file entry %q/%q is invalid or duplicated", entry.Root, entry.Rel))
		}
		seenFiles[key] = true
		if !archivesafety.ValidRel(entry.Rel) {
			return fail(fmt.Errorf("bundle file %q escapes its root", entry.Rel))
		}
		if entry.Size < 0 || entry.Size > maxBundleFileBytes {
			return fail(fmt.Errorf("bundle file %q size %d is out of bounds", entry.Rel, entry.Size))
		}
		if !entry.Included {
			continue
		}
		// The hash names the content file, so it must be a plain hash:
		// a manifest naming ../../etc/passwd as a hash otherwise reads
		// arbitrary files into the restore. Content must also hash to
		// the name and match the recorded size before anything writes.
		if !validSHA256(entry.SHA256) {
			return fail(fmt.Errorf("bundle file %q has an invalid content hash", entry.Rel))
		}
		contentPath := filepath.Join(tmp, "files", entry.SHA256)
		info, statErr := os.Stat(contentPath)
		if statErr != nil {
			return fail(fmt.Errorf("bundle is missing content for %q: %w", entry.Rel, statErr))
		}
		if info.Size() != entry.Size {
			return fail(fmt.Errorf("bundle file %q size does not match its content", entry.Rel))
		}
		sum, hashErr := hashFile(contentPath)
		if hashErr != nil || sum != entry.SHA256 {
			return fail(fmt.Errorf("bundle file %q content does not match its hash", entry.Rel))
		}
	}
	// Scope is rederived, never trusted from the bundle: an imported
	// record claiming owner scope would surface in owner recall, and a
	// group record must not import as anything. Unstamped sessions are
	// neither excerpted nor shown excerpts until a local run stamps
	// them. The message-log markers describe the exporting store's
	// layout, not this one, so they clear too.
	for _, sess := range sessions {
		sess.Scope = ""
		sess.MsgLog = false
		sess.MsgSeq = 0
	}
	return tmp, manifest, sessions, ids, nil
}

// Inspect reports what an import would do, writing nothing. It is the
// dry-run an agent shows the user before asking to overwrite.
func Inspect(store Store, r io.Reader, opts ImportOptions) (*Inspection, error) {
	tmp, manifest, _, ids, err := unpackBundle(r, opts)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	out := &Inspection{Manifest: manifest}
	for id := range ids {
		if store.Exists(id) {
			out.Existing = append(out.Existing, id)
		}
	}
	sort.Strings(out.Existing)
	out.NeedsForce = len(out.Existing) > 0
	roots := map[string]string{}
	for _, root := range opts.Roots {
		roots[root.Name] = root.Path
	}
	for _, entry := range manifest.Files {
		if !entry.Included {
			out.FilesSkip = append(out.FilesSkip, entry.Path)
			continue
		}
		rootPath, known := roots[entry.Root]
		if !known {
			out.FilesSkip = append(out.FilesSkip, entry.Path)
			continue
		}
		if !archivesafety.ValidRel(entry.Rel) {
			return nil, fmt.Errorf("bundle file %q escapes its root", entry.Rel)
		}
		target, targetErr := archivesafety.ResolveTarget(rootPath, entry.Rel)
		if targetErr != nil {
			return nil, targetErr
		}
		if _, statErr := os.Stat(target); statErr == nil && !opts.Force {
			out.FilesSkip = append(out.FilesSkip, entry.Path)
			continue
		}
		out.FilesRestore = append(out.FilesRestore, entry.Path)
	}
	return out, nil
}

// Import restores a bundle into store. Nothing is written until the whole
// bundle has been unpacked and validated, so a corrupt or traversal-carrying
// archive leaves the install untouched.
func Import(store Store, r io.Reader, opts ImportOptions) (*ImportResult, error) {
	tmp, manifest, sessions, ids, err := unpackBundle(r, opts)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	var existing []string
	for id := range ids {
		if store.Exists(id) {
			existing = append(existing, id)
		}
	}
	if len(existing) > 0 && !opts.Force {
		sort.Strings(existing)
		return nil, &ExistsError{IDs: existing}
	}

	roots := map[string]string{}
	for _, root := range opts.Roots {
		roots[root.Name] = root.Path
	}
	result := &ImportResult{}
	for _, entry := range manifest.Files {
		if !entry.Included {
			continue
		}
		rootPath, known := roots[entry.Root]
		if !known {
			result.FilesSkipped = append(result.FilesSkipped, entry.Path)
			continue
		}
		if !archivesafety.ValidRel(entry.Rel) {
			return nil, fmt.Errorf("bundle file %q escapes its root", entry.Rel)
		}
		target, targetErr := archivesafety.ResolveTarget(rootPath, entry.Rel)
		if targetErr != nil {
			return nil, targetErr
		}
		if _, statErr := os.Stat(target); statErr == nil && !opts.Force {
			result.FilesSkipped = append(result.FilesSkipped, entry.Path)
			continue
		}
		if copyErr := copyFile(filepath.Join(tmp, "files", entry.SHA256), target); copyErr != nil {
			return nil, copyErr
		}
		result.FilesRestored = append(result.FilesRestored, entry.Path)
	}

	for _, name := range manifest.Sidecars {
		if !validSidecar(name, ids) {
			return nil, fmt.Errorf("invalid sidecar name %q", name)
		}
		raw, readErr := os.ReadFile(filepath.Join(tmp, "sidecars", name))
		if readErr != nil {
			return nil, fmt.Errorf("bundle is missing sidecar %s: %w", name, readErr)
		}
		if strings.HasSuffix(name, ".goal.json") {
			// The goal document belongs in the faze doc namespace the
			// goal store reads, keyed by this install's session
			// directory. Writing it back as a plain <id>.goal.json file
			// restored a document nothing loads.
			sessionID := strings.TrimSuffix(name, ".goal.json")
			goalStore, goalErr := goal.New(store.Dir())
			if goalErr != nil {
				return nil, fmt.Errorf("open goal store: %w", goalErr)
			}
			if !opts.Force {
				// An unreadable namespace (the daemon holds the database
				// and this import runs beside it) does not block the
				// restore: PutRaw falls back to the legacy file, which
				// the goal store imports on next load. The session
				// collision check above already refused a live session,
				// so only an orphan goal could be overwritten this way.
				if _, exists, rawErr := goalStore.Raw(goal.SessionKey(sessionID)); rawErr == nil && exists {
					continue
				}
			}
			if putErr := goalStore.PutRaw(goal.SessionKey(sessionID), stripPrivacyKeys(raw)); putErr != nil {
				return nil, fmt.Errorf("restore goal for session %s: %w", sessionID, putErr)
			}
			continue
		}
		target := filepath.Join(store.Dir(), name)
		if _, statErr := os.Stat(target); statErr == nil && !opts.Force {
			continue
		}
		if writeErr := os.WriteFile(target, stripPrivacyKeys(raw), 0o600); writeErr != nil {
			return nil, fmt.Errorf("restore sidecar %s: %w", name, writeErr)
		}
		_ = os.Chmod(target, 0o600)
	}

	// Sessions go last: a record that appeared before its files and sidecars
	// would be a half-restored session to anything reading the store.
	for _, sess := range sessions {
		if saveErr := store.Save(sess); saveErr != nil {
			return nil, fmt.Errorf("restore session %s: %w", sess.ID, saveErr)
		}
		result.Sessions = append(result.Sessions, sess.ID)
	}
	return result, nil
}

// associatedPaths is every file path the session recorded touching.
func associatedPaths(sess *sessionstore.Session) []string {
	var out []string
	out = append(out, sess.RecordedReads...)
	out = append(out, sess.RecordedWrites...)
	for _, msg := range sess.Messages {
		out = append(out, msg.ToolImages...)
		for _, call := range msg.AllToolCalls() {
			out = append(out, jsonArgPaths(call.Args)...)
		}
	}
	for _, op := range sess.Operations {
		out = append(out, op.Images...)
		out = append(out, argPaths(op.Args)...)
		out = append(out, argPaths(op.SpecArgs)...)
	}
	return out
}

// jsonArgPaths reads a tool call's arguments, which the store keeps as JSON.
func jsonArgPaths(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil
	}
	return argPaths(args)
}

// argPaths pulls the path-bearing arguments out of one tool call. The keys
// are the ones the file tools use; an unknown key is ignored rather than
// guessed at, so a value like an edit's new_text is never mistaken for a path.
func argPaths(args map[string]any) []string {
	if len(args) == 0 {
		return nil
	}
	var out []string
	for _, key := range []string{"path", "file_path", "filePath", "dir", "target", "source", "files"} {
		out = append(out, valuesOf(args[key])...)
	}
	return out
}

func valuesOf(value any) []string {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			out = append(out, valuesOf(item)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, key := range []string{"path", "file_path", "filePath"} {
			out = append(out, valuesOf(v[key])...)
		}
		return out
	default:
		return nil
	}
}

// classify resolves one candidate path into a root and a relative path. It
// accepts absolute paths and paths relative to any root, follows symlinks,
// and refuses anything that lands outside every root.
func classify(candidate string, roots []Root) (rootName, rel, abs string, ok bool) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", "", "", false
	}
	candidates := []string{candidate}
	if !filepath.IsAbs(candidate) {
		for _, root := range roots {
			candidates = append(candidates, filepath.Join(root.Path, candidate))
		}
	}
	for _, c := range candidates {
		absolute, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			continue
		}
		info, err := os.Stat(real)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		for _, root := range roots {
			rootReal, err := filepath.EvalSymlinks(root.Path)
			if err != nil {
				continue
			}
			relative, err := filepath.Rel(rootReal, real)
			// The manifest carries slash form, and only paths the
			// import side will accept are recorded: a file whose
			// name cannot travel (a backslash, say) is skipped at
			// export rather than bundled unrestorably.
			rel := filepath.ToSlash(relative)
			if err != nil || !archivesafety.ValidRel(rel) {
				continue
			}
			return root.Name, rel, real, true
		}
	}
	return "", "", "", false
}

func validSessionID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 200 {
		return false
	}
	if strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return false
	}
	return filepath.Base(id) == id
}

func validSidecar(name string, ids map[string]bool) bool {
	for id := range ids {
		for _, suffix := range sidecarSuffixes {
			if name == id+suffix {
				return true
			}
		}
	}
	return false
}

func hashFile(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// extract unpacks a bundle into dir, accepting only the entry names the
// format defines. Anything else, including links and absolute or parent
// paths, is refused before it can be written.
func extract(r io.Reader, dir string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = defaultMaxImportBytes
	}
	// The cap is on unpacked bytes, counted below as entries land. A
	// limit on the compressed stream alone does not bound a gzip bomb.
	reader := r
	gz, err := gzip.NewReader(reader)
	if err != nil {
		return fmt.Errorf("bundle is not gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	dirReal := dir
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dirReal = real
	}
	var total int64
	entries := 0
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read bundle: %w", err)
		}
		entries++
		if entries > maxBundleEntries {
			return fmt.Errorf("bundle has over %d entries", maxBundleEntries)
		}
		name := path.Clean(filepath.ToSlash(hdr.Name))
		if !validEntryName(name) || seen[name] {
			return fmt.Errorf("unexpected or duplicate bundle entry %q", hdr.Name)
		}
		seen[name] = true
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("bundle entry %q is not a regular file", hdr.Name)
		}
		if hdr.Size < 0 || hdr.Size > maxBundleFileBytes || total+hdr.Size > maxBytes {
			return fmt.Errorf("bundle entry %q exceeds the import size cap", hdr.Name)
		}
		target, err := archivesafety.ResolveTarget(dirReal, name)
		if err != nil {
			return fmt.Errorf("bundle entry %q escapes the import directory", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(out, io.LimitReader(tr, hdr.Size+1))
		total += written
		closeErr := out.Close()
		if copyErr == nil && written != hdr.Size {
			copyErr = fmt.Errorf("bundle entry %q size mismatch", hdr.Name)
		}
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
}

func validEntryName(name string) bool {
	switch {
	case name == "manifest.json":
		return true
	case strings.HasPrefix(name, "sessions/"):
		rest := strings.TrimPrefix(name, "sessions/")
		return strings.HasSuffix(rest, ".json") && validSessionID(strings.TrimSuffix(rest, ".json"))
	case strings.HasPrefix(name, "sidecars/"):
		return !strings.Contains(strings.TrimPrefix(name, "sidecars/"), "/")
	case strings.HasPrefix(name, "files/"):
		rest := strings.TrimPrefix(name, "files/")
		if len(rest) != 64 {
			return false
		}
		for _, c := range rest {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func writeBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: time.Now()}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeFile(tw *tar.Writer, name, source string) error {
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	hdr := &tar.Header{Name: name, Mode: 0o600, Size: info.Size(), ModTime: info.ModTime()}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// stripPrivacyKeys removes privacy scope stamps from an imported
// sidecar. Scope is rederived locally; a bundle must not plant
// owner-scoped memory entries.
func stripPrivacyKeys(raw []byte) []byte {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	var walk func(v any)
	walk = func(v any) {
		switch typed := v.(type) {
		case map[string]any:
			delete(typed, "privacy")
			for _, child := range typed {
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// copyFile restores one file by rename at 0600, never following a
// symlink planted at the target.
func copyFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	if info, err := in.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("bundle content %s is not a regular file", source)
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	out, err := os.CreateTemp(dir, ".ceraa-import-*")
	if err != nil {
		return err
	}
	tmpPath := out.Name()
	defer os.Remove(tmpPath)
	if err := out.Chmod(0o600); err != nil {
		out.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmpPath, target)
}
