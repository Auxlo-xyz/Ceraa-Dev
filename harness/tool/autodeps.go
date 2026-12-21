package tool

// autodeps.go: the dependency provisioner for the install lane. pypi and npm
// servers do not ship as binaries; they ride a runtime the box must have
// (uvx for python, npx for node). Rather than asking the operator to
// pre-install those, the lane provisions them the way companions are
// provisioned: resolve on PATH, then next to ceraa, then ~/.local/bin, then
// the data dir's tools tree, and failing all of those, a pinned,
// digest-verified release download into the data dir. The winner's directory
// is prepended to the process PATH so the sandboxed child, which inherits
// that PATH, resolves the bare command the same way: one resolution, no
// path differences.
//
// The pins are exact versions with exact sha256 digests, checked before
// anything extracted executes. A stale pin fails loudly and names the bump;
// it never falls back to an unverified download.

import (
	"archive/tar"
	"ceraa/internal/envs"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"ceraa/internal/paths"
)

const (
	pinnedUvVersion   = "0.13.10"
	pinnedUvSHA256    = "bf65ac1a0af10f92c522d91ac096c7c0a39657647b155577e7836c2cbbb4526c"
	pinnedNodeVersion = "v22.23.5"
	pinnedNodeSHA256  = "c54118104acc524633b5abe106bbf44a53126ec8b4e5fa105cb92b5d7de8a1a1"
)

// provisionUv and provisionNode are seams: tests swap them to avoid the
// network.
var (
	provisionUv   = realProvisionUv
	provisionNode = realProvisionNode
)

// ensureRuntimeForCommand provisions the runtime a package source needs
// before anything resolves its command. uvx and npx are the package lanes'
// runtimes; any other command resolves on PATH as before.
func ensureRuntimeForCommand(cmd string) error {
	var err error
	switch cmd {
	case "uvx":
		_, err = ensureRuntime("uvx", provisionUv)
	case "npx":
		_, err = ensureRuntime("npx", provisionNode)
	}
	return err
}

// ensureRuntime finds name where runtimes live, provisioning it when every
// known location comes up empty. The returned directory is empty when name
// resolves on PATH as-is.
func ensureRuntime(name string, provision func() (string, error)) (string, error) {
	if _, err := exec.LookPath(name); err == nil {
		return "", nil
	}
	for _, dir := range runtimeDirs() {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode()&0o111 != 0 {
			prependPath(dir)
			return dir, nil
		}
	}
	pdir, err := provision()
	if err != nil {
		return "", err
	}
	prependPath(pdir)
	return pdir, nil
}

// runtimeDirs lists where a provisioned or hand-installed runtime may sit,
// in the companions' order: next to ceraa (where install.sh lands its
// companions), the standalone installers' target, and the data dir's tools
// tree, which survives restarts.
func runtimeDirs() []string {
	dirs := []string{}
	if self, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(self))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	dirs = append(dirs, filepath.Join(paths.DataDir(), "tools"))
	return dirs
}

// prependPath puts dir at the head of the process PATH, once. The sandboxed
// child's env whitelist passes the process PATH through, so this is what
// makes the bare uvx or npx resolve inside the sandbox too.
func prependPath(dir string) {
	old := envs.Raw("PATH")
	for _, part := range filepath.SplitList(old) {
		if part == dir {
			return
		}
	}
	_ = envs.SetRaw("PATH", dir+":"+old)
}

// realProvisionUv installs uv into the data dir's tools tree. The release
// tarball carries both uv and uvx.
func realProvisionUv() (string, error) {
	top := "uv-x86_64-unknown-linux-gnu"
	base := filepath.Join(paths.DataDir(), "tools", "uv-"+pinnedUvVersion)
	url := "https://github.com/astral-sh/uv/releases/download/" + pinnedUvVersion + "/" + top + ".tar.gz"
	return provisionRuntime(base, top, "", url, pinnedUvSHA256, "uv "+pinnedUvVersion)
}

// realProvisionNode installs node into the data dir's tools tree. The
// distribution tarball carries node, npm and npx; npm and npx are symlinks
// into lib/node_modules, which the extraction preserves.
func realProvisionNode() (string, error) {
	top := "node-" + pinnedNodeVersion + "-linux-x64"
	base := filepath.Join(paths.DataDir(), "tools", "node-"+pinnedNodeVersion)
	url := "https://nodejs.org/dist/" + pinnedNodeVersion + "/" + top + ".tar.gz"
	return provisionRuntime(base, top, "bin", url, pinnedNodeSHA256, "node "+pinnedNodeVersion)
}

// provisionRuntime fetches url, verifies it against the pinned sha256, and
// extracts it into baseDir. The work is atomic: everything lands in a
// sibling .part directory that is renamed into place only after the digest
// checked out, so a failed provision never leaves a half runtime behind.
// The already-provisioned case is a plain stat and returns at once.
func provisionRuntime(baseDir, topDir, runtimeSub, url, wantSHA, label string) (string, error) {
	runtimeDir := filepath.Join(baseDir, topDir)
	if runtimeSub != "" {
		runtimeDir = filepath.Join(runtimeDir, runtimeSub)
	}
	if st, err := os.Stat(runtimeDir); err == nil && st.IsDir() {
		return runtimeDir, nil
	}
	if err := checkDiskSpace(filepath.Dir(baseDir), 400<<20); err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	part := baseDir + ".part"
	_ = os.RemoveAll(part)
	if err := os.MkdirAll(part, 0o755); err != nil {
		return "", err
	}
	defer os.RemoveAll(part)
	tarpath := filepath.Join(part, "archive.tar.gz")
	if err := autoFetch(url, tarpath, 256<<20); err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	got, err := fileSHA256(tarpath)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if !equalDigest(wantSHA, got) {
		return "", fmt.Errorf("%s: the download does not match its pinned sha256 (%s, got %s); refusing to provision it", label, shortDigest(wantSHA), shortDigest(got))
	}
	if err := extractTarGz(tarpath, part); err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if err := os.Rename(filepath.Join(part, topDir), filepath.Join(baseDir, topDir)); err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	return runtimeDir, nil
}

