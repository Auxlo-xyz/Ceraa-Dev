// Package backup makes and restores a whole-install Ceraa backup: one
// encrypted file holding config, sessions, memory, the encrypted secret
// store and its key, the audit log, schedules, group settings and skills,
// so a non-technical owner can move to a new machine or recover from a
// lost disk without knowing where any of it lives.
//
// What is deliberately left out, because it is rebuilt on the new machine
// and carrying it would either bloat the file or clone a live identity:
// logs, downloaded tools and MCP binaries, browser and instruction
// caches, undo snapshots, pid/socket files, and the opentunnel identity
// (a restored install mints a fresh tunnel origin rather than sharing
// the old machine's). The Telegram MTProto session is kept: signing in
// again is the painful part of a move, and the backup passphrase is what
// protects it, exactly as it protects the secret store.
//
// Format: a small plaintext header (so `backup list` can show dates
// without the passphrase) followed by AES-256-GCM encrypted chunks of a
// gzipped tar. The key comes from the passphrase through
// PBKDF2-HMAC-SHA256. The tar carries every file under a root name plus
// a relative path, and a manifest.json last with a SHA-256 per file.
// Nothing is written on restore until the whole file has decrypted and
// every checksum has matched, and the commit itself is staged with a
// rollback journal, so a failed restore leaves the install as it was.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/internal/archivesafety"
	"ceraa/internal/build"
	"ceraa/internal/config"
	"ceraa/internal/paths"
)

// Format identifies a Ceraa backup file. Version is the file format this
// build writes and the newest it reads. MigrationVersion stamps the
// data layout inside, so a future layout change restores through a
// migration step instead of landing files where nothing reads them.
const (
	Format           = "ceraa-backup"
	Version          = 1
	MigrationVersion = 1
	Extension        = ".ceraabak"
)

// KDFIterations is the PBKDF2 work factor for new backups: the OWASP
// recommendation for PBKDF2-HMAC-SHA256. It costs roughly a third of a
// second on modest hardware, paid once per create, verify or restore.
const KDFIterations = 600_000

// Caps on untrusted input. A backup is an install, not a disk image:
// header, manifest, entry count, per-file and total unpacked size are
// all bounded so a crafted file cannot fill the disk or exhaust memory.
const (
	maxHeaderBytes   = 64 << 10
	maxManifestBytes = 32 << 20
	maxEntries       = 100_000
	maxFileBytes     = 2 << 30
	defaultMaxBytes  = 8 << 30
	chunkSize        = 256 << 10
	minIterations    = 100_000
	maxIterations    = 2_000_000
)

var magic = []byte("CERAA-BAK1\n")

// ErrWrongPassphrase is returned when decryption fails. A wrong
// passphrase and a damaged file are indistinguishable by design (that
// is what authenticated encryption means), so the message covers both
// and nothing partial is ever produced.
var ErrWrongPassphrase = errors.New("that passphrase did not open this backup (it may be wrong, or the file may be damaged); nothing was changed")

// Root names one tree a backup carries. The name travels in the
// manifest; the path is local to this install, so a backup made on one
// machine restores into the right tree on another.
type Root struct {
	Name string
	Path string
}

// DefaultRoots is the whole install: the data directory, plus the
// session and skills trees when they live outside it.
func DefaultRoots() []Root {
	data := paths.DataDir()
	roots := []Root{{Name: "data", Path: data}}
	if sessions := paths.SessionDir(); !archivesafety.Within(data, sessions) {
		roots = append(roots, Root{Name: "sessions", Path: sessions})
	}
	if skills := config.SkillsDir(); !archivesafety.Within(data, skills) {
		if _, err := os.Stat(skills); err == nil {
			roots = append(roots, Root{Name: "skills", Path: skills})
		}
	}
	return roots
}

// BackupDir is where backups live by default, inside the data
// directory and excluded from backups themselves.
func BackupDir() string { return filepath.Join(paths.DataDir(), "backups") }

// DefaultName is the file name a backup gets when the owner does not
// choose one: dated, so a folder of them sorts itself.
func DefaultName(now time.Time) string {
	return "ceraa-backup-" + now.Format("20060102-150405") + Extension
}

// FileEntry is one file in the manifest.
type FileEntry struct {
	Root   string `json:"root"`
	Rel    string `json:"rel"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode"`
}

// Manifest is the backup index, stored encrypted inside the payload.
type Manifest struct {
	Format           string      `json:"format"`
	Version          int         `json:"version"`
	MigrationVersion int         `json:"migration_version"`
	AppVersion       string      `json:"app_version"`
	CreatedAt        time.Time   `json:"created_at"`
	Roots            []string    `json:"roots"`
	Files            []FileEntry `json:"files"`
	TotalBytes       int64       `json:"total_bytes"`
}

