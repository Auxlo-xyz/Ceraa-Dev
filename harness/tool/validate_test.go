package tool

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateArgumentsRequiresDeclaredFieldsAndTypes(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":  map[string]any{"type": "string", "minLength": 1},
			"count": map[string]any{"type": "integer", "minimum": 1},
		},
		"required": []string{"path", "count"},
	}
	if err := ValidateArguments(schema, map[string]any{"path": "x", "count": 2}); err != nil {
		t.Fatal(err)
	}
	for _, args := range []map[string]any{
		{"path": "x"},
		{"path": "x", "count": 1.5},
	} {
		if err := ValidateArguments(schema, args); err == nil {
			t.Fatalf("expected validation error for %#v", args)
		}
	}
	// additionalProperties absent: JSON Schema default, extras allowed.
	if err := ValidateArguments(schema, map[string]any{"path": "x", "count": 1, "extra": true}); err != nil {
		t.Fatal(err)
	}
	strict := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"path": map[string]any{"type": "string"}},
		"required":             []string{"path"},
		"additionalProperties": false,
	}
	if err := ValidateArguments(strict, map[string]any{"path": "x", "extra": true}); err == nil {
		t.Fatal("expected additionalProperties:false to reject the extra key")
	}
}

func TestValidateArgumentsWireShapes(t *testing.T) {
	// Schemas decoded from the wire, taken from real servers the loader
	// will face: mcp-server-fetch's url parameter, server-memory's
	// delete_observations, server-filesystem's edit_file.
	decode := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	fetchTool := decode(t, `{"type":"object","properties":{"url":{"description":"URL to fetch","format":"uri","minLength":1,"title":"Url","type":"string"}},"required":["url"]}`)
	if err := ValidateArguments(fetchTool, map[string]any{"url": "https://example.test"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateArguments(fetchTool, map[string]any{"url": ""}); err == nil {
		t.Fatal("expected minLength to reject an empty url")
	}

	memoryDelete := decode(t, `{"type":"object","properties":{"deletions":{"type":"array","items":{"type":"object","properties":{"entityName":{"type":"string"},"observations":{"type":"array","items":{"type":"string"}}},"required":["entityName","observations"]}}},"required":["deletions"]}`)
	if err := ValidateArguments(memoryDelete, map[string]any{"deletions": []any{map[string]any{"entityName": "a", "observations": []any{"x"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateArguments(memoryDelete, map[string]any{"deletions": []any{map[string]any{"entityName": "a"}}}); err == nil {
		t.Fatal("expected the nested required list to reject a missing observations")
	}

	editFile := decode(t, `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"path":{"type":"string"},"edits":{"items":{"type":"object","properties":{"newText":{"type":"string"},"oldText":{"type":"string"}},"required":["oldText","newText"]},"type":"array"},"dryRun":{"default":false,"type":"boolean"}},"required":["path","edits"]}`)
	if err := ValidateArguments(editFile, map[string]any{"path": "a.txt", "edits": []any{map[string]any{"oldText": "a", "newText": "b"}}}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateArguments(editFile, map[string]any{"path": "a.txt", "edits": []any{map[string]any{"oldText": "a"}}}); err == nil {
		t.Fatal("expected the nested edit to require newText")
	}

	mode := decode(t, `{"type":"object","properties":{"mode":{"type":"string","enum":["fast","slow"]}},"required":["mode"]}`)
	if err := ValidateArguments(mode, map[string]any{"mode": "fast"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateArguments(mode, map[string]any{"mode": "turbo"}); err == nil {
		t.Fatal("expected a wire-carried enum to reject turbo")
	} else if !strings.Contains(err.Error(), `"turbo"`) || !strings.Contains(err.Error(), "must be one of fast, slow") {
		t.Fatalf("unexpected enum error: %v", err)
	}

	optional := decode(t, `{"type":"object","properties":{"maybe":{"type":["string","null"]},"either":{"anyOf":[{"type":"string"},{"type":"integer"}]}}}`)
	cases := []struct {
		args  map[string]any
		valid bool
	}{
		{map[string]any{"maybe": nil, "either": "s"}, true},
		{map[string]any{"maybe": "x", "either": 3}, true},
		{map[string]any{"maybe": 5, "either": "s"}, false},
		{map[string]any{"maybe": "x", "either": true}, false},
	}
	for _, tc := range cases {
		err := ValidateArguments(optional, tc.args)
		if tc.valid && err != nil {
			t.Fatalf("%#v: %v", tc.args, err)
		}
		if !tc.valid && err == nil {
			t.Fatalf("%#v: expected an error", tc.args)
		}
	}

	pinned := decode(t, `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":{"type":"integer"}}`)
	if err := ValidateArguments(pinned, map[string]any{"name": "a", "level": 2}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateArguments(pinned, map[string]any{"name": "a", "level": "high"}); err == nil {
		t.Fatal("expected the additionalProperties schema to reject a string extra")
	}
}

func TestValidateArgumentsChecksNestedValues(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"todos": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":       "object",
					"properties": map[string]any{"content": map[string]any{"type": "string"}},
					"required":   []string{"content"},
				},
			},
		},
		"required": []string{"todos"},
	}
	if err := ValidateArguments(schema, map[string]any{"todos": []any{map[string]any{"content": "run tests"}}}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateArguments(schema, map[string]any{"todos": []any{map[string]any{"content": 1}}}); err == nil {
		t.Fatal("expected nested type error")
	}
}
