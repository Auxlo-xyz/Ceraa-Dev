package coordinator

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"ceraa/harness/tool"
)

// Tool simplicity baseline, pinned 2026-12-20 after the goal and edit
// simplifications. The catalogue the model pays for every turn is measured
// exactly as offered: default registry plus the telegram-attached tools and
// the run_batch envelope, summary injection on. A tool may shrink freely;
// growing past its pinned bytes, adding a tool, or gaining a simplicity
// violation fails here so the cost is a decision, not drift.
//
// Simplicity rules, aimed at a 30B model filling slots:
//   - plain name: lowercase snake_case, short
//   - flat schema: no nested object properties, no arrays of objects
//   - few enums: at most two enum fields
//   - required essentials only: at most three required fields
//   - lean declaration: at most 900 bytes of canonical JSON
//
// One exception, by owner decision 2026-12-20: an array of objects that
// saves whole model turns is not a violation. edit.edits applies many
// changes in one call instead of one call per change, and run_batch.calls
// runs many tools in one turn with intermediates withheld. Flattening
// either would cost more turns than the shape costs the model, so those
// two fields are exempt from the array-of-objects rule only. Every other
// rule still applies to both tools, and any other array of objects still
// violates. The exemption list below is exact: tool and field, nothing
// broader, so a new turn-saving case is a deliberate addition here.
//
// Existing violations are pinned per tool below. Fixing one means deleting
// its entry; the test fails on a stale entry too, so the list only shrinks.
var toolByteBaseline = map[string]int{
	"bash": 586, "edit": 755, "forget": 513, "goal": 396,
	"list_secrets": 670, "mcp_use": 679, "one": 839, "question": 642,
	"read": 598, "recall": 855, "research": 638, "run_batch": 1113,
	"run_command_with_secret": 888, "schedule": 706, "send_media": 713,
	"subagent": 889, "tg_react": 698, "webfetch": 681, "websearch": 749,
	"write": 595,
}

// recall pin raised 2026-12-23: skip, before_seq, after_seq, and history
// were accepted but hidden, so a small model could not use pagination or
// history at all. Surfacing them costs 100 bytes on this tool, paid for
// many times over by the shorter summary label description every
// summary-carrying tool repeats; the catalogue total fell by 890 bytes.
//
// run_command_with_secret pin raised 2026-12-24: secrets/env_vars arrays
// let one deployment command carry up to five credentials instead of one.
// The declaration stays under the 900-byte lean ceiling, and the catalogue
// total remains below its baseline.
//
// run_batch bytes: the summary-carrying envelope is what user-facing
// runs always sent; it is now frozen in the tool window and measured
// as sent, where the pin previously measured the plain variant.
var toolViolationBaseline = map[string][]string{"run_batch": {"bytes"}}

// turnSavingArrayExceptions names the exact tool fields exempt from the
// array-of-objects rule because the array saves whole model turns:
// edit.edits is many file changes in one call, run_batch.calls is many
// tool calls in one turn. See the rationale in the file header.
var turnSavingArrayExceptions = map[string]map[string]bool{
	"edit":      {"edits": true},
	"run_batch": {"calls": true},
}

const toolCatalogueByteBaseline = 13835

var plainToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,23}$`)

func simplicityViolations(name string, declBytes int, params map[string]any) []string {
	var out []string
	if !plainToolName.MatchString(name) {
		out = append(out, "name")
	}
	if declBytes > 900 {
		out = append(out, "bytes")
	}
	props, _ := params["properties"].(map[string]any)
	enums := 0
	for field, raw := range props {
		spec, _ := raw.(map[string]any)
		if spec == nil {
			continue
		}
		if _, ok := spec["enum"]; ok {
			enums++
		}
		switch spec["type"] {
		case "object":
			if _, hasProps := spec["properties"]; hasProps {
				out = append(out, "nested-object:"+field)
			}
		case "array":
			items, _ := spec["items"].(map[string]any)
			if items != nil && items["type"] == "object" && !turnSavingArrayExceptions[name][field] {
				out = append(out, "array-of-objects:"+field)
			}
		}
	}
	if enums > 2 {
		out = append(out, fmt.Sprintf("enums:%d", enums))
	}
	required := 0
	switch raw := params["required"].(type) {
	case []string:
		required = len(raw)
	case []any:
		required = len(raw)
	}
	if required > 3 {
		out = append(out, fmt.Sprintf("required:%d", required))
	}
	sort.Strings(out)
	return out
}

func TestToolSimplicityBaseline(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	reg := tool.DefaultRegistry()
	reg.Register(&tool.ScheduleTool{})
	reg.Register(&tool.SendMediaTool{})
	reg.Register(&tool.TgReactTool{})
	decls := currentToolDeclarations(reg, true)

	type row struct {
		name       string
		bytes      int
		violations []string
	}
	var rows []row
	total := 0
	add := func(name, desc string, params map[string]any) {
		raw, err := json.Marshal(map[string]any{
			"name": name, "description": desc, "parameters": params,
		})
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		total += len(raw)
		rows = append(rows, row{name, len(raw), simplicityViolations(name, len(raw), params)})
	}
	for _, d := range decls {
		add(d.Name, d.Description, d.Parameters)
	}
	// run_batch is part of currentToolDeclarations now (frozen in the
	// window); adding it again double-counted the catalogue.
	sort.Slice(rows, func(i, j int) bool { return rows[i].bytes > rows[j].bytes })

	var table strings.Builder
	fmt.Fprintf(&table, "tool catalogue: %d tools, %d bytes, ~%d tokens\n", len(rows), total, total/4)
	for _, r := range rows {
		fmt.Fprintf(&table, "%-28s %5d B ~%4d tok  %s\n", r.name, r.bytes, r.bytes/4, strings.Join(r.violations, ","))
	}
	t.Log("\n" + table.String())

	if total > toolCatalogueByteBaseline {
		t.Errorf("catalogue %d bytes exceeds baseline %d", total, toolCatalogueByteBaseline)
	}
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.name] = true
		base, ok := toolByteBaseline[r.name]
		if !ok {
			t.Errorf("tool %s not in baseline (%d bytes): pin it deliberately", r.name, r.bytes)
			continue
		}
		if r.bytes > base {
			t.Errorf("tool %s grew: %d bytes over baseline %d", r.name, r.bytes, base)
		}
		want := toolViolationBaseline[r.name]
		if strings.Join(r.violations, ",") != strings.Join(want, ",") {
			t.Errorf("tool %s violations %v, baseline %v: fix the schema or update the pin deliberately", r.name, r.violations, want)
		}
	}
	for name := range toolByteBaseline {
		if !seen[name] {
			t.Errorf("baseline tool %s no longer offered: remove its pin", name)
		}
	}
}