// Header is the plaintext preamble: enough to list and date a backup
// without the passphrase, nothing about its contents.
type Header struct {
	Format           string    `json:"format"`
	Version          int       `json:"version"`
	MigrationVersion int       `json:"migration_version"`
	AppVersion       string    `json:"app_version"`
	CreatedAt        time.Time `json:"created_at"`
	KDF              string    `json:"kdf"`
	Iterations       int       `json:"iterations"`
	Salt             string    `json:"salt"`
	Cipher           string    `json:"cipher"`
	BaseNonce        string    `json:"base_nonce"`
}

// excludedTop are data-directory trees that never travel: caches,
// downloaded binaries, logs, and the tunnel identity.
var excludedTop = map[string]bool{
	"logs": true, "tools": true, "ocellus": true, "oast": true,
	"instructions": true, "opentunnel": true, "mcps": true,
	"backups": true,
}

// excludedBase are transient files that never travel, in any root.
var excludedBase = map[string]bool{
	"ceraa.pid": true, "pprof-addr": true, "restart-notice": true,
	"diskwatch-state.json": true, "selfupdate-notice.json": true,
	"media-support.json": true,
}

// excluded reports whether root/rel is outside backup scope. The same
// rule decides what a restore may delete in mirror mode, so a restore
// can never remove logs, caches or the tunnel identity either.
func excluded(root, rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if strings.HasPrefix(part, ".backup-staging-") || strings.HasPrefix(part, ".backup-rollback-") {
			return true
		}
	}
	if root == "data" && excludedTop[parts[0]] {
		return true
	}
	if parts[0] == "backups" {
		return true
	}
	// Undo snapshots: sessions/.state under data, .state under a
	// standalone sessions root.
	if parts[0] == ".state" || (len(parts) > 1 && parts[0] == "sessions" && parts[1] == ".state") {
		return true
	}
	base := parts[len(parts)-1]
	if excludedBase[base] || strings.HasSuffix(base, ".sock") || strings.HasSuffix(base, ".tmp") {
		return true
	}
	return false
}

type collected struct {
	root string
	rel  string
	abs  string
	size int64
	mode fs.FileMode
}

// collect walks the roots and lists what a backup carries. Symlinks
// are skipped, never followed: a link inside the data tree pointing
// outside it must not smuggle outside files into the backup.
func collect(roots []Root, excludeAbs map[string]bool) ([]collected, []string, error) {
	var files []collected
	var skipped []string
	for _, root := range roots {
		info, err := os.Stat(root.Path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, nil, fmt.Errorf("read %s: %w", root.Path, err)
		}
		if !info.IsDir() {
			return nil, nil, fmt.Errorf("%s is not a directory", root.Path)
		}
		err = filepath.WalkDir(root.Path, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p == root.Path {
				return nil
			}
			rel, relErr := filepath.Rel(root.Path, p)
			if relErr != nil {
				return relErr
			}
			rel = filepath.ToSlash(rel)
			if excluded(root.Name, rel) || excludeAbs[filepath.Clean(p)] {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				skipped = append(skipped, root.Name+"/"+rel+" (link, not followed)")
				return nil
			}
			if d.IsDir() {
				return nil
			}
			fi, statErr := d.Info()
			if statErr != nil {
				return statErr
			}
			if !fi.Mode().IsRegular() {
				skipped = append(skipped, root.Name+"/"+rel+" (not a regular file)")
				return nil
			}
			if fi.Size() > maxFileBytes {
				return fmt.Errorf("%s is larger than a backup can carry (%d bytes)", p, fi.Size())
			}
			files = append(files, collected{root: root.Name, rel: rel, abs: p, size: fi.Size(), mode: fi.Mode().Perm()})
			if len(files) > maxEntries {
				return fmt.Errorf("more than %d files; refusing to back up an unbounded tree", maxEntries)
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].root != files[j].root {
			return files[i].root < files[j].root
		}
		return files[i].rel < files[j].rel
	})
	return files, skipped, nil
}

// CreateOptions controls a backup.
type CreateOptions struct {
	Roots      []Root // empty means DefaultRoots
	Passphrase string
	Force      bool // overwrite an existing file at the destination
	// Iterations overrides the KDF work factor; tests use a small
	// value, production leaves it zero.
	Iterations int
}

// CreateResult reports what was written.
type CreateResult struct {
	Path       string   `json:"path"`
	Files      int      `json:"files"`
	TotalBytes int64    `json:"total_bytes"`
	Skipped    []string `json:"skipped,omitempty"`
	Manifest   Manifest `json:"-"`
}

