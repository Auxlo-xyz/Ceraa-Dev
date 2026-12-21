package todo

import (
	"testing"

	"ceraa/internal/sessiondb"
	"ceraa/internal/testsupport"
)

func TestMain(m *testing.M) {
	// The todo plan rides the goal store, whose faze-backed documents stay
	// file-backed under tests: no test here may touch the shared database
	// the live daemon holds.
	sessiondb.DisableDocs()
	testsupport.Main(m)
}
