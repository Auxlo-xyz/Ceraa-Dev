package tool

import (
	"encoding/json"
	"testing"

	"ceraa/harness/llm"
)

// The retired faces are gone outright, so the catalogue has no hidden tier.
// The one exception is the recall_archive alias, kept hidden so a recorded
// session that still calls the old name keeps replaying. Anything else
// registered but not offered is a hidden tier again: cost without benefit.
func TestTheCatalogHasNoHiddenTier(t *testing.T) {
	reg := DefaultRegistry()
	all := toolDefinitions(reg.All())
	offered := toolDefinitions(reg.Offered())
	if len(all)-len(offered) > 1 {
		t.Fatalf("all=%d offered=%d: more than the recall_archive alias is hidden", len(all), len(offered))
	}
	for _, def := range all {
		if def.Name == "recall_archive" {
			return
		}
	}
	t.Fatal("the recall_archive alias is missing, so a recorded call under the old name cannot replay")
}

func toolDefinitions(tools []Tool) []llm.ToolDef {
	defs := make([]llm.ToolDef, 0, len(tools))
	for _, item := range tools {
		defs = append(defs, llm.ToolDef{Name: item.Name(), Description: item.Description(), Parameters: item.Schema()})
	}
	return defs
}

func TestOfferedToolDefinitionsAreJSONSerializable(t *testing.T) {
	for _, item := range DefaultRegistry().Offered() {
		if _, err := json.Marshal(llm.ToolDef{Name: item.Name(), Description: item.Description(), Parameters: item.Schema()}); err != nil {
			t.Fatalf("%s definition: %v", item.Name(), err)
		}
	}
}