// Create writes an encrypted whole-install backup to dest, atomically:
// a partial file is never left at the destination.
func Create(dest string, opts CreateOptions) (*CreateResult, error) {
	if len(opts.Passphrase) < 8 {
		return nil, fmt.Errorf("choose a passphrase of at least 8 characters; it is the only thing protecting this backup")
	}
	roots := opts.Roots
	if len(roots) == 0 {
		roots = DefaultRoots()
	}
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(destAbs); err == nil && !opts.Force {
		return nil, fmt.Errorf("%s already exists; choose another name or pass --force", dest)
	}
	files, skipped, err := collect(roots, map[string]bool{destAbs: true})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("nothing to back up yet: no Ceraa data found in %s", roots[0].Path)
	}
	iterations := opts.Iterations
	if iterations == 0 {
		iterations = KDFIterations
	}
	salt := make([]byte, 16)
	baseNonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(baseNonce); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	header := Header{
		Format: Format, Version: Version, MigrationVersion: MigrationVersion,
		AppVersion: build.Version, CreatedAt: now,
		KDF: "pbkdf2-hmac-sha256", Iterations: iterations,
		Salt:   base64.StdEncoding.EncodeToString(salt),
		Cipher: "aes-256-gcm-chunked", BaseNonce: base64.StdEncoding.EncodeToString(baseNonce),
	}
	headerRaw, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	aad := append(append(append([]byte{}, magic...), byte(len(headerRaw)>>24), byte(len(headerRaw)>>16), byte(len(headerRaw)>>8), byte(len(headerRaw))), headerRaw...)
	gcm, err := deriveGCM(opts.Passphrase, salt, iterations)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(destAbs), 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(destAbs), ".ceraa-backup-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(aad); err != nil {
		tmp.Close()
		return nil, err
	}
	enc := &chunkWriter{w: tmp, gcm: gcm, baseNonce: baseNonce, aad: aad}
	gz, err := gzip.NewWriterLevel(enc, gzip.DefaultCompression)
	if err != nil {
		tmp.Close()
		return nil, err
	}
	tw := tar.NewWriter(gz)
	manifest := Manifest{
		Format: Format, Version: Version, MigrationVersion: MigrationVersion,
		AppVersion: build.Version, CreatedAt: now,
	}
	for _, root := range roots {
		manifest.Roots = append(manifest.Roots, root.Name)
	}
	for _, file := range files {
		entry, err := writeFile(tw, file)
		if err != nil {
			tmp.Close()
			return nil, err
		}
		manifest.Files = append(manifest.Files, entry)
		manifest.TotalBytes += entry.Size
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(manifestRaw)), ModTime: now}); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tw.Write(manifestRaw); err != nil {
		tmp.Close()
		return nil, err
	}
	for _, closer := range []io.Closer{tw, gz} {
		if err := closer.Close(); err != nil {
			tmp.Close()
			return nil, err
		}
	}
	if err := enc.finish(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpName, destAbs); err != nil {
		return nil, err
	}
	return &CreateResult{Path: destAbs, Files: len(manifest.Files), TotalBytes: manifest.TotalBytes, Skipped: skipped, Manifest: manifest}, nil
}

// writeFile streams one file into the tar, hashing the bytes actually
// copied. A file that shrinks mid-read fails the backup rather than
// landing truncated; one that grows is captured as of the size seen.
func writeFile(tw *tar.Writer, file collected) (FileEntry, error) {
	f, err := os.Open(file.abs)
	if err != nil {
		return FileEntry{}, err
	}
	defer f.Close()
	if err := tw.WriteHeader(&tar.Header{
		Name: file.root + "/" + file.rel, Mode: int64(file.mode),
		Size: file.size, ModTime: time.Now().UTC(),
	}); err != nil {
		return FileEntry{}, err
	}
	hash := sha256.New()
	copied, err := io.CopyN(io.MultiWriter(tw, hash), f, file.size)
	if err != nil {
		return FileEntry{}, fmt.Errorf("%s changed while backing up; try again when Ceraa is idle: %w", file.abs, err)
	}
	return FileEntry{
		Root: file.root, Rel: file.rel, Size: copied,
		SHA256: hex.EncodeToString(hash.Sum(nil)), Mode: uint32(file.mode),
	}, nil
}

func deriveGCM(passphrase string, salt []byte, iterations int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, iterations, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// chunkWriter encrypts a stream in fixed-size GCM chunks. Each chunk's
// nonce is the base nonce with the chunk counter XORed in, and the
// header plus counter plus a final flag are authenticated data, so
// chunks cannot be reordered, dropped, or truncated silently.
type chunkWriter struct {
	w         io.Writer
	gcm       cipher.AEAD
	baseNonce []byte
	aad       []byte
	buf       []byte
	counter   uint64
	err       error
}

func chunkAAD(aad []byte, counter uint64, final bool) []byte {
	out := make([]byte, 0, len(aad)+9)
	out = append(out, aad...)
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], counter)
	out = append(out, raw[:]...)
	if final {
		out = append(out, 1)
	} else {
		out = append(out, 0)
	}
	return out
}

