package tool

// research.go is the deep-research front door: one question, several angles,
// a cited report back.
//
// The loop itself is not here. Planning, searching, reading and judging
// sufficiency are model work, so each angle runs as a child agent (the same
// SubagentFactory seam the subagent tool uses) inside its own agent loop. This
// tool owns the orchestration that a single child cannot do:
//
//   - fan-out: one child per angle, bounded, so a wide question is researched
//     in parallel instead of one angle at a time;
//   - budget: every child gets a graduated request budget, and a child that
//     hits it still returns partial findings as a report;
//   - merge: the children's reports come back in angle order, with the
//     sources they cited deduplicated into one list.
//
// The tool layer cannot import the coordinator, so the factory is attached by
// internal/subagent.Attach, exactly as for the subagent tool.

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/harness/operation"
)

// ResearchDepths are the research effort levels.
var ResearchDepths = []string{"quick", "standard", "deep"}

// ResearchTool runs a cited deep-research pass over child agents.
type ResearchTool struct {
	Factory SubagentFactory
	// MaxChildren is both the live-child ceiling and the total fan-out cap:
	// angles beyond it are named in the report as not researched.
	MaxChildren int
	// WallClock bounds the whole pass, all children together.
	WallClock time.Duration
}

// NewResearchTool returns a research tool with no factory attached.
func NewResearchTool() *ResearchTool { return &ResearchTool{MaxChildren: 4} }

func (t *ResearchTool) Name() string { return "research" }

// Description states what the tool is. When to use it and how to phrase the
// angles live in the prompt's toolrules section.
func (t *ResearchTool) Description() string {
	return "Research a question across the web and return a cited report. " +
		"Each angle runs as a child agent with its own search/read loop; the reports merge in angle order with a deduplicated source list. " +
		`Example: {"question":"is faze MVCC?","angles":["commit protocol","concurrency model"],"depth":"standard"}.`
}

func (t *ResearchTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{
				"type":        "string",
				"description": "the question to research, in full.",
			},
			"angles": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "sub-questions to pursue in parallel; one child each. Omit to research the question as a single angle.",
			},
			"depth": map[string]any{
				"type":        "string",
				"enum":        ResearchDepths,
				"description": "quick | standard | deep; sets each child's request budget (10, 20 or 40 requests).",
			},
		},
		"required": []string{"question"},
	}
}

func (t *ResearchTool) Translate(args map[string]any) (operation.Spec, error) {
	question, _ := args["question"].(string)
	question = strings.TrimSpace(question)
	if question == "" {
		return operation.Spec{}, fmt.Errorf("research requires question")
	}
	if depth, _ := args["_depth"].(int); depth > 0 {
		return operation.Spec{}, fmt.Errorf("a child cannot delegate further; do this work in the parent")
	}
	depth, _ := args["depth"].(string)
	depth = strings.TrimSpace(depth)
	if depth == "" {
		depth = "standard"
	}
	if !validResearchDepth(depth) {
		return operation.Spec{}, fmt.Errorf("unknown depth %q; use one of %s", depth, strings.Join(ResearchDepths, ", "))
	}
	angles, err := researchAngles(args["angles"])
	if err != nil {
		return operation.Spec{}, err
	}
	return operation.Spec{Type: "research", Args: map[string]any{
		"question": question,
		"angles":   angles,
		"depth":    depth,
	}}, nil
}

func (t *ResearchTool) TranslateResult(op operation.Operation) string { return op.Output }

func validResearchDepth(depth string) bool {
	for _, known := range ResearchDepths {
		if known == depth {
			return true
		}
	}
	return false
}

// researchAngles normalises the angle list: trimmed, empty entries dropped,
// duplicates removed in first-seen order.
func researchAngles(raw any) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	switch v := raw.(type) {
	case nil:
	case []string:
		for _, s := range v {
			add(s)
		}
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("angles must be strings")
			}
			add(s)
		}
	case string:
		add(v)
	default:
		return nil, fmt.Errorf("angles must be a list of strings")
	}
	return out, nil
}

// Run drives the research pass. Like the subagent tool it is a tool.Runner:
// a pass is nested agent loops, not one queued unit of work.
func (t *ResearchTool) Run(spec operation.Spec) (string, error) {
	return t.RunContext(context.Background(), spec)
}

// RunContext lets the operation manager cancel the pass when its parent run ends.
func (t *ResearchTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	return t.run(ctx, spec)
}

// researchOutcome is one angle's result.
type researchOutcome struct {
	report   string
	requests int
	yielded  bool
	err      error
}

