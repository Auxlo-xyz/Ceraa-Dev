package primitives

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A non-owner scope's shell carries an isolated ocellus home; the owner
// scope keeps the default profile; different groups get different homes.
func TestOcellusProfileIsolatedByScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	if env := ocellusScopeEnv("owner"); env != nil {
		t.Fatalf("owner scope stamped: %v", env)
	}
	if env := ocellusScopeEnv(""); env != nil {
		t.Fatalf("empty scope stamped: %v", env)
	}
	a := ocellusScopeEnv("telegram-group:-1001")
	b := ocellusScopeEnv("telegram-group:-1002")
	if len(a) != 3 || len(b) != 3 {
		t.Fatalf("scope env: %v %v", a, b)
	}
	if a[0] == b[0] {
		t.Fatalf("groups share an ocellus home: %v", a)
	}
	if !strings.HasPrefix(a[0], "OCELLUS_HOME="+filepath.Join(home, "ocellus")+string(os.PathSeparator)) {
		t.Fatalf("ocellus home outside data dir: %q", a[0])
	}
	// End to end through a scoped shell.
	res, err := RunShellStateScoped(context.Background(),
		`printf %s "$OCELLUS_HOME"`, home, 5*time.Second, nil, "group-sess-ocellus", "telegram-group:-1001")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Content, filepath.Join(home, "ocellus")) {
		t.Fatalf("scoped shell ocellus home: %q", res.Content)
	}
	// A persisted override never replays.
	st := &shellState{delta: []string{
		`declare -x OCELLUS_HOME="/home/owner/.config/ocellus"`,
		`declare -x KEEP_ME="yes"`,
	}}
	scrubShellState(st)
	if len(st.delta) != 1 || !strings.Contains(st.delta[0], "KEEP_ME") {
		t.Fatalf("scrubbed delta: %v", st.delta)
	}
}
