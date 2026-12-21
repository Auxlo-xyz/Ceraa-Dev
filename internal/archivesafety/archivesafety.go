// Package archivesafety is the one definition of archive path safety,
// shared by whole-install backup restore and session bundle import:
// which relative paths an archive may carry, and where a carried path
// may land on this install. Both restores resolve against local roots
// an archive never names, and containment is judged after evaluating
// symlinks on the root and on every existing component of the target,
// so a symlinked directory inside a root cannot carry a restore
// outside it. The lexical spelling of a path is never trusted.
package archivesafety

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ValidRel reports whether rel is a relative path an archive may
// carry: slash form, already clean, no absolute path, no backslash or
// NUL, and no empty, dot, or parent segments. Anything looser is
// refused rather than cleaned into shape, because a path that needed
// cleaning was not written by a Ceraa archive writer.
func ValidRel(rel string) bool {
	if rel == "" || rel == "." || strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return false
	}
	if path.IsAbs(rel) || path.Clean(rel) != rel {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// ResolveExisting evaluates symlinks on the deepest existing ancestor
// of abs and reattaches the remainder, so a symlink inside a root
// pointing out is judged by where it lands, and a not-yet-created
// file under a symlinked directory is judged the same way.
func ResolveExisting(abs string) string {
	resolved, _ := resolveExisting(abs)
	return resolved
}

// resolveExisting is ResolveExisting plus whether the resolution is
// trustworthy: a dangling symlink on the existing chain evaluates to
// nothing, and a path spelled through it would land wherever the
// link points once its target is created, so strict callers refuse
// it instead of judging the spelling.
func resolveExisting(abs string) (string, bool) {
	rest := ""
	cur := abs
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest), true
		}
		if info, err := os.Lstat(cur); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return abs, false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, true
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func absolute(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// Within reports whether target is root itself or inside root, with
// symlinks evaluated on both. A dangling symlink on either chain is
// not within: where it lands cannot be proven.
func Within(root, target string) bool {
	rootReal, ok := resolveExisting(absolute(root))
	if !ok {
		return false
	}
	targetReal, ok := resolveExisting(absolute(target))
	if !ok {
		return false
	}
	rel, err := filepath.Rel(rootReal, targetReal)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ResolveTarget resolves an archive-carried relative path against a
// local root and returns the absolute path a restore may write. The
// target must land strictly inside the root after symlink evaluation
// of the root and of every existing parent component, and the final
// component must not itself be a symlink: a restore replaces files,
// it never writes through a link to wherever the link points.
func ResolveTarget(root, rel string) (string, error) {
	if !ValidRel(rel) {
		return "", fmt.Errorf("%q escapes its root", rel)
	}
	rootReal, ok := resolveExisting(absolute(root))
	if !ok {
		return "", fmt.Errorf("%q escapes its root", rel)
	}
	target := filepath.Join(rootReal, filepath.FromSlash(rel))
	parent, ok := resolveExisting(filepath.Dir(target))
	if !ok {
		return "", fmt.Errorf("%q escapes its root", rel)
	}
	target = filepath.Join(parent, filepath.Base(target))
	relative, err := filepath.Rel(rootReal, target)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q escapes its root", rel)
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%q escapes its root", rel)
	}
	return target, nil
}
