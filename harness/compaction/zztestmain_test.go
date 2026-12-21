package compaction

import (
	"testing"

	"ceraa/internal/sessiondb"
	"ceraa/internal/testsupport"
)

func TestMain(m *testing.M) {
	sessiondb.DisableDocs()
	testsupport.Main(m)
}
