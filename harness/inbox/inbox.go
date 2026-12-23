// Package inbox guards a session against duplicate events.
// Each session gets one Inbox. External callers Submit() events with a stable
// ID; the inbox deduplicates by ID so retries or redeliveries from Telegram
// never cause double execution. Control events (stop, heartbeat, settings)
// use the same ID space so a steering message can interrupt mid-turn.
package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

type RequestID string

type Kind string

const (
	KindExternal Kind = "external"
	KindControl  Kind = "control"
	KindCrash    Kind = "crash"
	// KindSteer is a user prompt submitted into a run that is already live.
	// The runner reads it at the next tool boundary - after a tool result,
	// before the next call - and appends it to the conversation as a real
	// user message, so the model folds it into what it does next instead of
	// the surface queueing it behind the run.
	KindSteer Kind = "steer"
	// KindTaskResult is a background child's final report, delivered after the
	// tool call that started it already returned. It wakes an idle session and
	// is read at the next tool boundary otherwise.
	KindTaskResult Kind = "task_result"
)

// ControlMode is the verb inside a control event.
type ControlMode string

const (
	ModeStopWhenIdle   ControlMode = "when_idle"
	ModeStopHard       ControlMode = "hard"
	ModeHeartbeat      ControlMode = "heartbeat"
	ModeUpdateSettings ControlMode = "settings"
)

type Settings struct {
	ReasoningEffort llm.ReasonLevel `json:"reasoning,omitempty"`
}

type Control struct {
	Mode       ControlMode
	Reason     string
	Parameters Settings `json:"-"`
}

// Submission wraps an event that arrived via Submit().
type Submission struct {
	ID       RequestID
	Kind     Kind
	Payload  json.RawMessage
	Received time.Time
}

// TaskReport is a finished background child's outcome. One shape is shared by
// the producer, the runner and the dispatcher so the note they render cannot
// drift between them.
type TaskReport struct {
	TaskID   string                 `json:"task_id"`
	Kind     string                 `json:"kind"`
	State    sessionstore.TaskState `json:"state"`
	Requests int                    `json:"requests"`
	Final    string                 `json:"final"`
}

// Note is the synthetic turn the parent reads. It names the child, its kind and
// outcome, and wraps the report so it cannot be mistaken for the person's own
// words.
func (r TaskReport) Note() string {
	return fmt.Sprintf("[system note] Background work you started (%s) %s. Its report:\n%s", r.Kind, backgroundStateWords(string(r.State)), strings.TrimSpace(r.Final))
}

// Inbox is the per-session deduplicator.
type Inbox struct {
	ctx    context.Context
	cancel context.CancelCauseFunc

	enqueue chan Submission
	out     chan Submission

	seen    map[RequestID]struct{}
	mu      sync.RWMutex
	recent  []RequestID
	cap     int32
	seenIDs func() []RequestID
}

// New returns an Inbox. seenIDs seeds the dedup set (from session recovery).
func New(ctx context.Context, seenIDs []RequestID, capacity int32) (*Inbox, error) {
	if len(seenIDs) > 0 {
		// reject empty IDs early
		for _, id := range seenIDs {
			if id == "" {
				return nil, fmt.Errorf("seen input ID is empty")
			}
		}
	}
	if capacity <= 0 {
		capacity = 10000
	}
	ctx, cancel := context.WithCancelCause(ctx)
	in := &Inbox{
		ctx:     ctx,
		cancel:  cancel,
		enqueue: make(chan Submission),
		// out is buffered, so a submission relayed at the moment a run
		// finishes is not lost when the runner has stopped consuming: it
		// waits in the buffer until the owner drains it.
		out:  make(chan Submission, 32),
		seen: make(map[RequestID]struct{}, len(seenIDs)),
		cap:  capacity,
	}
	for _, id := range seenIDs {
		in.seen[id] = struct{}{}
	}
	go in.run()
	return in, nil
}

func (in *Inbox) Submit(ctx context.Context, sub Submission) error {
	if err := in.validate(sub); err != nil {
		return err
	}
	if sub.ID != "" {
		in.mu.Lock()
		if _, dup := in.seen[sub.ID]; dup {
			in.mu.Unlock()
			return nil // silent dedup
		}
		in.seen[sub.ID] = struct{}{}
		in.recent = append(in.recent, sub.ID)
		if int32(len(in.recent)) > in.cap {
			old := in.recent[0]
			in.recent = append(in.recent[:0], in.recent[1:]...)
			delete(in.seen, old)
		}
		in.mu.Unlock()
	}
	select {
	case in.enqueue <- sub:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-in.ctx.Done():
		return context.Cause(in.ctx)
	}
}

