package tool

import "testing"

// TestTheFullSetIsTheDefault pins the decision: the full catalogue is the
// edge, and the switch is for the sessions that want less of it.
func TestTheFullSetIsTheDefault(t *testing.T) {
	t.Setenv(ToolsetEnv, "")
	if got := Toolset(); got != ToolsetFull {
		t.Errorf("an unset toolset is %q, want the full set", got)
	}
	t.Setenv(ToolsetEnv, "nonsense")
	if got := Toolset(); got != ToolsetFull {
		t.Errorf("an unrecognised toolset is %q, want the full set", got)
	}
	t.Setenv(ToolsetEnv, "core")
	if got := Toolset(); got != ToolsetCore {
		t.Errorf("an explicit core toolset is %q", got)
	}
	t.Setenv(ToolsetEnv, "full")
	if got := Toolset(); got != ToolsetFull {
		t.Errorf("an explicit full toolset is %q", got)
	}
}

// TestTheRetiredFacesAreGone pins the removal: the security tool set left the
// catalogue for the Anomis CLI and the old faces are dropped from the registry
// outright, so nothing resolves them under any toolset.
func TestTheRetiredFacesAreGone(t *testing.T) {
	for _, set := range []string{"", "core", "full"} {
		t.Setenv(ToolsetEnv, set)
		reg := DefaultRegistry()
		for _, name := range []string{"ports", "enum", "ldap", "kerb", "browser", "todowrite"} {
			if _, ok := reg.Get(name); ok {
				t.Errorf("%s is still registered under the %q toolset", name, set)
			}
		}
	}
}
