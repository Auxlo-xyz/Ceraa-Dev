package tool

import (
	"fmt"
	"strings"

	"ceraa/harness/operation"
	"ceraa/internal/config"
)

// RememberTool writes durable personal facts to the claim store. Claims are
// matched per turn and surfaced only when relevant; nothing here enters
// standing context. The model calls it when the user states a preference,
// constraint, profile fact, decision, or asks to remember something, and
// forget when the user corrects or retracts one.
type RememberTool struct{}

func (t *RememberTool) Name() string { return "remember" }

func (t *RememberTool) Description() string {
	return "Store/retire a durable user fact. remember: type+text; forget: id or exact text. Surfaced only when relevant, never standing context."
}

func (t *RememberTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":     map[string]any{"type": "string", "enum": []string{"remember", "forget"}},
			"type":       map[string]any{"type": "string", "enum": []string{"profile", "preference", "constraint", "goal", "decision", "person"}},
			"text":       map[string]any{"type": "string", "description": "One sentence; forget: exact text."},
			"id":         map[string]any{"type": "string", "description": "forget: claim id."},
			"scope":      map[string]any{"type": "string", "description": "global (default), project:<slug>, or person:<name>."},
			"triggers":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Future matching words."},
			"supersedes": map[string]any{"type": "string", "description": "Id this correction replaces."},
			"key":        map[string]any{"type": "string", "description": "Stable fact key, e.g. company.legal_name. Same-key corrections supersede; equal-trust conflicts surface undetermined."},
			"entities":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact names this fact is about (client, product, person)."},
			"privacy":    map[string]any{"type": "string", "enum": []string{"shared"}, "description": "Owner private only: share with every scope. Default stays in this conversation's scope."},
		},
	}
}

func (t *RememberTool) Translate(args map[string]any) (operation.Spec, error) {
	action, _ := args["action"].(string)
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "remember"
	}
	spec := map[string]any{"action": action}
	switch action {
	case "remember":
		typ, _ := args["type"].(string)
		if _, ok := config.ClaimTypeFromName(typ); !ok {
			return operation.Spec{}, fmt.Errorf("type must be one of profile, preference, constraint, goal, decision, person")
		}
		text, _ := args["text"].(string)
		if strings.TrimSpace(text) == "" {
			return operation.Spec{}, fmt.Errorf("action=remember requires text, one fact in one sentence")
		}
		spec["type"] = strings.ToLower(strings.TrimSpace(typ))
		spec["text"] = text
		for _, k := range []string{"scope", "supersedes", "privacy", "key"} {
			if v, _ := args[k].(string); strings.TrimSpace(v) != "" {
				spec[k] = strings.TrimSpace(v)
			}
		}
		for _, field := range []string{"triggers", "entities"} {
			if raw, ok := args[field].([]any); ok {
				var values []string
				for _, r := range raw {
					if v, ok := r.(string); ok && strings.TrimSpace(v) != "" {
						values = append(values, strings.TrimSpace(v))
					}
				}
				if len(values) > 0 {
					spec[field] = values
				}
			}
		}
	case "forget":
		id, _ := args["id"].(string)
		text, _ := args["text"].(string)
		if strings.TrimSpace(id) == "" && strings.TrimSpace(text) == "" {
			return operation.Spec{}, fmt.Errorf("action=forget requires id or exact text")
		}
		spec["id"] = strings.TrimSpace(id)
		spec["text"] = text
	default:
		return operation.Spec{}, fmt.Errorf("unknown action %q: use remember or forget", action)
	}
	return operation.Spec{Type: "remember", Args: spec}, nil
}

func (t *RememberTool) TranslateResult(op operation.Operation) string { return op.Output }

func (t *RememberTool) Run(spec operation.Spec) (string, error) {
	path, _ := spec.Args["claims_file"].(string)
	if strings.TrimSpace(path) == "" {
		path = config.ClaimsFile()
	}
	action, _ := spec.Args["action"].(string)
	runScope := memoryScope(spec)
	if runScope == config.PrivacyNone {
		return "", fmt.Errorf("memory is not writable from this surface")
	}
	switch action {
	case "forget":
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
		return fmt.Sprintf("forgotten %s: %s", c.ID, c.Text), nil
	default:
		typ, _ := spec.Args["type"].(string)
		text, _ := spec.Args["text"].(string)
		scope, _ := spec.Args["scope"].(string)
		privacy, _ := spec.Args["privacy"].(string)
		supersedes, _ := spec.Args["supersedes"].(string)
		session, _ := spec.Args["session_id"].(string)
		var triggers []string
		if raw, ok := spec.Args["triggers"].([]string); ok {
			triggers = raw
		}
		var entities []string
		if raw, ok := spec.Args["entities"].([]string); ok {
			entities = raw
		}
		key, _ := spec.Args["key"].(string)
		c, isNew, err := config.AddClaim(path, config.Claim{
			Type:  config.ClaimType(typ),
			Text:  text,
			Scope: scope,
			// The harness stamps privacy from the run scope; the
			// model may only ask an owner-private run to share.
			Privacy:    config.WritePrivacy(runScope, privacy),
			SessionID:  session,
			Source:     "remember",
			Confidence: "high",
			Triggers:   triggers,
			Entities:   entities,
			Key:        key,
			Supersedes: supersedes,
		})
		if err != nil {
			return "", err
		}
		if !isNew {
			return fmt.Sprintf("already remembered %s: %s", c.ID, c.Text), nil
		}
		return fmt.Sprintf("remembered %s (%s): %s. It will surface when relevant.", c.ID, c.Type, c.Text), nil
	}
}
