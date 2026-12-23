package operation

import (
	"strings"
	"testing"
)

func TestResolveReportsClosestLines(t *testing.T) {
	content := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello world\")\n\tfmt.Println(\"goodbye world\")\n}\n"
	match := locate(content, "fmt.Println(\"helo world\")")
	_, reason := match.resolve(content, "main.go", "fmt.Println(\"helo world\")", 0)
	if !strings.Contains(reason, "Closest lines:") {
		t.Fatalf("expected a closest-lines hint, got: %s", reason)
	}
	if !strings.Contains(reason, "line 6") {
		t.Fatalf("expected the closest line number in the hint, got: %s", reason)
	}
}

func TestResolveStaysPlainWithoutAnyNeighbour(t *testing.T) {
	content := "one\ntwo\nthree\n"
	match := locate(content, "zzzqqq wwww")
	_, reason := match.resolve(content, "f.go", "zzzqqq wwww", 0)
	if reason != "the exact text in old_text was not found in f.go" {
		t.Fatalf("no neighbour, no hint: %q", reason)
	}
}
