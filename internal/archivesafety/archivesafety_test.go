package archivesafety

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidRel(t *testing.T) {
	for _, rel := range []string{"a", "a/b.txt", "a/b/c", ".hidden/file"} {
		if !ValidRel(rel) {
			t.Errorf("ValidRel(%q) = false, want true", rel)
		}
	}
	for _, rel := range []string{"", ".", "..", "../a", "a/../b", "a/./b", "./a", "a//b", "a/", "/a", `a\b`, "a\x00b"} {
		if ValidRel(rel) {
			t.Errorf("ValidRel(%q) = true, want false", rel)
		}
	}
}

func TestWithinEvaluatesSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{root, outside, filepath.Join(root, "real")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "inside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		target string
		want   bool
	}{
		{root, true},
		{filepath.Join(root, "real", "new.txt"), true},
		{filepath.Join(root, "inside", "new.txt"), true},
		{filepath.Join(root, "escape", "new.txt"), false},
		{filepath.Join(root, "dangling", "new.txt"), false},
		{outside, false},
		{filepath.Join(base, "root-other"), false},
	}
	for _, tc := range cases {
		if got := Within(root, tc.target); got != tc.want {
			t.Errorf("Within(root, %q) = %v, want %v", tc.target, got, tc.want)
		}
	}
}

func TestResolveTarget(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(root, "real"), outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "inside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	got, err := ResolveTarget(root, "deep/nested/new.txt")
	if err != nil || got != filepath.Join(rootReal, "deep", "nested", "new.txt") {
		t.Errorf("nested target = %q, %v", got, err)
	}
	got, err = ResolveTarget(root, "inside/new.txt")
	if err != nil || got != filepath.Join(rootReal, "real", "new.txt") {
		t.Errorf("inside-symlink target = %q, %v, want the resolved real path", got, err)
	}
	for _, rel := range []string{"escape/new.txt", "link.txt", "../outside/new.txt", "/abs", `a\b`} {
		if _, err := ResolveTarget(root, rel); err == nil {
			t.Errorf("ResolveTarget(root, %q) succeeded, want refusal", rel)
		}
	}
	// A root that does not exist yet still resolves lexically inside
	// itself, so a restore onto a fresh install can plan.
	fresh := filepath.Join(base, "fresh")
	got, err = ResolveTarget(fresh, "a.txt")
	if err != nil || filepath.Dir(got) != fresh {
		t.Errorf("fresh-root target = %q, %v", got, err)
	}
}
