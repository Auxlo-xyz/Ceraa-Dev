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
	return "Schedule a follow-up in this session. Create one with prompt and either every or at, list them, or cancel one by id."
}

func (t *ScheduleTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"create", "list", "cancel"}},
			"name":   map[string]any{"type": "string"},
			"prompt": map[string]any{"type": "string"},
			"every":  map[string]any{"type": "string", "description": "Repeat every 30m or 2h; at least 1m."},
			"at":     map[string]any{"type": "string", "description": "One time, like 2026-12-23T18:00:00Z."},
			"id":     map[string]any{"type": "string"},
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
			return operation.Spec{}, fmt.Errorf("give prompt, the instruction for the follow-up")
		}
		every, _ := args["every"].(string)
		at, _ := args["at"].(string)
		if (every == "") == (at == "") {
			return operation.Spec{}, fmt.Errorf("give one of every, to repeat, or at, for one time")
		}
		if every != "" {
			d, err := time.ParseDuration(every)
			if err != nil {
				return operation.Spec{}, fmt.Errorf("every could not be read. Use a gap like 30m or 2h.")
			}
			if d < time.Minute {
				return operation.Spec{}, fmt.Errorf("every must be at least 1m; got %s", every)
			}
			specArgs["interval"] = int64(d)
		} else {
			when, err := time.Parse(time.RFC3339, at)
			if err != nil {
				return operation.Spec{}, fmt.Errorf("at could not be read. Use a time like 2026-12-23T18:00:00Z.")
			}
			if !when.After(time.Now()) {
				return operation.Spec{}, fmt.Errorf("that time is already past: %s", at)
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
			return operation.Spec{}, fmt.Errorf("give the id of the follow-up to cancel")
		}
		specArgs["id"] = id
	case "list":
	default:
		return operation.Spec{}, fmt.Errorf("action %q is not create, list, or cancel", action)
	}
	return operation.Spec{Type: "schedule", Args: specArgs}, nil
}

func (t *ScheduleTool) TranslateResult(op operation.Operation) string { return op.Output }

func (t *ScheduleTool) Run(spec operation.Spec) (string, error) {
	if t.SchedulerFile == "" {
		return "", fmt.Errorf("follow-ups are not available here")
	}
	store, err := scheduler.New(t.SchedulerFile)
	if err != nil {
		return "", fmt.Errorf("I cannot see my schedules right now, so that did not happen. Try again in a moment.")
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
			return fmt.Sprintf("There is no follow-up %s in this chat.", id), nil
		}
		return fmt.Sprintf("Cancelled follow-up %s. It will not run again.", id), nil
	}
	return "", fmt.Errorf("I do not know the action %q. Use create, list, or cancel.", action)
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
			return "", fmt.Errorf("run_at could not be read. Use a time like 2026-12-23T18:00:00Z.")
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
	return fmt.Sprintf("Set. I will do %q %s, next at %s. Its id is %s, and /schedule lists and removes it.", stored.Name, when, stored.NextRunAt.Format(time.RFC3339), stored.ID), nil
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
		fmt.Fprintf(&b, "%s: %s, %s. Next time: %s. Last result: %s.", job.ID, job.Name, when, job.NextRunAt.Format(time.RFC3339), plainScheduleStatus(string(job.LastStatus)))
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "No follow-ups are set in this chat.", nil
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

// plainScheduleStatus names the last result in plain words. The raw
// last error stays in the store and logs; it is not model or user text.
func plainScheduleStatus(status string) string {
	switch status {
	case "idle", "":
		return "not run yet"
	case "running":
		return "running now"
	case "succeeded", "success", "done":
		return "finished"
	case "failed", "error":
		return "did not finish last time"
	case "cancelled", "canceled", "skipped":
		return "was skipped last time"
	default:
		return "recorded as " + status
	}
}
