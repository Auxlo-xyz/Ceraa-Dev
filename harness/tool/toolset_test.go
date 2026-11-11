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

// TestTheSpecialistsStayHidden is the other half: the security tool set left
// the catalogue for the Anomis CLI, so the specialists are registered for
// replay but offered under no toolset.
func TestTheSpecialistsStayHidden(t *testing.T) {
	for _, set := range []string{"", "core", "full"} {
		t.Setenv(ToolsetEnv, set)
		reg := DefaultRegistry()
		offered := map[string]bool{}
		for _, item := range reg.Offered() {
			offered[item.Name()] = true
		}
		for _, name := range []string{"ports", "enum", "ldap", "kerb"} {
			if offered[name] {
				t.Errorf("%s is offered under the %q toolset, want hidden", name, set)
			}
			if _, ok := reg.Get(name); !ok {
				t.Errorf("%s is not registered under the %q toolset, so a recorded session calling it by name would not resolve", name, set)
			}
		}
	}
	// A hidden tool is still executable: the registry resolves it by name
	// whether or not it is offered.
	t.Setenv(ToolsetEnv, "")
	reg := DefaultRegistry()
	if _, ok := reg.Get("ldap"); !ok {
		t.Error("the directory tool is not executable by name")
	}
}
