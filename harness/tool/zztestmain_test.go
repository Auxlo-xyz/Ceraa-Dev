package tool

import (
	"fmt"
	"os"
	"testing"

	"ceraa/harness/tool/mcp"
	"ceraa/internal/sessiondb"
)

func TestMain(m *testing.M) {
	if os.Getenv("CERAA_ANOMIS_HELPER") == "1" {
		runAnomisHelper()
		os.Exit(0)
	}
	// The plugin face stays out of the registry during tests unless a test
	// provides its own companion: no test spawns a real anomis child.
	anomisSpawn = func() (*mcp.Client, error) {
		return nil, fmt.Errorf("no anomis companion in tests")
	}
	sessiondb.DisableDocs()
	os.Exit(m.Run())
}

// pluginStoreTest points one test at an isolated data dir with the document
// store enabled, since TestMain keeps it off by default. Cleanup restores
// both, so tests relying on the historical on-disk behavior stay isolated.
func pluginStoreTest(t *testing.T, dir string) {
	t.Setenv("CERAA_HOME", dir)
	t.Cleanup(func() {
		_ = sessiondb.Close()
		sessiondb.DisableDocs()
	})
	sessiondb.EnableDocs()
}
