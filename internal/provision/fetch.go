package provision

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// pinnedAsset is one published release artefact, identified by more than its
// name. The version, size and digest move together: bumping a version pin
// without the other two would either fail every download or, worse, verify
// nothing. Companions already hold this standard; opentunnel and ripgrep
// now match it.
type pinnedAsset struct {
	name   string
	size   int64
	sha256 string
}

// assetHostAllowed reports whether a provisioning download may come
// from this URL. Release assets and their SHA256SUMS live on GitHub and
// redirect to GitHub's signed storage; a hop or an initial URL naming
// any other https host is refused, because the checksum that verifies
// the binary is same-source: whoever chooses the host chooses both the
// bytes and the digest that blesses them, and the allowlist is what
// keeps that choice with the release publisher. Loopback http is the
// explicit test/local-mirror seam and nothing else.
func assetHostAllowed(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Scheme == "http" {
		ip := net.ParseIP(host)
		return host == "localhost" || (ip != nil && ip.IsLoopback())
	}
	if parsed.Scheme != "https" {
		return false
	}
	return host == "github.com" || strings.HasSuffix(host, ".githubusercontent.com")
}

// httpsRedirectClient follows redirects the way the default client does, with
// three differences: a hop that downgrades to plain http is refused, a hop
// off the asset host allowlist is refused, and the chain is capped
// explicitly. GitHub release downloads legitimately redirect to signed
// storage, so redirects cannot simply be refused; what must never happen
// is a silent step to an unauthenticated scheme or an arbitrary host
// partway through fetching a binary that will be executed.
//
// The transport is the default one, cloned, so proxy environment behaviour
// is exactly what a plain http.Get would have done.
func httpsRedirectClient() *http.Client {
	transport := http.DefaultTransport
	if base, ok := transport.(*http.Transport); ok {
		transport = base.Clone()
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("refusing redirect to non-https URL %s", req.URL.Redacted())
			}
			if !assetHostAllowed(req.URL.String()) {
				return fmt.Errorf("refusing redirect to non-GitHub asset host %s", req.URL.Hostname())
			}
			return nil
		},
	}
}

// downloadPinned fetches url into an unpredictable temporary file in dir,
// streaming through a hash, and returns its path only when the bytes are
// exactly the pinned size and digest. Anything else, oversized, truncated,
// or merely different, is an error and leaves nothing behind.
func downloadPinned(ctx context.Context, url string, asset pinnedAsset, maxBytes int64, dir string) (string, error) {
	if asset.size <= 0 || asset.sha256 == "" {
		return "", fmt.Errorf("no pinned size and digest for %s", asset.name)
	}
	if asset.size > maxBytes {
		return "", fmt.Errorf("%s is pinned at %d bytes, over the %d byte cap", asset.name, asset.size, maxBytes)
	}
	partial, written, digest, err := downloadToTemp(ctx, url, asset.name, dir, asset.size)
	if err != nil {
		return "", err
	}
	if written != asset.size {
		_ = os.Remove(partial)
		return "", fmt.Errorf("%s is %d bytes, want exactly %d", asset.name, written, asset.size)
	}
	if digest != asset.sha256 {
		_ = os.Remove(partial)
		return "", fmt.Errorf("digest mismatch for %s: got %s, want %s", asset.name, digest, asset.sha256)
	}
	return partial, nil
}

