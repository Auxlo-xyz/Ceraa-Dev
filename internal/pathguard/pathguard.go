// Package pathguard confines agent file access to allowed roots and keeps
// credential stores out of reach of file tools. It is not a sandbox: bash
// runs as the same uid, so this bounds the tool layer and forces anything
// outside through an owner-approved shell command.
package pathguard

import (
	"ceraa/internal/archivesafety"
	"ceraa/internal/envs"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ceraa/internal/paths"
)

// AllowedRoots returns the trees file tools may touch: the session workdir,
// the configured workspace and files dirs, operator-added roots, and the
// system temp dir for scratch.
func AllowedRoots(workDir string) []string {
	var roots []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			roots = append(roots, archivesafety.ResolveExisting(abs))
		}
	}
	add(workDir)
	add(envs.Raw("CERAA_WORKSPACE_ROOT"))
	add(envs.Raw("CERAA_FILES_DIR"))
	for _, p := range filepath.SplitList(envs.Raw("CERAA_ALLOWED_ROOTS")) {
		add(p)
	}
	add(os.TempDir())
	if cwd, err := os.Getwd(); err == nil {
		add(cwd)
	}
	return roots
}

// Sensitive reports whether a resolved absolute path is credential material
// file tools must never read or write, root or not.
func Sensitive(abs string) bool {
	p := archivesafety.ResolveExisting(filepath.Clean(abs))
	home, _ := os.UserHomeDir()
	denyDirs := []string{paths.DataDir(), paths.SessionDir(), "/proc"}
	if home != "" {
		for _, d := range []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".config/gcloud", ".azure"} {
			denyDirs = append(denyDirs, filepath.Join(home, d))
		}
	}
	for _, d := range denyDirs {
		if d != "" && archivesafety.Within(archivesafety.ResolveExisting(d), p) {
			return true
		}
	}
	base := filepath.Base(p)
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env."):
		return true
	case base == ".netrc" || base == ".git-credentials" || base == "credentials" && strings.Contains(p, ".aws"):
		return true
	case strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") || strings.HasPrefix(base, "id_ecdsa"):
		return true
	case base == "secret.key" || base == "secrets.json":
		return true
	}
	return false
}

// Resolve turns a model-supplied path into a confined absolute path or an
// error naming the refusal. Relative paths resolve against workDir.
func Resolve(path, workDir string) (string, error) {
	if strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("that path does not work here. Name a file inside the allowed roots.")
	}
	if path == "" {
		path = "."
	}
	abs := path
	if !filepath.IsAbs(abs) {
		base := workDir
		if base == "" {
			base, _ = os.Getwd()
		}
		if absBase, err := filepath.Abs(base); err == nil {
			base = absBase
		}
		abs = filepath.Join(base, path)
	}
	abs = archivesafety.ResolveExisting(filepath.Clean(abs))
	if Sensitive(abs) {
		return "", fmt.Errorf("path %s is credential material and is not accessible to file tools", abs)
	}
	if envs.Raw("CERAA_ALLOW_OUTSIDE_ROOTS") == "1" {
		return abs, nil
	}
	for _, root := range AllowedRoots(workDir) {
		if archivesafety.Within(root, abs) {
			return abs, nil
		}
	}
	return "", fmt.Errorf("path %s is outside the allowed roots; use an owner-approved shell command or set CERAA_ALLOWED_ROOTS", abs)
}

// WithinRoots reports whether dir may serve as a shell working directory.
func WithinRoots(dir, workDir string) bool {
	if dir == "" {
		return true
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	abs = archivesafety.ResolveExisting(abs)
	if Sensitive(abs) {
		return false
	}
	if envs.Raw("CERAA_ALLOW_OUTSIDE_ROOTS") == "1" {
		return true
	}
	for _, root := range AllowedRoots(workDir) {
		if archivesafety.Within(root, abs) {
			return true
		}
	}
	return false
}
