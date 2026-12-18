package permission

import (
	"testing"

	"ceraa/internal/testsupport"
)

// TestMain keeps this package's audit records and logs out of the live
// install: the audit sink resolves through the data directory, which a
// test binary would otherwise share with the running bot.
func TestMain(m *testing.M) { testsupport.Main(m) }
