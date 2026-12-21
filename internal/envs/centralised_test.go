package envs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Environment reads are centralised behind this package. The exception
// list is pinned here: this package itself, and test support, which
// sets up the process environment tests run in. A new direct os.Getenv
// anywhere else fails this test instead of quietly re-scattering
// precedence decisions across the tree (104 direct reads in 55 files
// was the audit finding).
func TestEnvReadsAreCentralised(t *testing.T) {
	exceptions := map[string]bool{
		"internal/envs/envs.go":               true,
		"internal/testsupport/testsupport.go": true,
	}
	needles := []string{"os.Getenv(", "os.LookupEnv(", "os.Setenv(", "os.Environ(", "os.ExpandEnv("}
	root := filepath.Join("..", "..")
	for _, dir := range []string{"cmd", "harness", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") ||
				strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if exceptions[filepath.ToSlash(rel)] {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				for _, needle := range needles {
					if strings.Contains(line, needle) {
						t.Errorf("%s reads the environment directly (%s); go through internal/envs", rel, needle)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
