package tool

import (
	"encoding/json"
	"testing"

	"ceraa/harness/llm"
)

// The retired faces and the recall_archive alias are gone outright, so the
// catalogue is flat: every registered tool is one the model is offered. A
// hidden registration is cost without benefit, so this pins the catalogue flat.
func TestTheCatalogIsFlat(t *testing.T) {
	reg := DefaultRegistry()
	all := toolDefinitions(reg.All())
	offered := toolDefinitions(reg.Offered())
	if len(all) != len(offered) {
		t.Fatalf("all=%d offered=%d: a tool is registered but not offered", len(all), len(offered))
	}
	allTokens := llm.EstimateToolDefinitionTokens(all)
	offeredTokens := llm.EstimateToolDefinitionTokens(offered)
	if allTokens != offeredTokens {
		t.Fatalf("all=%d offered=%d: the offered catalog is not the whole catalogue", allTokens, offeredTokens)
	}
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
