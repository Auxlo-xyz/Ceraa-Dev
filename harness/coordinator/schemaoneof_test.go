package coordinator

import (
	"strings"
	"testing"
)

// A tool with mutually exclusive call forms must show the valid combinations
// in its argument catalog: the flat property list reads as if path, edits and
// files could all be sent together, which is exactly the call the batch editor
// rejects.
func TestToolCatalogArgumentsRendersOneOfShapes(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":  map[string]any{"type": "string"},
			"files": map[string]any{"type": "array"},
			"edits": map[string]any{"type": "array"},
		},
		"oneOf": []any{
			map[string]any{"required": []string{"path", "edits"}},
			map[string]any{"required": []string{"files"}},
		},
	}
	got := toolCatalogArguments(schema)
	for _, want := range []string{"(one of:", "{path, edits}", "{files}"} {
		if !strings.Contains(got, want) {
			t.Errorf("catalog %q missing %q", got, want)
		}
	}
}

// A schema without oneOf keeps its old rendering.
func TestToolCatalogArgumentsWithoutOneOf(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string"}},
		"required":   []string{"path"},
	}
	if got := toolCatalogArguments(schema); got != "{path: string}" {
		t.Fatalf("catalog = %q, want {path: string}", got)
	}
}
