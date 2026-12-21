package sessionbundle

import (
	"testing"

	"ceraa/internal/sessiondb"
	"ceraa/internal/testsupport"
)

func TestMain(m *testing.M) {
	// Bundle export and import read and write the goal through the goal
	// store, whose faze-backed documents stay file-backed under tests
	// unless a test deliberately enables them against a temp database:
	// no test here may touch the shared database the live daemon holds.
	sessiondb.DisableDocs()
	testsupport.Main(m)
}
