package coordinator

// repairarguments_test.go pins the edit_line/batch_edit_file argument
// repair (December bug #2, 2026-12-01): models carry the old_string/
// new_string spelling over from sibling tools and the schema wants
// old_text/new_text. 13/13 edit_line calls in one session failed at
// $.old_text is required; the aliases normalize before ValidateArguments,
// flat on edit_line and nested inside batch_edit_file's edits[] and
// files[].edits[].

import "testing"

func TestRepairEditLineTextAliases(t *testing.T) {
	args := map[string]any{"path": "a.go", "old_string": "x", "new_string": "y"}
	if !repairToolArguments("edit_line", args) {
		t.Fatal("edit_line aliases not repaired")
	}
	if args["old_text"] != "x" || args["new_text"] != "y" {
		t.Fatalf("old_string/new_string not normalized: %v", args)
	}
	if _, exists := args["old_string"]; exists {
		t.Fatal("alias key left behind")
	}
}

func TestRepairEditLineSearchReplaceAliases(t *testing.T) {
	args := map[string]any{"file": "a.go", "search": "x", "replace": "y"}
	repairToolArguments("edit_line", args)
	if args["path"] != "a.go" || args["old_text"] != "x" || args["new_text"] != "y" {
		t.Fatalf("search/replace not normalized: %v", args)
	}
}

func TestRepairEditLineCanonicalArgsUntouched(t *testing.T) {
	args := map[string]any{"path": "a.go", "old_text": "x", "new_text": "y"}
	if repairToolArguments("edit_line", args) {
		t.Fatalf("canonical arguments were rewritten: %v", args)
	}
}

func TestRepairBatchEditFileNestedAliases(t *testing.T) {
	args := map[string]any{
		"files": []any{
			map[string]any{
				"file": "a.go",
				"edits": []any{
					map[string]any{"old_string": "x", "new_string": "y"},
				},
			},
		},
		"edits": []any{
			map[string]any{"search": "p", "replace": "q"},
		},
	}
	if !repairToolArguments("batch_edit_file", args) {
		t.Fatal("nested aliases not repaired")
	}
	files, ok := args["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("files lost: %v", args["files"])
	}
	file, ok := files[0].(map[string]any)
	if !ok {
		t.Fatalf("file entry lost: %v", files[0])
	}
	if file["path"] != "a.go" {
		t.Fatalf("nested file alias not normalized: %v", file)
	}
	edits, ok := file["edits"].([]any)
	if !ok || len(edits) != 1 {
		t.Fatalf("nested edits lost: %v", file["edits"])
	}
	edit, ok := edits[0].(map[string]any)
	if !ok {
		t.Fatalf("nested edit lost: %v", edits[0])
	}
	if edit["old_text"] != "x" || edit["new_text"] != "y" {
		t.Fatalf("files[].edits[] aliases not normalized: %v", edit)
	}
	if _, exists := file["file"]; exists {
		t.Fatal("nested alias key left behind")
	}
	batch, ok := args["edits"].([]any)
	if !ok || len(batch) != 1 {
		t.Fatalf("top-level edits lost: %v", args["edits"])
	}
	item, ok := batch[0].(map[string]any)
	if !ok {
		t.Fatalf("top-level edit lost: %v", batch[0])
	}
	if item["old_text"] != "p" || item["new_text"] != "q" {
		t.Fatalf("edits[] aliases not normalized: %v", item)
	}
}