func (in *Inbox) validate(sub Submission) error {
	if sub.Kind != KindExternal && sub.Kind != KindControl && sub.Kind != KindCrash && sub.Kind != KindSteer && sub.Kind != KindTaskResult {
		return fmt.Errorf("input kind=%q unsupported", sub.Kind)
	}
	if sub.Kind == KindSteer {
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(sub.Payload, &payload); err != nil {
			return fmt.Errorf("decode steer: %w", err)
		}
		if strings.TrimSpace(payload.Text) == "" {
			return fmt.Errorf("steer text is empty")
		}
	}
	if sub.Kind == KindTaskResult {
		var payload struct {
			TaskID string `json:"task_id"`
			Final  string `json:"final"`
		}
		if err := json.Unmarshal(sub.Payload, &payload); err != nil {
			return fmt.Errorf("decode task result: %w", err)
		}
		if strings.TrimSpace(payload.TaskID) == "" {
			return fmt.Errorf("task result id is empty")
		}
		if strings.TrimSpace(payload.Final) == "" {
			return fmt.Errorf("task result report is empty")
		}
	}
	if sub.Kind == KindControl {
		var env struct {
			Mode       ControlMode     `json:"mode"`
			Reason     string          `json:"reason"`
			Parameters json.RawMessage `json:"parameters,omitempty"`
		}
		if err := json.Unmarshal(sub.Payload, &env); err != nil {
			return fmt.Errorf("decode control: %w", err)
		}
		switch env.Mode {
		case ModeStopHard, ModeStopWhenIdle:
			if len(env.Parameters) != 0 {
				return fmt.Errorf("control mode %q does not accept parameters", env.Mode)
			}
		case ModeHeartbeat:
			if env.Reason == "" {
				return fmt.Errorf("heartbeat reason is empty")
			}
		case ModeUpdateSettings:
			var s Settings
			if err := json.Unmarshal(env.Parameters, &s); err != nil {
				return fmt.Errorf("decode settings: %w", err)
			}
			if !s.ReasoningEffort.Valid() {
				return fmt.Errorf("unsupported reasoning effort %q", s.ReasoningEffort)
			}
		default:
			return fmt.Errorf("unsupported control mode %q", env.Mode)
		}
	}
	return nil
}

func (in *Inbox) Output() <-chan Submission {
	return in.out
}

// Drain takes every submission waiting in the inbox, oldest-ish first.
//
// The receives are two-value on purpose. run() closes out when the inbox's
// context is done, and a closed channel is always ready in a select: a
// one-value receive would hand back the zero Submission forever, and this
// loop would append zeros at CPU speed until the array ate the box (the
// 2026-11-21 06:04 balloon was exactly that, ~500k zero submissions and a
// ~252 MB spike at run end). On a closed channel the drain stops and returns
// what it has.
func (in *Inbox) Drain() []Submission {
	out := make([]Submission, 0, len(in.enqueue)+len(in.out))
	for {
		select {
		case s, ok := <-in.enqueue:
			if !ok {
				return out
			}
			out = append(out, s)
		case s, ok := <-in.out:
			if !ok {
				return out
			}
			out = append(out, s)
		default:
			return out
		}
	}
}

// run moves submissions from enqueue to out with basic ordering.
func (in *Inbox) run() {
	defer close(in.out)
	pending := make([]Submission, 0, 16)
	for {
		var out chan Submission
		var next Submission
		if len(pending) > 0 {
			out = in.out
			next = pending[0]
		}
		select {
		case sub := <-in.enqueue:
			pending = append(pending, sub)
		case out <- next:
			// Shift the queue correctly: after dropping the sent head, the
			// old code sliced again (pending[1:]) and silently discarded the
			// next submission, which lost steers whenever two were pending
			// at once (TestSteerConcurrent: 3 of 5 delivered).
			copy(pending, pending[1:])
			pending[len(pending)-1] = Submission{}
			pending = pending[:len(pending)-1]
		case <-in.ctx.Done():
			for _, sub := range pending {
				select {
				case in.out <- sub:
				default:
					return
				}
			}
			return
		}
	}
}

func (in *Inbox) SeenIDs() []RequestID {
	in.mu.RLock()
	defer in.mu.RUnlock()
	result := make([]RequestID, len(in.recent))
	copy(result, in.recent)
	return result
}

func (in *Inbox) Stop() {
	in.cancel(context.Canceled)
}

// backgroundStateWords turns a task state into plain words for the note
// the model reads.
func backgroundStateWords(state string) string {
	switch state {
	case "completed", "done", "finished":
		return "finished"
	case "failed", "error":
		return "failed"
	case "cancelled", "canceled", "stopped":
		return "was stopped"
	default:
		return state
	}
}
