package todo

import (
	"os"
	"testing"

	"ceraa/internal/sessiondb"
)

func TestMain(m *testing.M) {
	// The todo plan rides the goal store, whose faze-backed documents stay
	// file-backed under tests: no test here may touch the shared database
	// the live daemon holds.
	sessiondb.DisableDocs()
	os.Exit(m.Run())
}
