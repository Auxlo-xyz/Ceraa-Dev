package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPass = "correct horse battery"

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// fixtureInstall builds a small install covering every category the
// backup promises, plus the trees it must leave out.
func fixtureInstall(t *testing.T) (data, skills string) {
	t.Helper()
	base := t.TempDir()
	data = filepath.Join(base, "data")
	skills = filepath.Join(base, "skills")
	write(t, filepath.Join(data, "config.json"), `{"llm":{}}`)
	write(t, filepath.Join(data, "sessions", "ses-1.json"), `{"id":"ses-1"}`)
	write(t, filepath.Join(data, "sessions", "ses-1.memory.json"), `{"facts":[]}`)
	write(t, filepath.Join(data, "sessions", "secrets.json"), `{"encrypted":"blob"}`)
	write(t, filepath.Join(data, "sessions", "secret.key"), "key-material")
	write(t, filepath.Join(data, "notes", "memory.md"), "remember this")
	write(t, filepath.Join(data, "audit", "audit.jsonl"), `{"seq":1}`+"\n")
	write(t, filepath.Join(data, "scheduler.json"), `{"jobs":[]}`)
	write(t, filepath.Join(data, "bridge-state.json"), `{"groups":{"-100":{}}}`)
	write(t, filepath.Join(skills, "deploy", "SKILL.md"), "# deploy")
	// Left out on purpose.
	write(t, filepath.Join(data, "logs", "ceraa.log"), "log line")
	write(t, filepath.Join(data, "tools", "uv"), "binary")
	write(t, filepath.Join(data, "opentunnel", "home", "identity.key"), "tunnel identity")
	write(t, filepath.Join(data, "sessions", ".state", "snapshots", "x"), "snapshot")
	write(t, filepath.Join(data, "ceraa.pid"), `{"pid":1}`)
	return data, skills
}

func rootsFor(data, skills string) []Root {
	return []Root{{Name: "data", Path: data}, {Name: "skills", Path: skills}}
}

func createFixture(t *testing.T) (string, string, string) {
	t.Helper()
	data, skills := fixtureInstall(t)
	dest := filepath.Join(t.TempDir(), "backup"+Extension)
	result, err := Create(dest, CreateOptions{Roots: rootsFor(data, skills), Passphrase: testPass, Iterations: minIterations})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range result.Manifest.Files {
		key := entry.Root + "/" + entry.Rel
		for _, banned := range []string{"logs/", "tools/", "opentunnel/", ".state/", "ceraa.pid"} {
			if strings.Contains(key, banned) {
				t.Fatalf("backup carries excluded %s", key)
			}
		}
	}
	return dest, data, skills
}

