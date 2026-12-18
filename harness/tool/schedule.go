package tool

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/scheduler"
)

// ScheduleTool lets the agent set its own follow-up runs through the same
// scheduler store /schedule uses, so a goal can keep moving without a human
// poking it. The scheduler file and chat are bound when the registry is built
// for a run; the session and project are stamped into the call args.
type ScheduleTool struct {
	SchedulerFile string
	ChatID        int64
	CreatorID     int64
	CreatorRole   string
	Scope         string
}

func (t *ScheduleTool) Name() string { return "schedule" }

func (t *ScheduleTool) Description() string {
	return "Set your own follow-up run in this session: create a job that fires later or repeats, list this session's jobs, or cancel one. Use it when a goal needs a next step you cannot take now."
}

func (t *ScheduleTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"create", "list", "cancel"}, "description": "What to do."},
			"name":   map[string]any{"type": "string", "description": "Short label shown in /schedule list."},
			"prompt": map[string]any{"type": "string", "description": "The instruction your future run receives. Make it self-contained: it starts without this conversation."},
			"every":  map[string]any{"type": "string", "description": "Repeat interval such as 30m or 2h (minimum 1m). Use every or at, not both."},
			"at":     map[string]any{"type": "string", "description": "One-shot fire time in RFC3339, such as 2026-12-09T08:00:00Z. Use every or at, not both."},
			"id":     map[string]any{"type": "string", "description": "Job id, for cancel."},
		},
		"required": []string{"action"},
	}
}

func (t *ScheduleTool) Translate(args map[string]any) (operation.Spec, error) {
	action, _ := args["action"].(string)
	specArgs := map[string]any{"action": action}
	switch action {
	case "create":
		prompt, _ := args["prompt"].(string)
		if strings.TrimSpace(prompt) == "" {
			return operation.Spec{}, fmt.Errorf("prompt is required when creating a job")
		}
		every, _ := args["every"].(string)
		at, _ := args["at"].(string)
		if (every == "") == (at == "") {
			return operation.Spec{}, fmt.Errorf("give exactly one of every (repeat) or at (one-shot)")
		}
		if every != "" {
			d, err := time.ParseDuration(every)
			if err != nil {
				return operation.Spec{}, fmt.Errorf("every: %w", err)
			}
			if d < time.Minute {
				return operation.Spec{}, fmt.Errorf("every must be at least 1m, got %s", every)
			}
			specArgs["interval"] = int64(d)
		} else {
			when, err := time.Parse(time.RFC3339, at)
			if err != nil {
				return operation.Spec{}, fmt.Errorf("at: %w (want RFC3339)", err)
			}
			if !when.After(time.Now()) {
				return operation.Spec{}, fmt.Errorf("at is in the past: %s", at)
			}
			specArgs["run_at"] = when.Format(time.RFC3339)
		}
		specArgs["prompt"] = prompt
		if name, _ := args["name"].(string); name != "" {
			specArgs["name"] = name
		}
	case "cancel":
		id, _ := args["id"].(string)
		if strings.TrimSpace(id) == "" {
			return operation.Spec{}, fmt.Errorf("id is required when cancelling")
		}
		specArgs["id"] = id
	case "list":
	default:
		return operation.Spec{}, fmt.Errorf("unknown action %q", action)
	}
	return operation.Spec{Type: "schedule", Args: specArgs}, nil
}

func (t *ScheduleTool) TranslateResult(op operation.Operation) string { return op.Output }

func (t *ScheduleTool) Run(spec operation.Spec) (string, error) {
	if t.SchedulerFile == "" {
		return "", fmt.Errorf("no scheduler is configured in this run")
	}
	store, err := scheduler.New(t.SchedulerFile)
	if err != nil {
		return "", err
	}
	action, _ := spec.Args["action"].(string)
	switch action {
	case "create":
		return t.create(store, spec)
	case "list":
		return t.list(store, spec)
	case "cancel":
		id, _ := spec.Args["id"].(string)
		removed, err := store.RemoveAuthorized(id, t.CreatorID, t.creatorIsOwner())
		if err != nil {
			return "", err
		}
		if !removed {
			return fmt.Sprintf("No job %s in this session.", id), nil
		}
		return fmt.Sprintf("Cancelled %s.", id), nil
	}
	return "", fmt.Errorf("unknown action %q", action)
}

func (t *ScheduleTool) create(store *scheduler.Store, spec operation.Spec) (string, error) {
	sessionID, _ := spec.Args["session_id"].(string)
	project, _ := spec.Args["workdir"].(string)
	prompt, _ := spec.Args["prompt"].(string)
	name, _ := spec.Args["name"].(string)
	if name == "" {
		name = "self-scheduled follow-up"
	}
	job := scheduler.Job{
		ID:          fmt.Sprintf("job_%d", time.Now().UnixNano()),
		Name:        name,
		Prompt:      prompt,
		SessionID:   sessionID,
		ChatID:      t.ChatID,
		CreatorID:   t.CreatorID,
		CreatorRole: t.creatorRole(),
		Scope:       t.Scope,
		Project:     project,
	}
	if raw, ok := spec.Args["interval"]; ok {
		if n, ok := raw.(int64); ok {
			job.Interval = time.Duration(n)
		} else if seconds, ok := raw.(float64); ok {
			job.Interval = time.Duration(seconds)
		}
	} else if at, _ := spec.Args["run_at"].(string); at != "" {
		when, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return "", err
		}
		job.RunAt = when
	}
	if err := store.Add(job); err != nil {
		return "", err
	}
	// Add takes the job by value and computes the next run on its copy, so
	// the stored record is the only source of the real fire time.
	stored, err := store.Get(job.ID)
	if err != nil {
		return "", err
	}
	when := "every " + stored.Interval.String()
	if stored.Interval == 0 {
		when = "once at " + stored.RunAt.Format(time.RFC3339)
	}
	return fmt.Sprintf("Scheduled %s (%s), %s, next run %s. It runs in this session and project; /schedule lists and removes it.", stored.ID, stored.Name, when, stored.NextRunAt.Format(time.RFC3339)), nil
}

func (t *ScheduleTool) list(store *scheduler.Store, spec operation.Spec) (string, error) {
	sessionID, _ := spec.Args["session_id"].(string)
	jobs, err := store.List()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, job := range jobs {
		if job.SessionID != sessionID || job.ChatID != t.ChatID {
			continue
		}
		if t.Scope != "" && job.Scope != "" && job.Scope != t.Scope {
			continue
		}
		if !t.creatorIsOwner() && !job.CanCancel(t.CreatorID, false) {
			continue
		}
		when := "every " + job.Interval.String()
		if job.Interval == 0 {
			when = "once at " + job.RunAt.Format(time.RFC3339)
		}
		fmt.Fprintf(&b, "%s  %s  %s  next %s  last %s", job.ID, job.Name, when, job.NextRunAt.Format(time.RFC3339), job.LastStatus)
		if job.LastError != "" {
			fmt.Fprintf(&b, " (%s)", job.LastError)
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "No scheduled jobs in this session.", nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// int64Arg reads a stamped numeric arg that may arrive as int64 or string.
func int64Arg(raw any) int64 {
	switch v := raw.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	return 0
}

func (t *ScheduleTool) creatorRole() string {
	if t.CreatorRole == "" {
		return "owner"
	}
	return t.CreatorRole
}

func (t *ScheduleTool) creatorIsOwner() bool { return t.creatorRole() == "owner" }
