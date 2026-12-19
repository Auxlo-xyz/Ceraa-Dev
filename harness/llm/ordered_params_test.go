package llm

import (
	"strings"
	"testing"
)

func TestOrderedParametersSummaryFirst(t *testing.T) {
	raw := string(OrderedParameters(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string"},
			"summary": map[string]any{"type": "string"},
			"offset":  map[string]any{"type": "integer"},
		},
		"required": []any{"summary", "path"},
	}))
	props := raw[strings.Index(raw, `"properties"`):]
	if !strings.HasPrefix(props, `"properties":{"summary":`) {
		t.Fatalf("summary not first property: %s", raw)
	}
	if !strings.Contains(raw, `"required":["summary","path"]`) {
		t.Fatalf("required order lost: %s", raw)
	}
}
