package tool

import (
	"os"
	"testing"

	"ceraa/internal/sessiondb"
	"ceraa/internal/testsupport"
)

func TestMain(m *testing.M) {
	if os.Getenv("ANOMIS_HELPER") == "1" {
		runAnomisHelper()
		os.Exit(0)
	}
	sessiondb.DisableDocs()
	testsupport.Main(m)
}

// mcpStoreTest points one test at an isolated data dir with the document
// store enabled, since TestMain keeps it off by default. Cleanup restores
// both, so tests relying on the historical on-disk behavior stay isolated.
func mcpStoreTest(t *testing.T, dir string) {
	t.Setenv("CERAA_HOME", dir)
	t.Cleanup(func() {
		_ = sessiondb.Close()
		sessiondb.DisableDocs()
	})
	sessiondb.EnableDocs()
}
