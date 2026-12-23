package tool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"ceraa/harness/operation"
)

// researchStub is a factory whose children report the angle they were handed.
type researchStub struct {
	mu      sync.Mutex
	briefs  []string
	kinds   []string
	budgets []int
}

func (f *researchStub) SubagentFor(id string) (Subagent, error) {
	return nil, errors.New("no resume")
}

func (f *researchStub) NewSubagent(kind string) (Subagent, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kinds = append(f.kinds, kind)
	return &researchChild{factory: f}, fmt.Sprintf("id-%d", len(f.kinds)), nil
}

type researchChild struct{ factory *researchStub }

func (c *researchChild) Run(ctx context.Context, brief string, budget RequestBudget) (SubagentResult, error) {
	c.factory.mu.Lock()
	c.factory.briefs = append(c.factory.briefs, brief)
	c.factory.budgets = append(c.factory.budgets, budget.Soft)
	c.factory.mu.Unlock()
	angle := briefAngle(brief)
	if strings.Contains(angle, "dead") {
		return SubagentResult{}, errors.New("child died")
	}
	if strings.Contains(angle, "fail") {
		return SubagentResult{Final: "partial finding for " + angle}, errors.New("child failed")
	}
	return SubagentResult{
		Final:    "finding for " + angle + " [source](https://a.example/x) also https://b.example/y",
		Requests: 3,
	}, nil
}

func briefAngle(brief string) string {
	for _, line := range strings.Split(brief, "\n") {
		if strings.HasPrefix(line, "Angle: ") {
			return strings.TrimPrefix(line, "Angle: ")
		}
	}
	return ""
}

func runResearch(t *testing.T, tool *ResearchTool, args map[string]any) string {
	t.Helper()
	spec, err := tool.Translate(args)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	out, err := tool.Run(spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return out
}

func TestResearchFansOutPerAngle(t *testing.T) {
	factory := &researchStub{}
	tool := NewResearchTool()
	tool.Factory = factory
	out := runResearch(t, tool, map[string]any{
		"question": "is go fast",
		"angles":   []any{"runtime", "compiler"},
		"depth":    "quick",
	})
	if len(factory.briefs) != 2 {
		t.Fatalf("children = %d, want 2", len(factory.briefs))
	}
	for _, brief := range factory.briefs {
		if !strings.Contains(brief, "Question: is go fast") {
			t.Fatalf("brief lost the question:\n%s", brief)
		}
	}
	if !strings.Contains(out, "## runtime") || !strings.Contains(out, "## compiler") {
		t.Fatalf("report missing an angle section:\n%s", out)
	}
	if factory.budgets[0] != 10 {
		t.Fatalf("quick depth budget = %d, want 10", factory.budgets[0])
	}
}

func TestResearchDedupesSources(t *testing.T) {
	factory := &researchStub{}
	tool := NewResearchTool()
	tool.Factory = factory
	out := runResearch(t, tool, map[string]any{
		"question": "q",
		"angles":   []any{"a", "b"},
	})
	at := strings.Index(out, "## Sources")
	if at < 0 {
		t.Fatalf("no sources section:\n%s", out)
	}
	sources := out[at:]
	if got := strings.Count(sources, "https://a.example/x"); got != 1 {
		t.Fatalf("a.example listed %d times in sources, want 1:\n%s", got, sources)
	}
	if !strings.Contains(sources, "https://b.example/y") {
		t.Fatalf("b.example missing:\n%s", sources)
	}
}

func TestResearchDefaultsToOneChild(t *testing.T) {
	factory := &researchStub{}
	tool := NewResearchTool()
	tool.Factory = factory
	runResearch(t, tool, map[string]any{"question": "what is mvcc"})
	if len(factory.briefs) != 1 {
		t.Fatalf("children = %d, want 1", len(factory.briefs))
	}
	if angle := briefAngle(factory.briefs[0]); angle != "what is mvcc" {
		t.Fatalf("angle = %q, want the question", angle)
	}
}

func TestResearchRequiresFactory(t *testing.T) {
	tool := NewResearchTool()
	_, err := tool.Run(operation.Spec{Type: "research", Args: map[string]any{"question": "q"}})
	if err == nil {
		t.Fatal("ran without a factory")
	}
	if !strings.Contains(err.Error(), "research is not available here") {
		t.Fatalf("err = %v", err)
	}
}

func TestResearchTranslateRejectsDepth(t *testing.T) {
	tool := NewResearchTool()
	if _, err := tool.Translate(map[string]any{"question": "q", "_depth": 1}); err == nil {
		t.Fatal("a child was allowed to delegate")
	}
}

func TestResearchTranslateNormalisesAngles(t *testing.T) {
	tool := NewResearchTool()
	spec, err := tool.Translate(map[string]any{
		"question": "q",
		"angles":   []any{" a ", "", "a", "b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	angles, _ := spec.Args["angles"].([]string)
	if len(angles) != 2 || angles[0] != "a" || angles[1] != "b" {
		t.Fatalf("angles = %v", angles)
	}
	if spec.Args["depth"] != "standard" {
		t.Fatalf("depth = %v", spec.Args["depth"])
	}
}

func TestResearchCapsFanOut(t *testing.T) {
	factory := &researchStub{}
	tool := NewResearchTool()
	tool.Factory = factory
	tool.MaxChildren = 2
	out := runResearch(t, tool, map[string]any{
		"question": "q",
		"angles":   []any{"a", "b", "c", "d"},
	})
	if len(factory.briefs) != 2 {
		t.Fatalf("children = %d, want 2", len(factory.briefs))
	}
	if !strings.Contains(out, "Angles not researched") || !strings.Contains(out, "- c") || !strings.Contains(out, "- d") {
		t.Fatalf("skipped angles not reported:\n%s", out)
	}
}

func TestResearchPartialFailure(t *testing.T) {
	factory := &researchStub{}
	tool := NewResearchTool()
	tool.Factory = factory
	out := runResearch(t, tool, map[string]any{
		"question": "q",
		"angles":   []any{"ok", "fail", "dead"},
	})
	if !strings.Contains(out, "finding for ok") {
		t.Fatalf("surviving report missing:\n%s", out)
	}
	if !strings.Contains(out, "partial finding for fail") || !strings.Contains(out, "(That angle did not finish. What it found follows.)") && !strings.Contains(out, "child failed") {
		t.Fatalf("partial report from a failed child not kept:\n%s", out)
	}
	if !strings.Contains(out, "(That angle did not finish, so it produced no report.)") && !strings.Contains(out, "child died") {
		t.Fatalf("empty failure not reported:\n%s", out)
	}
}