func TestRoundtripRestoreToFreshInstall(t *testing.T) {
	dest, _, _ := createFixture(t)
	base := t.TempDir()
	data := filepath.Join(base, "data")
	skills := filepath.Join(base, "skills")
	result, err := Restore(dest, RestoreOptions{
		Roots: rootsFor(data, skills), Passphrase: testPass,
		SnapshotDir: filepath.Join(base, "snaps"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Restored == 0 || result.SnapshotPath != "" {
		t.Fatalf("fresh restore = %+v, want files restored and no snapshot", result)
	}
	if got := read(t, filepath.Join(data, "config.json")); got != `{"llm":{}}` {
		t.Fatalf("config = %q", got)
	}
	if got := read(t, filepath.Join(data, "sessions", "secret.key")); got != "key-material" {
		t.Fatalf("secret key = %q", got)
	}
	if got := read(t, filepath.Join(skills, "deploy", "SKILL.md")); got != "# deploy" {
		t.Fatalf("skill = %q", got)
	}
	if _, err := os.Stat(filepath.Join(data, "opentunnel")); !os.IsNotExist(err) {
		t.Fatal("tunnel identity was restored; it must be minted fresh")
	}
	stamp := read(t, filepath.Join(data, "backup-restore.json"))
	if !strings.Contains(stamp, `"to_migration": 1`) {
		t.Fatalf("migration stamp = %s", stamp)
	}
	info, err := os.Stat(filepath.Join(data, "sessions", "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret.key mode = %o, want 600", info.Mode().Perm())
	}
}

func TestWrongPassphraseFailsClean(t *testing.T) {
	dest, data, skills := createFixture(t)
	if _, err := Verify(dest, "wrong passphrase entirely"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("verify err = %v, want ErrWrongPassphrase", err)
	}
	before := read(t, filepath.Join(data, "config.json"))
	if _, err := Restore(dest, RestoreOptions{Roots: rootsFor(data, skills), Passphrase: "wrong passphrase entirely"}); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("restore err = %v", err)
	}
	if got := read(t, filepath.Join(data, "config.json")); got != before {
		t.Fatal("wrong passphrase changed the install")
	}
}

func TestTamperedBackupFails(t *testing.T) {
	dest, _, _ := createFixture(t)
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-10] ^= 0xff
	tampered := filepath.Join(t.TempDir(), "tampered"+Extension)
	if err := os.WriteFile(tampered, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(tampered, testPass); err == nil {
		t.Fatal("tampered backup verified")
	}
	// Truncation too.
	truncated := filepath.Join(t.TempDir(), "truncated"+Extension)
	if err := os.WriteFile(truncated, raw[:len(raw)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(truncated, testPass); err == nil {
		t.Fatal("truncated backup verified")
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	dest, _, _ := createFixture(t)
	base := t.TempDir()
	data := filepath.Join(base, "data")
	write(t, filepath.Join(data, "config.json"), "different")
	result, err := Restore(dest, RestoreOptions{
		Roots:      []Root{{Name: "data", Path: data}, {Name: "skills", Path: filepath.Join(base, "skills")}},
		Passphrase: testPass, DryRun: true, SnapshotDir: filepath.Join(base, "snaps"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Plan.Replace) != 1 || len(result.Plan.New) == 0 {
		t.Fatalf("plan = %+v", result.Plan)
	}
	if got := read(t, filepath.Join(data, "config.json")); got != "different" {
		t.Fatal("dry run wrote to the install")
	}
	entries, _ := os.ReadDir(base)
	for _, entry := range entries {
		if entry.Name() != "data" {
			t.Fatalf("dry run created %s", entry.Name())
		}
	}
}

func TestRestoreSnapshotsAndModes(t *testing.T) {
	dest, _, _ := createFixture(t)
	base := t.TempDir()
	data := filepath.Join(base, "data")
	skills := filepath.Join(base, "skills")
	write(t, filepath.Join(data, "config.json"), "old config")
	write(t, filepath.Join(data, "extra.txt"), "keep or remove me")
	roots := rootsFor(data, skills)

	// Fail mode refuses and changes nothing.
	if _, err := Restore(dest, RestoreOptions{Roots: roots, Passphrase: testPass, Mode: ModeFail}); err == nil {
		t.Fatal("fail mode restored over existing files")
	}
	if got := read(t, filepath.Join(data, "config.json")); got != "old config" {
		t.Fatal("fail mode changed files")
	}

	// Replace keeps extras and snapshots the old install first.
	result, err := Restore(dest, RestoreOptions{Roots: roots, Passphrase: testPass, Mode: ModeReplace, SnapshotDir: filepath.Join(base, "snaps")})
	if err != nil {
		t.Fatal(err)
	}
	if result.SnapshotPath == "" {
		t.Fatal("no pre-restore snapshot")
	}
	if _, err := Verify(result.SnapshotPath, testPass); err != nil {
		t.Fatalf("snapshot does not verify: %v", err)
	}
	if got := read(t, filepath.Join(data, "extra.txt")); got != "keep or remove me" {
		t.Fatal("replace mode removed an extra file")
	}

	// Mirror removes extras.
	write(t, filepath.Join(data, "extra2.txt"), "gone in mirror")
	result, err = Restore(dest, RestoreOptions{Roots: roots, Passphrase: testPass, Mode: ModeMirror, SnapshotDir: filepath.Join(base, "snaps")})
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedExtra == 0 {
		t.Fatal("mirror removed nothing")
	}
	if _, err := os.Stat(filepath.Join(data, "extra2.txt")); !os.IsNotExist(err) {
		t.Fatal("mirror kept an extra file")
	}
}

func TestRollbackOnCommitFailure(t *testing.T) {
	dest, _, _ := createFixture(t)
	base := t.TempDir()
	data := filepath.Join(base, "data")
	skills := filepath.Join(base, "skills")
	write(t, filepath.Join(data, "config.json"), "original config")
	write(t, filepath.Join(data, "scheduler.json"), "original schedule")
	commitHook = func(step int) error {
		if step == 3 {
			return errors.New("injected failure")
		}
		return nil
	}
	defer func() { commitHook = nil }()
	_, err := Restore(dest, RestoreOptions{Roots: rootsFor(data, skills), Passphrase: testPass, SnapshotDir: filepath.Join(base, "snaps")})
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("restore err = %v", err)
	}
	if got := read(t, filepath.Join(data, "config.json")); got != "original config" {
		t.Fatalf("config after rollback = %q", got)
	}
	if got := read(t, filepath.Join(data, "scheduler.json")); got != "original schedule" {
		t.Fatalf("scheduler after rollback = %q", got)
	}
	// No staging or rollback debris, no half-restored new files.
	entries, _ := os.ReadDir(data)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".backup-") {
			t.Fatalf("debris left: %s", entry.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(data, "bridge-state.json")); !os.IsNotExist(err) {
		t.Fatal("a new file survived rollback")
	}
}

// craftBackup builds an encrypted backup with arbitrary tar entries, so
// hostile archives can be tested through the real decryption path.
func craftBackup(t *testing.T, entries map[string]string, manifestFiles []FileEntry, extra func(tw *tar.Writer)) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	nonce := make([]byte, 12)
	header := Header{
		Format: Format, Version: Version, MigrationVersion: MigrationVersion,
		AppVersion: "test", CreatedAt: time.Now().UTC(),
		KDF: "pbkdf2-hmac-sha256", Iterations: minIterations,
		Salt:   base64.StdEncoding.EncodeToString(salt),
		Cipher: "aes-256-gcm-chunked", BaseNonce: base64.StdEncoding.EncodeToString(nonce),
	}
	headerRaw, _ := json.Marshal(header)
	aad := append(append([]byte{}, magic...), byte(len(headerRaw)>>24), byte(len(headerRaw)>>16), byte(len(headerRaw)>>8), byte(len(headerRaw)))
	aad = append(aad, headerRaw...)
	gcm, err := deriveGCM(testPass, salt, minIterations)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "crafted"+Extension)
	f, err := os.Create(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(aad); err != nil {
		t.Fatal(err)
	}
	enc := &chunkWriter{w: f, gcm: gcm, baseNonce: nonce, aad: aad}
	gz := gzip.NewWriter(enc)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if extra != nil {
		extra(tw)
	}
	manifest := Manifest{Format: Format, Version: Version, MigrationVersion: MigrationVersion, CreatedAt: time.Now().UTC(), Roots: []string{"data"}, Files: manifestFiles}
	raw, _ := json.Marshal(manifest)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(raw))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := enc.finish(); err != nil {
		t.Fatal(err)
	}
	return dest
}

func entryFor(root, rel, body string) FileEntry {
	sum := sha256.Sum256([]byte(body))
	return FileEntry{Root: root, Rel: rel, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Mode: 0o600}
}

func TestTraversalAndSymlinkRefused(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	roots := []Root{{Name: "data", Path: data}}

	traversal := craftBackup(t,
		map[string]string{"data/../escape.txt": "escaped"},
		[]FileEntry{entryFor("data", "../escape.txt", "escaped")}, nil)
	if _, err := Restore(traversal, RestoreOptions{Roots: roots, Passphrase: testPass}); err == nil {
		t.Fatal("traversal backup restored")
	}
	if _, err := os.Stat(filepath.Join(base, "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("traversal wrote outside the root")
	}

	absolute := craftBackup(t,
		map[string]string{"data//etc/passwd": "x"},
		[]FileEntry{entryFor("data", "/etc/passwd", "x")}, nil)
	if _, err := Verify(absolute, testPass); err == nil {
		t.Fatal("absolute-path backup verified")
	}

	symlink := craftBackup(t, map[string]string{}, nil, func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "data/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	})
	if _, err := Restore(symlink, RestoreOptions{Roots: roots, Passphrase: testPass}); err == nil {
		t.Fatal("symlink backup restored")
	}

	// A manifest that lies about a checksum is refused.
	lying := craftBackup(t,
		map[string]string{"data/config.json": "real"},
		[]FileEntry{entryFor("data", "config.json", "different")}, nil)
	if _, err := Verify(lying, testPass); err == nil {
		t.Fatal("checksum mismatch verified")
	}
}

func TestUnpackedSizeCapRefusesBomb(t *testing.T) {
	dest, data, skills := createFixture(t)
	_, err := Restore(dest, RestoreOptions{Roots: rootsFor(data, skills), Passphrase: testPass, MaxBytes: 16})
	if err == nil || !strings.Contains(err.Error(), "unpacks to more") {
		t.Fatalf("bomb err = %v", err)
	}
}

func TestListAndHeaderWithoutPassphrase(t *testing.T) {
	dest, _, _ := createFixture(t)
	dir := filepath.Dir(dest)
	listed, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Header == nil || listed[0].Header.MigrationVersion != MigrationVersion {
		t.Fatalf("listed = %+v", listed)
	}
}

func TestCreateRefusesShortPassphraseAndOverwrite(t *testing.T) {
	data, skills := fixtureInstall(t)
	dest := filepath.Join(t.TempDir(), "b"+Extension)
	if _, err := Create(dest, CreateOptions{Roots: rootsFor(data, skills), Passphrase: "short", Iterations: minIterations}); err == nil {
		t.Fatal("short passphrase accepted")
	}
	if _, err := Create(dest, CreateOptions{Roots: rootsFor(data, skills), Passphrase: testPass, Iterations: minIterations}); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(dest, CreateOptions{Roots: rootsFor(data, skills), Passphrase: testPass, Iterations: minIterations}); err == nil {
		t.Fatal("overwrite without force accepted")
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 600", info.Mode().Perm())
	}
}

// A symlinked directory inside a restore root must not carry restored
// files outside the root: the plan blocks the entry and the restore
// writes nothing through the link.
func TestRestoreRefusesSymlinkedParentEscape(t *testing.T) {
	dest, _, _ := createFixture(t)
	base := t.TempDir()
	data := filepath.Join(base, "data")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	// The fixture carries notes/memory.md under data; plant notes as a
	// link out of the root.
	if err := os.Symlink(outside, filepath.Join(data, "notes")); err != nil {
		t.Fatal(err)
	}
	roots := []Root{{Name: "data", Path: data}, {Name: "skills", Path: filepath.Join(base, "skills")}}
	plan, err := RestorePlan(dest, testPass, roots, ModeReplace)
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, entry := range plan.Blocked {
		if strings.Contains(entry, "data/notes/memory.md") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("plan blocked = %v, want data/notes/memory.md blocked", plan.Blocked)
	}
	if _, err := Restore(dest, RestoreOptions{Roots: roots, Passphrase: testPass, NoSnapshot: true}); err == nil {
		t.Fatal("restore through a symlinked parent succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "memory.md")); !os.IsNotExist(err) {
		t.Fatalf("restore wrote through the link: stat err = %v", err)
	}
}