func chunkNonce(base []byte, counter uint64) []byte {
	nonce := append([]byte{}, base...)
	for i := 0; i < 8; i++ {
		nonce[len(nonce)-1-i] ^= byte(counter >> (8 * i))
	}
	return nonce
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	c.buf = append(c.buf, p...)
	for len(c.buf) >= chunkSize {
		if err := c.seal(c.buf[:chunkSize], false); err != nil {
			c.err = err
			return 0, err
		}
		c.buf = append([]byte{}, c.buf[chunkSize:]...)
	}
	return len(p), nil
}

func (c *chunkWriter) seal(plain []byte, final bool) error {
	sealed := c.gcm.Seal(nil, chunkNonce(c.baseNonce, c.counter), plain, chunkAAD(c.aad, c.counter, final))
	c.counter++
	var raw [4]byte
	binary.BigEndian.PutUint32(raw[:], uint32(len(sealed)))
	if _, err := c.w.Write(raw[:]); err != nil {
		return err
	}
	_, err := c.w.Write(sealed)
	return err
}

func (c *chunkWriter) finish() error {
	if c.err != nil {
		return c.err
	}
	return c.seal(c.buf, true)
}

// chunkReader is the decrypting inverse. Reaching EOF before the final
// chunk, or finding bytes after it, is an error.
type chunkReader struct {
	r         io.Reader
	gcm       cipher.AEAD
	baseNonce []byte
	aad       []byte
	buf       []byte
	counter   uint64
	final     bool
	err       error
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		if c.final {
			// Anything after the final chunk is tampering or a
			// second file glued on; refuse it.
			var extra [1]byte
			n, err := c.r.Read(extra[:])
			if n > 0 {
				c.err = fmt.Errorf("extra data after the end of the backup")
				return 0, c.err
			}
			if err != nil && err != io.EOF {
				c.err = err
				return 0, err
			}
			c.err = io.EOF
			return 0, io.EOF
		}
		var raw [4]byte
		if _, err := io.ReadFull(c.r, raw[:]); err != nil {
			c.err = fmt.Errorf("this backup is incomplete (truncated file)")
			return 0, c.err
		}
		length := binary.BigEndian.Uint32(raw[:])
		if length == 0 || length > chunkSize+64 {
			c.err = ErrWrongPassphrase
			return 0, c.err
		}
		sealed := make([]byte, length)
		if _, err := io.ReadFull(c.r, sealed); err != nil {
			c.err = fmt.Errorf("this backup is incomplete (truncated file)")
			return 0, c.err
		}
		plain, err := c.gcm.Open(nil, chunkNonce(c.baseNonce, c.counter), sealed, chunkAAD(c.aad, c.counter, false))
		final := false
		if err != nil {
			plain, err = c.gcm.Open(nil, chunkNonce(c.baseNonce, c.counter), sealed, chunkAAD(c.aad, c.counter, true))
			final = err == nil
		}
		if err != nil {
			c.err = ErrWrongPassphrase
			return 0, c.err
		}
		c.counter++
		c.final = final
		c.buf = plain
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// readHeader parses and validates the plaintext preamble, returning it
// with the authenticated header bytes and the reader positioned at the
// first encrypted chunk.
func readHeader(r io.Reader) (*Header, []byte, error) {
	prefix := make([]byte, len(magic)+4)
	if _, err := io.ReadFull(r, prefix); err != nil {
		return nil, nil, fmt.Errorf("this is not a Ceraa backup file")
	}
	if string(prefix[:len(magic)]) != string(magic) {
		return nil, nil, fmt.Errorf("this is not a Ceraa backup file")
	}
	length := binary.BigEndian.Uint32(prefix[len(magic):])
	if length == 0 || length > maxHeaderBytes {
		return nil, nil, fmt.Errorf("this backup header is damaged")
	}
	raw := make([]byte, length)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, nil, fmt.Errorf("this backup is incomplete (truncated file)")
	}
	var header Header
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, nil, fmt.Errorf("this backup header is damaged")
	}
	if header.Format != Format {
		return nil, nil, fmt.Errorf("this is not a Ceraa backup file")
	}
	if header.Version > Version {
		return nil, nil, fmt.Errorf("this backup was made by a newer Ceraa (format %d); update Ceraa first, then restore", header.Version)
	}
	if header.MigrationVersion > MigrationVersion {
		return nil, nil, fmt.Errorf("this backup holds a newer data layout (migration %d); update Ceraa first, then restore", header.MigrationVersion)
	}
	if header.KDF != "pbkdf2-hmac-sha256" || header.Cipher != "aes-256-gcm-chunked" {
		return nil, nil, fmt.Errorf("this backup uses protection this Ceraa does not understand")
	}
	if header.Iterations < minIterations || header.Iterations > maxIterations {
		return nil, nil, fmt.Errorf("this backup header is damaged")
	}
	return &header, append(prefix, raw...), nil
}