func (t *ResearchTool) run(ctx context.Context, spec operation.Spec) (string, error) {
	if t.Factory == nil {
		return "", fmt.Errorf("research is not available: no factory is attached")
	}
	question, _ := spec.Args["question"].(string)
	question = strings.TrimSpace(question)
	angles, _ := researchAngles(spec.Args["angles"])
	depth, _ := spec.Args["depth"].(string)
	if len(angles) == 0 {
		angles = []string{question}
	}
	max := t.MaxChildren
	if max <= 0 {
		max = 4
	}
	var skipped []string
	if len(angles) > max {
		skipped = angles[max:]
		angles = angles[:max]
	}
	budget := BudgetFor(researchUrgency(depth))

	if t.WallClock > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.WallClock)
		defer cancel()
	}

	outcomes := make([]researchOutcome, len(angles))
	sem := make(chan struct{}, max)
	var wg sync.WaitGroup
	for i, angle := range angles {
		wg.Add(1)
		go func(i int, angle string) {
			defer wg.Done()
			// Acquiring the slot respects cancellation: a child that ignores its
			// context must not keep a timed-out pass waiting on the semaphore.
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				outcomes[i] = researchOutcome{err: ctx.Err()}
				return
			}
			defer func() { <-sem }()
			child, _, err := t.Factory.NewSubagent("general")
			if err != nil {
				outcomes[i] = researchOutcome{err: fmt.Errorf("cannot start a child: %w", err)}
				return
			}
			result, err := child.Run(ctx, researchBrief(question, angle), budget)
			outcomes[i] = researchOutcome{report: result.Final, requests: result.Requests, yielded: result.Yielded, err: err}
		}(i, angle)
	}
	wg.Wait()

	failed := 0
	for _, o := range outcomes {
		if o.err != nil {
			failed++
		}
	}
	if failed == len(outcomes) && len(outcomes) > 0 {
		return "", fmt.Errorf("research failed: every angle errored, first: %v", outcomes[0].err)
	}
	return renderResearch(question, angles, outcomes, skipped), nil
}

// researchUrgency maps depth onto the shared request-budget ladder.
func researchUrgency(depth string) string {
	switch depth {
	case "quick":
		return "low"
	case "deep":
		return "high"
	default:
		return "normal"
	}
}

// researchBrief is what one child is handed: the question, its angle, and the
// protocol that makes the report citable rather than impressionistic.
func researchBrief(question, angle string) string {
	return fmt.Sprintf(`Research one angle of a question and return a cited report.

Question: %s
Angle: %s

Protocol:
1. Search the web for the angle, then fetch the strongest sources. Prefer primary sources over aggregators.
2. Keep a ledger: every factual claim carries the source URL it came from.
3. Check sufficiency: if a key part of the angle is still unanswered, refine the query and search again. Stop when new searches only repeat facts you already have.
4. Return a compact report:
   - findings as short bullets, each with an inline [source](url) citation;
   - contradictions between sources, flagged;
   - a final line starting with "Open questions:" listing what remains unanswered.

Never invent a source or a URL. If the web is unreachable, say so and report only what you can support without citations.`, question, angle)
}

// sourcePattern finds cited URLs in a child's report. The trailing class is
// trimmed afterwards because prose punctuation clings to the match.
var sourcePattern = regexp.MustCompile(`https?://[^\s<>"')\]]+`)

// collectSources returns every cited URL once, sorted.
func collectSources(outcomes []researchOutcome) []string {
	seen := map[string]bool{}
	var urls []string
	for _, o := range outcomes {
		for _, match := range sourcePattern.FindAllString(o.report, -1) {
			url := strings.TrimRight(match, ".,;:!?")
			if url == "" || seen[url] {
				continue
			}
			seen[url] = true
			urls = append(urls, url)
		}
	}
	sort.Strings(urls)
	return urls
}

// renderResearch merges the angle reports into one document: angle order, the
// budget note for a yielded child, the skipped angles, then the sources.
func renderResearch(question string, angles []string, outcomes []researchOutcome, skipped []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Research: %s\n", question)
	for i, angle := range angles {
		fmt.Fprintf(&b, "\n## %s\n\n", angle)
		o := outcomes[i]
		report := strings.TrimSpace(o.report)
		if o.err != nil {
			if report == "" {
				fmt.Fprintf(&b, "(no report: %v)\n", o.err)
				continue
			}
			// A child that failed late may still have found things: keep the
			// partial report rather than throwing the work away.
			fmt.Fprintf(&b, "(incomplete: %v - partial report follows)\n\n", o.err)
		}
		if report == "" {
			report = "(empty report)"
		}
		b.WriteString(report)
		b.WriteString("\n")
		if o.yielded {
			fmt.Fprintf(&b, "\n(budget reached: %d requests, partial report yielded)\n", o.requests)
		}
	}
	if len(skipped) > 0 {
		b.WriteString("\n## Not researched (fan-out cap)\n\n")
		for _, angle := range skipped {
			fmt.Fprintf(&b, "- %s\n", angle)
		}
	}
	if sources := collectSources(outcomes); len(sources) > 0 {
		b.WriteString("\n## Sources\n\n")
		for _, url := range sources {
			fmt.Fprintf(&b, "- %s\n", url)
		}
	}
	return b.String()
}

// Sequential reports the tool as unordered: the angles are independent.
func (t *ResearchTool) Sequential() bool { return false }

// MutationKey puts research passes in their own lane.
func (t *ResearchTool) MutationKey(args map[string]any) string { return "research" }
