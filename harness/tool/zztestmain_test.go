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