// ReadHeader reads only the plaintext preamble of a backup file.
func ReadHeader(filePath string) (*Header, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	header, _, err := readHeader(f)
	return header, err
}

// Listed is one backup found in a directory.
type Listed struct {
	Name   string    `json:"name"`
	Path   string    `json:"path"`
	Size   int64     `json:"size"`
	Header *Header   `json:"header,omitempty"`
	Error  string    `json:"error,omitempty"`
	ModAt  time.Time `json:"modified_at"`
}

// List shows the backups in dir, newest first. A damaged file is
// listed with its error rather than hidden.
func List(dir string) ([]Listed, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Listed{}, nil
		}
		return nil, err
	}
	listed := []Listed{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), Extension) {
			continue
		}
		item := Listed{Name: entry.Name(), Path: filepath.Join(dir, entry.Name())}
		if info, err := entry.Info(); err == nil {
			item.Size = info.Size()
			item.ModAt = info.ModTime()
		}
		header, err := ReadHeader(item.Path)
		if err != nil {
			item.Error = err.Error()
		} else {
			item.Header = header
		}
		listed = append(listed, item)
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].ModAt.After(listed[j].ModAt) })
	return listed, nil
}

// openPayload decrypts a backup file into a tar reader.
func openPayload(filePath, passphrase string) (*tar.Reader, io.Closer, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, nil, err
	}
	header, aad, err := readHeader(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	salt, err := base64.StdEncoding.DecodeString(header.Salt)
	if err != nil || len(salt) < 16 {
		f.Close()
		return nil, nil, fmt.Errorf("this backup header is damaged")
	}
	baseNonce, err := base64.StdEncoding.DecodeString(header.BaseNonce)
	if err != nil || len(baseNonce) != 12 {
		f.Close()
		return nil, nil, fmt.Errorf("this backup header is damaged")
	}
	gcm, err := deriveGCM(passphrase, salt, header.Iterations)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	dec := &chunkReader{r: f, gcm: gcm, baseNonce: baseNonce, aad: aad}
	gz, err := gzip.NewReader(dec)
	if err != nil {
		f.Close()
		if errors.Is(err, ErrWrongPassphrase) {
			return nil, nil, err
		}
		return nil, nil, ErrWrongPassphrase
	}
	return tar.NewReader(gz), f, nil
}

// scan decrypts and fully validates a backup without writing anything:
// every entry is a regular file under a known root, sizes and hashes
// match the manifest exactly, and the manifest matches the entries.
// onFile, when set, receives each file's contents (already bounded and
// hash-checked after it returns) for extraction.
func scan(filePath, passphrase string, maxBytes int64, onFile func(entry FileEntry, body io.Reader) error) (*Manifest, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	tr, closer, err := openPayload(filePath, passphrase)
	if err != nil {
		return nil, err
	}
	defer closer.Close()

	var manifest *Manifest
	seen := map[string]FileEntry{}
	var total int64
	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, ErrWrongPassphrase) {
				return nil, err
			}
			return nil, fmt.Errorf("this backup is damaged: %w", err)
		}
		entries++
		if entries > maxEntries+1 {
			return nil, fmt.Errorf("this backup holds too many files; refusing it")
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("this backup holds an entry that is not a regular file (%s); refusing it", hdr.Name)
		}
		if hdr.Size < 0 || hdr.Size > maxFileBytes {
			return nil, fmt.Errorf("this backup holds an oversized file (%s); refusing it", hdr.Name)
		}
		total += hdr.Size
		if total > maxBytes {
			return nil, fmt.Errorf("this backup unpacks to more than %d bytes; refusing it", maxBytes)
		}
		if hdr.Name == "manifest.json" {
			if manifest != nil {
				return nil, fmt.Errorf("this backup is damaged: two manifests")
			}
			if hdr.Size > maxManifestBytes {
				return nil, fmt.Errorf("this backup manifest is oversized; refusing it")
			}
			raw, err := io.ReadAll(io.LimitReader(tr, maxManifestBytes+1))
			if err != nil {
				return nil, err
			}
			var parsed Manifest
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return nil, fmt.Errorf("this backup manifest is damaged")
			}
			manifest = &parsed
			continue
		}
		root, rel, ok := strings.Cut(hdr.Name, "/")
		if !ok || root == "" || !archivesafety.ValidRel(rel) {
			return nil, fmt.Errorf("this backup holds an unsafe path (%s); refusing it", hdr.Name)
		}
		if excluded(root, rel) {
			return nil, fmt.Errorf("this backup holds a path backups never carry (%s); refusing it", hdr.Name)
		}
		key := root + "/" + rel
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("this backup is damaged: %s appears twice", key)
		}
		hash := sha256.New()
		var body io.Reader = io.TeeReader(tr, hash)
		entry := FileEntry{Root: root, Rel: rel, Size: hdr.Size, Mode: uint32(hdr.Mode) & 0o777}
		if onFile != nil {
			if err := onFile(entry, body); err != nil {
				return nil, err
			}
		} else if _, err := io.Copy(io.Discard, body); err != nil {
			return nil, err
		}
		entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
		seen[key] = entry
	}
	if manifest == nil {
		return nil, fmt.Errorf("this backup is damaged: no manifest")
	}
	if manifest.Format != Format || manifest.Version > Version {
		return nil, fmt.Errorf("this backup was made by a newer Ceraa; update Ceraa first, then restore")
	}
	if manifest.MigrationVersion < 1 || manifest.MigrationVersion > MigrationVersion {
		return nil, fmt.Errorf("this backup holds a data layout this Ceraa cannot restore (migration %d)", manifest.MigrationVersion)
	}
	if len(manifest.Files) != len(seen) {
		return nil, fmt.Errorf("this backup is damaged: manifest lists %d files, archive holds %d", len(manifest.Files), len(seen))
	}
	for _, want := range manifest.Files {
		if !archivesafety.ValidRel(want.Rel) || want.Root == "" {
			return nil, fmt.Errorf("this backup manifest holds an unsafe path (%s/%s); refusing it", want.Root, want.Rel)
		}
		got, ok := seen[want.Root+"/"+want.Rel]
		if !ok {
			return nil, fmt.Errorf("this backup is damaged: %s/%s is in the manifest but not the archive", want.Root, want.Rel)
		}
		if got.Size != want.Size || got.SHA256 != want.SHA256 {
			return nil, fmt.Errorf("this backup is damaged: %s/%s does not match its checksum", want.Root, want.Rel)
		}
	}
	return manifest, nil
}

