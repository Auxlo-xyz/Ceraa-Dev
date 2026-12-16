package provision

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// pinnedAsset is one published release artefact, identified by more than its
// name. The version, size and digest move together: bumping a version pin
// without the other two would either fail every download or, worse, verify
// nothing. Companions already hold this standard; cloudflared and ripgrep
// now match it.
type pinnedAsset struct {
	name   string
	size   int64
	sha256 string
}

// httpsRedirectClient follows redirects the way the default client does, with
// two differences: a hop that downgrades to plain http is refused, and the
// chain is capped explicitly. GitHub release downloads legitimately redirect
// to signed storage, so redirects cannot simply be refused; what must never
// happen is a silent step down to an unauthenticated scheme partway through
// fetching a binary that will be executed.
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
			return nil
		},
	}
}

// downloadPinned fetches url into an unpredictable temporary file in dir,
// streaming through a hash, and returns its path only when the bytes are
// exactly the pinned size and digest. Anything else, oversized, truncated,
// or merely different, is an error and leaves nothing behind.
//
// The temporary name comes from CreateTemp rather than a fixed suffix: a
// predictable partial path can be pre-planted as a symlink and followed.
// The file is mode 0600 while it holds unverified bytes; callers chmod only
// at install time, after verification.
func downloadPinned(ctx context.Context, url string, asset pinnedAsset, maxBytes int64, dir string) (string, error) {
	if asset.size <= 0 || asset.sha256 == "" {
		return "", fmt.Errorf("no pinned size and digest for %s", asset.name)
	}
	if asset.size > maxBytes {
		return "", fmt.Errorf("%s is pinned at %d bytes, over the %d byte cap", asset.name, asset.size, maxBytes)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := httpsRedirectClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetching %s: HTTP %d", asset.name, resp.StatusCode)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	out, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	partial := out.Name()
	cleanup := func(err error) (string, error) {
		out.Close()
		_ = os.Remove(partial)
		return "", err
	}
	hash := sha256.New()
	// One byte past the pinned size, so an oversized body is detected as
	// oversized rather than silently truncated to something plausible.
	written, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(resp.Body, asset.size+1))
	if err != nil {
		return cleanup(err)
	}
	if written != asset.size {
		return cleanup(fmt.Errorf("%s is %d bytes, want exactly %d", asset.name, written, asset.size))
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != asset.sha256 {
		return cleanup(fmt.Errorf("digest mismatch for %s: got %s, want %s", asset.name, got, asset.sha256))
	}
	if err := out.Sync(); err != nil {
		return cleanup(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(partial)
		return "", err
	}
	return partial, nil
}

// installVerified moves a verified temporary file to its destination:
// executable only now, synced, and renamed so a half-installed file is
// never the one on the path.
func installVerified(partial, dest string) error {
	if err := os.Chmod(partial, 0o755); err != nil {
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
		return installVerified(partial, dest)
	}
	return fmt.Errorf("no %s binary inside the archive", entryBase)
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
