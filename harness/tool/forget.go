package tool

import (
	"fmt"
	"strings"

	"ceraa/harness/operation"
	"ceraa/internal/config"
	"ceraa/internal/memrie"
)

// ForgetTool retires a durable claim when the user corrects or retracts
// it. Writing claims is not a tool: durable facts reach the store via
// the session-authored compaction harvest and goal-close records, so
// the model only needs the delete half.
type ForgetTool struct{}

func (t *ForgetTool) Name() string { return "forget" }

func (t *ForgetTool) Description() string {
	return "Forget a saved fact by id or exact wording when the user corrects or withdraws it."
}

func (t *ForgetTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":   map[string]any{"type": "string", "description": "Saved fact id."},
			"text": map[string]any{"type": "string", "description": "Exact saved wording."},
		},
	}
}

func (t *ForgetTool) Translate(args map[string]any) (operation.Spec, error) {
	id, _ := args["id"].(string)
	text, _ := args["text"].(string)
	if strings.TrimSpace(id) == "" && strings.TrimSpace(text) == "" {
		return operation.Spec{}, fmt.Errorf("give the saved fact id or its exact wording")
	}
	return operation.Spec{Type: "forget", Args: map[string]any{
		"id":   strings.TrimSpace(id),
		"text": text,
	}}, nil
}

func (t *ForgetTool) TranslateResult(op operation.Operation) string { return op.Output }

func (t *ForgetTool) Run(spec operation.Spec) (string, error) {
	path, _ := spec.Args["claims_file"].(string)
	if strings.TrimSpace(path) == "" {
		path = config.ClaimsFile()
	}
	runScope := memoryScope(spec)
	if runScope == config.PrivacyNone {
		return "", fmt.Errorf("memory cannot be changed from here")
	}
	id, _ := spec.Args["id"].(string)
	text, _ := spec.Args["text"].(string)
	target := id
	if target == "" {
		target = text
	}
	c, err := config.ForgetClaimScoped(path, target, runScope)
	if err != nil {
		return "", err
	}
	memrie.DualForget(runScope, c.ID)
	return fmt.Sprintf("forgotten %s: %s", c.ID, c.Text), nil
}