// Verify decrypts a backup and checks every checksum, writing nothing.
func Verify(filePath, passphrase string) (*Manifest, error) {
	return scan(filePath, passphrase, 0, nil)
}

// Mode decides what a restore does about files already present.
type Mode string

const (
	// ModeFail refuses when any existing file would be replaced.
	ModeFail Mode = "fail"
	// ModeReplace overwrites files the backup carries and keeps
	// everything else. The guided default.
	ModeReplace Mode = "replace"
	// ModeMirror makes the install match the backup exactly, moving
	// files the backup does not carry out of the way.
	ModeMirror Mode = "mirror"
)

// Plan is a dry-run restore report, computed without writing.
type Plan struct {
	Manifest  Manifest `json:"manifest"`
	Mode      Mode     `json:"mode"`
	New       []string `json:"new,omitempty"`
	Replace   []string `json:"replace,omitempty"`
	Identical []string `json:"identical,omitempty"`
	Extra     []string `json:"extra,omitempty"`
	Blocked   []string `json:"blocked,omitempty"`
}

// planFor compares a verified manifest against the target roots.
func planFor(manifest *Manifest, roots []Root, mode Mode) (*Plan, error) {
	byName := map[string]Root{}
	for _, root := range roots {
		byName[root.Name] = root
	}
	plan := &Plan{Manifest: *manifest, Mode: mode}
	inBackup := map[string]bool{}
	for _, entry := range manifest.Files {
		root, ok := byName[entry.Root]
		if !ok {
			return nil, fmt.Errorf("this backup carries a %q tree this install does not have; refusing to guess where it belongs", entry.Root)
		}
		key := entry.Root + "/" + entry.Rel
		inBackup[key] = true
		// The target is resolved with symlinks evaluated, so a
		// symlinked directory inside the root cannot carry the
		// restore outside it; such an entry is blocked in the plan,
		// before anything writes.
		target, err := archivesafety.ResolveTarget(root.Path, entry.Rel)
		if err != nil {
			plan.Blocked = append(plan.Blocked, key+" (a link in its path escapes the root)")
			continue
		}
		info, err := os.Lstat(target)
		switch {
		case os.IsNotExist(err):
			plan.New = append(plan.New, key)
		case err != nil:
			return nil, err
		case !info.Mode().IsRegular():
			plan.Blocked = append(plan.Blocked, key+" (a folder or link is in the way)")
		default:
			sum, err := hashFile(target)
			if err != nil {
				return nil, err
			}
			if sum == entry.SHA256 && info.Size() == entry.Size {
				plan.Identical = append(plan.Identical, key)
			} else {
				plan.Replace = append(plan.Replace, key)
			}
		}
	}
	existing, _, err := collect(roots, nil)
	if err != nil {
		return nil, err
	}
	for _, file := range existing {
		key := file.root + "/" + file.rel
		if !inBackup[key] {
			plan.Extra = append(plan.Extra, key)
		}
	}
	sort.Strings(plan.New)
	sort.Strings(plan.Replace)
	sort.Strings(plan.Identical)
	sort.Strings(plan.Extra)
	sort.Strings(plan.Blocked)
	return plan, nil
}

