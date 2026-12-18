package compaction

import (
	"strings"
	"testing"
)

func TestValidateMemoryRejectsTemplateVerbatim(t *testing.T) {
	var b strings.Builder
	for _, heading := range requiredMemoryHeadings() {
		b.WriteString("## " + heading + "\n")
		b.WriteString("Record the main goal and current task. " + strings.Repeat("filler text to pass the length floor. ", 4) + "\n")
	}
	if err := validateMemory(b.String(), ""); err == nil {
		t.Fatal("template-verbatim memory accepted")
	}
}
