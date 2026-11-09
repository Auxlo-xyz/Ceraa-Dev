package compaction

import (
	"os"
	"testing"

	"ceraa/internal/sessiondb"
)

func TestMain(m *testing.M) {
	sessiondb.DisableDocs()
	os.Exit(m.Run())
}