// downloadToTemp is the shared transport and file discipline every
// provisioning download goes through, pinned or not: the HTTPS-only
// redirect client, an unpredictable temporary file in dir, streaming
// through a hash, and a size cap that errors instead of truncating. It
// returns the temporary path with the byte count and digest of what
// landed, and the caller decides what verification those have to pass;
// on any failure here, nothing is left behind.
//
// The temporary name comes from CreateTemp rather than a fixed suffix: a
// predictable partial path can be pre-planted as a symlink and followed.
// The file is mode 0600 while it holds unverified bytes; callers chmod
// only at install time, after verification. The bytes are synced before
// the path is handed back, so a rename cannot install a file whose
// contents a crash would roll back.
func downloadToTemp(ctx context.Context, url, name, dir string, maxBytes int64) (string, int64, string, error) {
	if !assetHostAllowed(url) {
		return "", 0, "", fmt.Errorf("refusing provisioning download from non-GitHub asset host in %s", url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, "", err
	}
	resp, err := httpsRedirectClient().Do(req)
	if err != nil {
		return "", 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, "", fmt.Errorf("fetching %s: HTTP %d", name, resp.StatusCode)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, "", err
	}
	out, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", 0, "", err
	}
	partial := out.Name()
	cleanup := func(err error) (string, int64, string, error) {
		out.Close()
		_ = os.Remove(partial)
		return "", 0, "", err
	}
	hash := sha256.New()
	// One byte past the cap, so an oversized body is detected as
	// oversized rather than silently truncated to something plausible.
	written, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return cleanup(err)
	}
	if written > maxBytes {
		return cleanup(fmt.Errorf("%s exceeds the %d byte cap", name, maxBytes))
	}
	if err := out.Sync(); err != nil {
		return cleanup(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(partial)
		return "", 0, "", err
	}
	return partial, written, hex.EncodeToString(hash.Sum(nil)), nil
}

// installVerified moves a verified temporary file to its destination:
// executable only now, synced, and renamed so a half-installed file is
// never the one on the path.
func installVerified(partial, dest string) error {
	return installVerifiedMode(partial, dest, 0o755)
}

// installVerifiedMode is installVerified for a file whose final mode is
// not executable, a shared library at 0644 say. The mode is set with an
// explicit chmod after verification, never left to the creation mode:
// the process umask would otherwise decide it, and a library healed
// under a restrictive umask can land unreadable where it needs to be
// read. Setting it only now also means unverified bytes never sit on
// disk at their final, usable mode.
func installVerifiedMode(partial, dest string, mode os.FileMode) error {
	if err := os.Chmod(partial, mode); err != nil {
		_ = os.Remove(partial)
		return err
	}
	file, err := os.OpenFile(partial, os.O_WRONLY, 0)
	if err != nil {
		_ = os.Remove(partial)
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		_ = os.Remove(partial)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(partial)
		return err
	}
	if err := os.Rename(partial, dest); err != nil {
		_ = os.Remove(partial)
		return err
	}
	return nil
}

// extractOneBinary copies the one named binary out of a verified tar.gz
// archive and installs it at dest.
//
// The archive's own entry names are never used as paths: everything is
// written to a temporary file beside the destination the caller chose, so
// an entry named ../../bin/sh has nowhere to go. The extracted size is
// capped and exceeding the cap is an error, not a truncation.
func extractOneBinary(archivePath, entryBase, dest string, maxBytes int64) error {
	return extractOneFileMode(archivePath, entryBase, dest, maxBytes, 0o755)
}

// extractOneFileMode is extractOneBinary for a file whose final mode is
// not executable, a shared library at 0644 say.
func extractOneFileMode(archivePath, entryBase, dest string, maxBytes int64, mode os.FileMode) error {
	archive, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg || filepath.Base(header.Name) != entryBase {
			continue
		}
		dir := filepath.Dir(dest)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		out, err := os.CreateTemp(dir, ".extract-*")
		if err != nil {
			return err
		}
		partial := out.Name()
		written, err := io.Copy(out, io.LimitReader(reader, maxBytes+1))
		if err == nil && written > maxBytes {
			err = fmt.Errorf("%s inside the archive exceeds the %d byte cap", entryBase, maxBytes)
		}
		if err == nil {
			err = out.Sync()
		}
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(partial)
			return err
		}
		return installVerifiedMode(partial, dest, mode)
	}
	return fmt.Errorf("no %s file inside the archive", entryBase)
}

// fileMatchesPinned reports whether the file at path is exactly the pinned
// artefact, streamed so a 40 MB binary is hashed rather than loaded.
func fileMatchesPinned(path string, asset pinnedAsset) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != asset.size {
		return false
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == asset.sha256
}
