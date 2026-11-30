package tool

import (
	"fmt"

	"ceraa/harness/operation"
)

// maxInspectReads caps the reads half of one inspect call.
const maxInspectReads = 8

// InspectTool - one structured call that searches code and reads files.
//
// The drill it replaces: bash rg -> read -> read -> read. Each of those round
// trips is a full request, and the search result usually names the files the
// next reads open anyway, so one call carries both halves and the agent stops
// re-deriving what it already saw.
type InspectTool struct{}

func (i *InspectTool) Name() string { return "inspect" }

func (i *InspectTool) Description() string {
	return "Search code and read multiple files or line ranges in one call. " +
		"Pass search (a regex over a directory tree, matches grouped by file with line numbers) " +
		"and/or reads (up to 8 files or line windows). " +
		"Prefer one inspect call over a bash grep/rg followed by several read calls."
}

func (i *InspectTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"search": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern":     map[string]any{"type": "string", "description": "Regular expression to match. An invalid pattern is treated as literal text."},
					"path":        map[string]any{"type": "string", "description": "Directory or file to search, relative or absolute (default the working directory)."},
					"glob":        map[string]any{"type": "string", "description": "Only search file names matching this glob, e.g. *.go."},
					"ignore_case": map[string]any{"type": "boolean", "description": "Case-insensitive matching (default true)."},
					"max_results": map[string]any{"type": "integer", "description": "Stop after this many matching lines (default 50, max 200)."},
					"context":     map[string]any{"type": "integer", "description": "Lines of context around each match, 0-3 (default 0)."},
				},
				"required": []string{"pattern"},
			},
			"reads": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":   map[string]any{"type": "string", "description": "Absolute or relative path"},
						"offset": map[string]any{"type": "integer", "description": "First line to return, counting from 1."},
						"limit":  map[string]any{"type": "integer", "description": "How many lines to return from offset."},
					},
					"required": []string{"path"},
				},
			},
		},
	}
}

func (i *InspectTool) Translate(args map[string]any) (operation.Spec, error) {
	specArgs := map[string]any{}
	// The flat form a model sometimes sends: the search keys at the top
	// level instead of under "search". Same meaning, promoted so the nested
	// handling below does the work once.
	if _, nested := args["search"].(map[string]any); !nested {
		if p, _ := args["pattern"].(string); p != "" {
			search := map[string]any{}
			for _, key := range []string{"pattern", "path", "glob", "ignore_case", "max_results", "context"} {
				if v, ok := args[key]; ok {
					search[key] = v
				}
			}
			args["search"] = search
		}
	}
	if search, ok := args["search"].(map[string]any); ok && len(search) > 0 {
		pattern, ok := search["pattern"].(string)
		if !ok || pattern == "" {
			return operation.Spec{}, fmt.Errorf("search.pattern is required")
		}
		entry := map[string]any{"pattern": pattern}
		if p, ok := search["path"].(string); ok && p != "" {
			entry["path"] = p
		}
		if g, ok := search["glob"].(string); ok && g != "" {
			entry["glob"] = g
		}
		if ic, ok := search["ignore_case"].(bool); ok {
			entry["ignore_case"] = ic
		}
		if n, ok := positiveIntArg(search["max_results"]); ok {
			entry["max_results"] = n
		}
		if n, ok := positiveIntArg(search["context"]); ok {
			entry["context"] = n
		}
		specArgs["search"] = entry
	}
	if raw, ok := args["reads"].([]any); ok && len(raw) > 0 {
		if len(raw) > maxInspectReads {
			return operation.Spec{}, fmt.Errorf("reads takes at most %d entries, got %d", maxInspectReads, len(raw))
		}
		reads := make([]map[string]any, 0, len(raw))
		for _, item := range raw {
			entry, ok := item.(map[string]any)
			if !ok {
				return operation.Spec{}, fmt.Errorf("each reads entry is an object with a path")
			}
			p, ok := entry["path"].(string)
			if !ok || p == "" {
				return operation.Spec{}, fmt.Errorf("each reads entry needs a path")
			}
			r := map[string]any{"path": p}
			if n, ok := positiveIntArg(entry["offset"]); ok {
				r["offset"] = n
			}
			if n, ok := positiveIntArg(entry["limit"]); ok {
				r["limit"] = n
			}
			reads = append(reads, r)
		}
		specArgs["reads"] = reads
	}
	if len(specArgs) == 0 {
		return operation.Spec{}, fmt.Errorf("inspect needs a search or reads")
	}
	return operation.Spec{Type: "inspect", Args: specArgs}, nil
}

func (i *InspectTool) TranslateResult(op operation.Operation) string {
	return op.Output
}
