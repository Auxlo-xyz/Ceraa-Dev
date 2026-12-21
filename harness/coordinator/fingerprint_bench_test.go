package coordinator

import (
	"fmt"
	"strings"
	"testing"

	"ceraa/harness/llm"
)

func benchHistory(n int) []llm.Item {
	items := make([]llm.Item, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, llm.Item{Kind: "text", Role: llm.RoleUser, Text: strings.Repeat(fmt.Sprintf("message %d ", i), 40)})
	}
	return items
}

func BenchmarkFingerprintFresh500(b *testing.B) {
	tools := []llm.ToolDef{{Name: "read", Description: "read a file", Parameters: map[string]any{"type": "object"}}}
	items := benchHistory(500)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		promptFingerprints(tools, items, 498)
	}
}

func BenchmarkFingerprintAppend500(b *testing.B) {
	tools := []llm.ToolDef{{Name: "read", Description: "read a file", Parameters: map[string]any{"type": "object"}}}
	items := benchHistory(500)
	f := &promptFingerprinter{}
	f.fingerprints(tools, items, 498)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		grown := append(items, llm.Item{Kind: "text", Role: llm.RoleAssistant, Text: "one more turn"})
		f.fingerprints(tools, grown, 500)
	}
}