func hashFile(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// RestorePlan verifies a backup and reports what restoring it would
// do, writing nothing.
func RestorePlan(filePath, passphrase string, roots []Root, mode Mode) (*Plan, error) {
	if len(roots) == 0 {
		roots = DefaultRoots()
	}
	manifest, err := scan(filePath, passphrase, 0, nil)
	if err != nil {
		return nil, err
	}
	return planFor(manifest, roots, mode)
}

// RestoreOptions controls a restore.
type RestoreOptions struct {
	Roots      []Root // empty means DefaultRoots
	Passphrase string
	Mode       Mode // empty means ModeReplace
	DryRun     bool
	// SnapshotDir receives the automatic pre-restore backup of the
	// current install. Empty means BackupDir.
	SnapshotDir string
	// NoSnapshot skips the pre-restore backup. The CLI never sets it;
	// it exists for restoring onto a known-empty install in tests.
	NoSnapshot bool
	MaxBytes   int64
}

// RestoreResult reports what a restore did.
type RestoreResult struct {
	Plan         *Plan  `json:"plan"`
	SnapshotPath string `json:"snapshot_path,omitempty"`
	Restored     int    `json:"restored"`
	RemovedExtra int    `json:"removed_extra"`
	StampPath    string `json:"stamp_path,omitempty"`
}

// commitHook lets tests inject a failure mid-commit to prove rollback.
var commitHook func(step int) error

type journalOp struct {
	target string // final location
	backup string // where the original was moved, "" if none
	placed bool   // a new file was renamed into target
}

// Restore verifies a backup in full, snapshots the current install,
// then commits from staging with rollback on any failure.
func Restore(filePath string, opts RestoreOptions) (*RestoreResult, error) {
	roots := opts.Roots
	if len(roots) == 0 {
		roots = DefaultRoots()
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeReplace
	}
	if mode != ModeFail && mode != ModeReplace && mode != ModeMirror {
		return nil, fmt.Errorf("unknown restore mode %q (want fail, replace or mirror)", mode)
	}
	manifest, err := scan(filePath, opts.Passphrase, opts.MaxBytes, nil)
	if err != nil {
		return nil, err
	}
	plan, err := planFor(manifest, roots, mode)
	if err != nil {
		return nil, err
	}
	result := &RestoreResult{Plan: plan}
	if opts.DryRun {
		return result, nil
	}
	if len(plan.Blocked) > 0 {
		return nil, fmt.Errorf("cannot restore: %s. Move those aside and try again; nothing was changed", strings.Join(plan.Blocked, ", "))
	}
	if mode == ModeFail && len(plan.Replace) > 0 {
		return nil, fmt.Errorf("cannot restore in fail mode: %d existing files would be replaced (first: %s); nothing was changed", len(plan.Replace), plan.Replace[0])
	}

	byName := map[string]Root{}
	for _, root := range roots {
		byName[root.Name] = root
		if err := os.MkdirAll(root.Path, 0o700); err != nil {
			return nil, err
		}
	}

	// Snapshot the current install first, with the same passphrase, so
	// the way back is the same kind of file as the way in. An empty
	// install has nothing to snapshot.
	if !opts.NoSnapshot && (len(plan.Replace) > 0 || len(plan.Extra) > 0 || len(plan.Identical) > 0) {
		snapshotDir := opts.SnapshotDir
		if snapshotDir == "" {
			snapshotDir = BackupDir()
		}
		stamp := "pre-restore-" + time.Now().UTC().Format("20060102-150405")
		snapshotPath := filepath.Join(snapshotDir, stamp+Extension)
		for n := 2; ; n++ {
			if _, err := os.Stat(snapshotPath); os.IsNotExist(err) {
				break
			}
			snapshotPath = filepath.Join(snapshotDir, fmt.Sprintf("%s-%d%s", stamp, n, Extension))
		}
		if _, err := Create(snapshotPath, CreateOptions{Roots: roots, Passphrase: opts.Passphrase}); err != nil {
			return nil, fmt.Errorf("I could not save a copy of the current install first, so nothing was restored. Try again in a moment.")
		}
		result.SnapshotPath = snapshotPath
	}

	// Stage the extracted files inside each root, so the commit is a
	// rename on the same filesystem, never a copy that can half-land.
	staging := map[string]string{}
	rollbackDirs := map[string]string{}
	cleanup := func() {
		for _, dir := range staging {
			os.RemoveAll(dir)
		}
		for _, dir := range rollbackDirs {
			os.RemoveAll(dir)
		}
	}
	for _, root := range roots {
		stage, err := os.MkdirTemp(root.Path, ".backup-staging-")
		if err != nil {
			cleanup()
			return nil, err
		}
		staging[root.Name] = stage
		roll, err := os.MkdirTemp(root.Path, ".backup-rollback-")
		if err != nil {
			cleanup()
			return nil, err
		}
		rollbackDirs[root.Name] = roll
	}
	identical := map[string]bool{}
	for _, key := range plan.Identical {
		identical[key] = true
	}
	_, err = scan(filePath, opts.Passphrase, opts.MaxBytes, func(entry FileEntry, body io.Reader) error {
		if identical[entry.Root+"/"+entry.Rel] {
			_, err := io.Copy(io.Discard, body)
			return err
		}
		dest, err := archivesafety.ResolveTarget(staging[entry.Root], entry.Rel)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		mode := fs.FileMode(entry.Mode)
		if mode == 0 {
			mode = 0o600
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, body); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		cleanup()
		return nil, err
	}

	var journal []journalOp
	var createdDirs []string
	rollback := func() {
		for i := len(journal) - 1; i >= 0; i-- {
			op := journal[i]
			if op.placed {
				os.Remove(op.target)
			}
			if op.backup != "" {
				os.MkdirAll(filepath.Dir(op.target), 0o700)
				os.Rename(op.backup, op.target)
			}
		}
		for i := len(createdDirs) - 1; i >= 0; i-- {
			os.Remove(createdDirs[i]) // only succeeds when empty
		}
	}
	step := 0
	commit := func(rootName, rel string, staged string) error {
		step++
		if commitHook != nil {
			if err := commitHook(step); err != nil {
				return err
			}
		}
		root := byName[rootName]
		// Resolved with symlinks evaluated at commit time as well as
		// plan time: the tree may have changed since the plan, and
		// the commit is what writes.
		target, err := archivesafety.ResolveTarget(root.Path, rel)
		if err != nil {
			return err
		}
		// Record directories the commit creates, for rollback. The
		// root itself exists by now, so the walk stops at or below it.
		for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				createdDirs = append(createdDirs, dir)
			} else {
				break
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		op := journalOp{target: target}
		if _, err := os.Lstat(target); err == nil {
			held := filepath.Join(rollbackDirs[rootName], filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(held), 0o700); err != nil {
				return err
			}
			if err := os.Rename(target, held); err != nil {
				return err
			}
			op.backup = held
		}
		journal = append(journal, op)
		if staged != "" {
			if err := os.Rename(staged, target); err != nil {
				return err
			}
			journal[len(journal)-1].placed = true
		}
		return nil
	}

	for _, entry := range manifest.Files {
		key := entry.Root + "/" + entry.Rel
		if identical[key] {
			continue
		}
		staged := filepath.Join(staging[entry.Root], filepath.FromSlash(entry.Rel))
		if err := commit(entry.Root, entry.Rel, staged); err != nil {
			rollback()
			cleanup()
			return nil, fmt.Errorf("restore failed partway and was rolled back; your install is as it was: %w", err)
		}
		result.Restored++
	}
	if mode == ModeMirror {
		for _, key := range plan.Extra {
			rootName, rel, _ := strings.Cut(key, "/")
			if err := commit(rootName, rel, ""); err != nil {
				rollback()
				cleanup()
				return nil, fmt.Errorf("restore failed partway and was rolled back; your install is as it was: %w", err)
			}
			result.RemovedExtra++
		}
	}

	// Migration stamp: what was restored, from which layout, when. It
	// is written through the same journal, so it cannot claim a
	// restore that rolled back.
	if dataRoot, ok := byName["data"]; ok {
		stamp := map[string]any{
			"restored_at":        time.Now().UTC(),
			"backup_created_at":  manifest.CreatedAt,
			"backup_app_version": manifest.AppVersion,
			"from_migration":     manifest.MigrationVersion,
			"to_migration":       MigrationVersion,
			"mode":               string(mode),
			"snapshot":           result.SnapshotPath,
		}
		raw, err := json.MarshalIndent(stamp, "", "  ")
		if err == nil {
			staged := filepath.Join(staging["data"], "backup-restore.json")
			if err := os.WriteFile(staged, append(raw, '\n'), 0o600); err == nil {
				if err := commit("data", "backup-restore.json", staged); err != nil {
					rollback()
					cleanup()
					return nil, fmt.Errorf("restore failed partway and was rolled back; your install is as it was: %w", err)
				}
				result.StampPath = filepath.Join(dataRoot.Path, "backup-restore.json")
			}
		}
	}
	cleanup()
	return result, nil
}
