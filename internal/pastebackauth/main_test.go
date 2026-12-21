package pastebackauth

import (
	"testing"

	"ceraa/internal/testsupport"
)

// Shared test-support main: scrubs inherited CERAA_* variables and points
// this binary at a temporary data directory and log, so no test here can
// reach the live install through the environment.
func TestMain(m *testing.M) { testsupport.Main(m) }