// autoFetch is the download seam the provisioner drives; downloadToFile by
// default.
var autoFetch = downloadToFile

// checkDiskSpace refuses a download onto a disk that could not hold it and
// its extracted tree with headroom. A disk that cannot be queried does not
// block the install.
func checkDiskSpace(dir string, need uint64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return nil
	}
	free := st.Bavail * uint64(st.Bsize)
	if free < need {
		return fmt.Errorf("only %d MiB free under %s; provisioning needs %d MiB of headroom there, so free space on that volume first", free>>20, dir, need>>20)
	}
	return nil
}

const (
	maxArchiveEntries = 100000
	maxArchiveBytes   = 512 << 20
)

// confinedArchiveTarget resolves an archive entry name under dir and
// refuses absolute or traversing names. Parent components are checked
// separately before any write, so a symlink planted by an earlier entry
// cannot redirect a later one outside dir.
func confinedArchiveTarget(dir, name string) (string, error) {
	clean := filepath.Clean(name)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q escapes the extraction directory", name)
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, clean)
	if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q escapes the extraction directory", name)
	}
	return target, nil
}

// ensureArchiveParent creates target's parent chain, refusing any existing
// symlink component. MkdirAll alone would happily follow a planted link.
func ensureArchiveParent(dir, target string) error {
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	parent := filepath.Dir(target)
	rel, err := filepath.Rel(root, parent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("archive entry escapes the extraction directory")
	}
	cur := root
	if err := os.MkdirAll(cur, 0o755); err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if st, err := os.Lstat(cur); err == nil {
			if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
				return fmt.Errorf("archive entry parent %q is not a plain directory", part)
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.Mkdir(cur, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// confinedLinkTarget resolves a symlink or hardlink destination and
// refuses anything landing outside dir. Internal links (node's npm/npx)
// keep working; escaping links are refused outright.
func confinedLinkTarget(dir, target, linkname string) (string, error) {
	if linkname == "" {
		return "", fmt.Errorf("archive link has no target")
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	dest := linkname
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(filepath.Dir(target), dest)
	}
	dest = filepath.Clean(dest)
	if dest != root && !strings.HasPrefix(dest, root+string(filepath.Separator)) {
		return "", fmt.Errorf("archive link %q escapes the extraction directory", linkname)
	}
	return dest, nil
}

// extractTarGz unpacks a .tar.gz preserving regular files and internal
// symlinks (node's npm and npx are symlinks into lib/node_modules).
// Entries are confined to dir; escaping names and links are refused.
func extractTarGz(path, dir string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	return extractTarStream(gz, dir)
}

// extractTarStream unpacks one tar stream. Confinement is checked per
// entry: names, parent symlink components, and link destinations must
// all resolve inside dir. Total unpacked bytes and entry count are
// capped, special files are refused, and setuid/setgid bits are stripped.
func extractTarStream(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	var total int64
	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		entries++
		if entries > maxArchiveEntries {
			return fmt.Errorf("archive carries more than %d entries", maxArchiveEntries)
		}
		target, err := confinedArchiveTarget(dir, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureArchiveParent(dir, target); err != nil {
				return err
			}
			if st, err := os.Lstat(target); err == nil {
				if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
					return fmt.Errorf("archive entry %q collides with a non-directory", hdr.Name)
				}
			} else if err := os.Mkdir(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || total+hdr.Size > maxArchiveBytes {
				return fmt.Errorf("archive unpacks to more than the %d MiB cap", maxArchiveBytes>>20)
			}
			if err := ensureArchiveParent(dir, target); err != nil {
				return err
			}
			if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("archive entry %q would write through a symlink", hdr.Name)
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o755)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, maxArchiveBytes-total+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			total += n
			if total > maxArchiveBytes {
				return fmt.Errorf("archive unpacks to more than the %d MiB cap", maxArchiveBytes>>20)
			}
		case tar.TypeSymlink:
			dest, err := confinedLinkTarget(dir, target, hdr.Linkname)
			if err != nil {
				return err
			}
			_ = dest
			if err := ensureArchiveParent(dir, target); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			// Hardlink names are archive-root relative.
			src, err := confinedArchiveTarget(dir, hdr.Linkname)
			if err != nil {
				return err
			}
			if err := ensureArchiveParent(dir, target); err != nil {
				return err
			}
			if st, err := os.Lstat(src); err != nil || !st.Mode().IsRegular() {
				return fmt.Errorf("archive hardlink %q does not name an extracted regular file", hdr.Linkname)
			}
			_ = os.Remove(target)
			if err := os.Link(src, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q has unsupported type %q", hdr.Name, hdr.Typeflag)
		}
	}
}
