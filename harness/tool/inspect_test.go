package tool

import (
	"strings"
	"testing"
)

func TestInspectTranslateRequiresAnOperation(t *testing.T) {
	var i InspectTool
	if _, err := i.Translate(map[string]any{}); err == nil {
		t.Fatal("empty args accepted")
	}
	if _, err := i.Translate(map[string]any{"reads": []any{}}); err == nil {
		t.Fatal("an empty reads list accepted")
	}
	if _, err := i.Translate(map[string]any{"search": map[string]any{}}); err == nil {
		t.Fatal("a search without a pattern accepted")
	}
	_, err := i.Translate(map[string]any{"reads": []any{map[string]any{}}})
	if err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("a read without a path: %v", err)
	}
}

func TestInspectTranslateBuildsSpec(t *testing.T) {
	var i InspectTool
	spec, err := i.Translate(map[string]any{
		"search": map[string]any{"pattern": "todo", "glob": "*.go", "max_results": 10, "context": 2},
		"reads":  []any{map[string]any{"path": "a.go", "offset": 3, "limit": 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Type != "inspect" {
		t.Fatalf("type %q", spec.Type)
	}
	search := spec.Args["search"].(map[string]any)
	if search["pattern"] != "todo" || search["glob"] != "*.go" || search["max_results"] != 10 || search["context"] != 2 {
		t.Fatalf("search args %#v", search)
	}
	reads := spec.Args["reads"].([]map[string]any)
	if len(reads) != 1 || reads[0]["path"] != "a.go" || reads[0]["offset"] != 3 || reads[0]["limit"] != 5 {
		t.Fatalf("reads %#v", reads)
	}
}

func TestInspectTranslateCapsReads(t *testing.T) {
	var i InspectTool
	reads := make([]any, 9)
	for n := range reads {
		reads[n] = map[string]any{"path": "f"}
	}
	_, err := i.Translate(map[string]any{"reads": reads})
	if err == nil || !strings.Contains(err.Error(), "at most 8") {
		t.Fatalf("nine reads: %v", err)
	}
}

// A model that sends the search keys flat instead of under "search" still
// gets the search: the arguments are promoted, not rejected.
func TestInspectTranslatePromotesFlatSearchArgs(t *testing.T) {
	var i InspectTool
	spec, err := i.Translate(map[string]any{
		"pattern": "goalSetupAfter",
		"path":    "harness/coordinator",
		"glob":    "*.go",
	})
	if err != nil {
		t.Fatalf("translate: %s", err)
	}
	search, ok := spec.Args["search"].(map[string]any)
	if !ok {
		t.Fatalf("the flat args were not promoted into a search: %#v", spec.Args)
	}
	if search["pattern"] != "goalSetupAfter" || search["path"] != "harness/coordinator" || search["glob"] != "*.go" {
		t.Errorf("search = %#v, want the flat keys carried over", search)
	}
}
