package testsupport

import (
	"os"
	"testing"
)

// The scrub takes the live install's configuration out of the test
// binary, but CERAA_FAZE_SO is how the tester tells it where the faze
// library is: removing it fails every faze-backed test at dlopen.
func TestScrubCeraaEnvKeepsTheLibraryPath(t *testing.T) {
	t.Setenv("CERAA_FAZE_SO", "/fixtures/libfaze_cdylib.so")
	t.Setenv("CERAA_HOME", "/live/install")
	t.Setenv("CERAA_FAZE_DIR", "/live/install/faze")
	ScrubCeraaEnv()
	if got := os.Getenv("CERAA_FAZE_SO"); got != "/fixtures/libfaze_cdylib.so" {
		t.Errorf("CERAA_FAZE_SO = %q, want it kept", got)
	}
	if got := os.Getenv("CERAA_HOME"); got != "" {
		t.Errorf("CERAA_HOME = %q, want it scrubbed", got)
	}
	if got := os.Getenv("CERAA_FAZE_DIR"); got != "" {
		t.Errorf("CERAA_FAZE_DIR = %q, want it scrubbed", got)
	}
}
