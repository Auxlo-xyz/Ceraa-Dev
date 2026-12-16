// Package supervisor is the front-end-neutral dispatcher for session work.
//
// One Supervisor holds, per session key, the run slot, the waiting events and
// the session-lifetime inbox. A front-end plugs in through Hooks: it decides
// what starting an event means and how a live run accepts a steer. Telegram,
// the CLI and the scheduler all share the same ordering rules this way, and a
// scheduled job waits behind a live run instead of racing it.
package supervisor

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"ceraa/harness/inbox"
)

// Class orders waiting work. Lower runs first.
type Class int

const (
	// Control is a stop or a settings change.
	Control Class = iota
	// Prompt is a person waiting.
	Prompt
	// TaskResult is a finished background child's report.
	TaskResult
	// Scheduled is a timer firing.
	Scheduled
)

// Event is one unit of work for a session.
type Event struct {
	Class    Class
	Text     string
	UpdateID int
	// Run, when set, executes instead of the front-end's default text run.
	// Scheduled jobs use it to keep their own session, project and output.
	Run func()
}

// Hooks is what only the front-end knows.
type Hooks struct {
	// Start runs one dispatched event. It is called on its own goroutine and
	// must call Finish when the run is over, or the slot stays taken.
	Start func(key string, ev Event)
	// Steer tries to ride text into a live run. False means the run cannot
	// take it and the text waits for the next slot.
	Steer func(key, text string) bool
}

// Supervisor serializes runs per session key.
type Supervisor struct {
	mu      sync.Mutex
	busy    map[string]bool
	pending map[string][]Event
	inboxes map[string]*inbox.Inbox
	ctxs    map[string]context.Context
	cancels map[string]context.CancelFunc
	hooks   Hooks
}

func New(hooks Hooks) *Supervisor {
	return &Supervisor{
		busy:    map[string]bool{},
		pending: map[string][]Event{},
		inboxes: map[string]*inbox.Inbox{},
		ctxs:    map[string]context.Context{},
		cancels: map[string]context.CancelFunc{},
		hooks:   hooks,
	}
}

// Inbox is the key's inbox, created once and kept across runs. The live run
// reads it while busy; the supervisor drains it while idle.
func (s *Supervisor) Inbox(key string) *inbox.Inbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in, ok := s.inboxes[key]; ok {
		return in
	}
	in, err := inbox.New(context.Background(), nil, 0)
	if err != nil {
		return nil
	}
	s.inboxes[key] = in
	return in
}

// WorkContext is the context background children derive from. It outlives any
// one run: only CancelWork or daemon shutdown cancels it.
func (s *Supervisor) WorkContext(key string) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx, ok := s.ctxs[key]; ok {
		return ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctxs[key] = ctx
	s.cancels[key] = cancel
	return ctx
}

// CancelWork stops live background children and arms a fresh context. Called
// on an explicit stop, never on run end.
func (s *Supervisor) CancelWork(key string) {
	s.mu.Lock()
	cancel := s.cancels[key]
	delete(s.ctxs, key)
	delete(s.cancels, key)
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Enqueue submits an interactive prompt. While a run is live it rides into
// that run when the front-end can steer it, else it waits.
func (s *Supervisor) Enqueue(key, text string, updateID int) {
	s.mu.Lock()
	if s.busy[key] {
		s.mu.Unlock()
		if s.hooks.Steer != nil && s.hooks.Steer(key, text) {
			return
		}
		s.mu.Lock()
		s.pending[key] = append(s.pending[key], Event{Class: Prompt, Text: text, UpdateID: updateID})
		s.mu.Unlock()
		return
	}
	s.busy[key] = true
	s.mu.Unlock()
	s.launch(key, Event{Class: Prompt, Text: text, UpdateID: updateID})
}

// EnqueueRun is Enqueue for a prompt that must run as itself, not as the
// key's default text run: a group topic prompt carries the session it was
// accepted for, and resolving that at execution time would let a later
// /new or topic switch move it. steer, when set, decides whether the text
// may ride the live run; nil means never steer, always queue.
func (s *Supervisor) EnqueueRun(key, text string, updateID int, run func(), steer func(string) bool) {
	s.mu.Lock()
	if s.busy[key] {
		s.mu.Unlock()
		if steer != nil && steer(text) {
			return
		}
		s.mu.Lock()
		s.pending[key] = append(s.pending[key], Event{Class: Prompt, Text: text, UpdateID: updateID, Run: run})
		s.mu.Unlock()
		return
	}
	s.busy[key] = true
	s.mu.Unlock()
	s.launch(key, Event{Class: Prompt, Text: text, UpdateID: updateID, Run: run})
}

// Requeue puts a prompt the run could not read back in line.
func (s *Supervisor) Requeue(key, text string) {
	s.mu.Lock()
	s.pending[key] = append(s.pending[key], Event{Class: Prompt, Text: text})
	next, ok := s.takeLocked(key)
	s.mu.Unlock()
	if ok {
		s.launch(key, next)
	}
}

// SubmitScheduled queues a timer's work behind anything interactive.
func (s *Supervisor) SubmitScheduled(key string, run func()) {
	s.mu.Lock()
	s.pending[key] = append(s.pending[key], Event{Class: Scheduled, Run: run})
	next, ok := s.takeLocked(key)
	s.mu.Unlock()
	if ok {
		s.launch(key, next)
	}
}

// SubmitTaskResult delivers a background child's report. A live run reads it
// at its next boundary; an idle session starts a run on it.
func (s *Supervisor) SubmitTaskResult(key string, report inbox.TaskReport) {
	s.mu.Lock()
	if s.busy[key] {
		in := s.inboxes[key]
		s.mu.Unlock()
		if in != nil {
			payload, err := json.Marshal(report)
			if err == nil {
				if err := in.Submit(context.Background(), inbox.Submission{
					ID:       inbox.RequestID("task:" + report.TaskID),
					Kind:     inbox.KindTaskResult,
					Payload:  payload,
					Received: time.Now(),
				}); err == nil {
					return
				}
			}
		}
		s.mu.Lock()
	}
	s.pending[key] = append(s.pending[key], Event{Class: TaskResult, Text: report.Note()})
	next, ok := s.takeLocked(key)
	s.mu.Unlock()
	if ok {
		s.launch(key, next)
	}
}

// Finish releases the key's slot after a run and starts the best waiting
// event. Leftover inbox events are drained first so nothing submitted in the
// run's last moments is stranded.
func (s *Supervisor) Finish(key string) {
	s.mu.Lock()
	s.drainInboxLocked(key)
	s.busy[key] = false
	next, ok := s.takeLocked(key)
	s.mu.Unlock()
	if ok {
		s.launch(key, next)
	}
}

// Clear forgets waiting work, used when there is nowhere to run it.
func (s *Supervisor) Clear(key string) {
	s.mu.Lock()
	delete(s.pending, key)
	s.busy[key] = false
	s.mu.Unlock()
}

// Queued counts waiting events across keys.
func (s *Supervisor) Queued() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, pending := range s.pending {
		n += len(pending)
	}
	return n
}

func (s *Supervisor) launch(key string, ev Event) {
	if s.hooks.Start != nil {
		go s.hooks.Start(key, ev)
	}
}

// takeLocked starts the best waiting event if the slot is free.
func (s *Supervisor) takeLocked(key string) (Event, bool) {
	if s.busy[key] {
		return Event{}, false
	}
	next, ok := s.popLocked(key)
	if ok {
		s.busy[key] = true
	}
	return next, ok
}

// drainInboxLocked moves anything the run did not read into the pending list.
// Best effort by nature: an event still in flight is not visible yet, which
// is why delivery also checks the busy slot.
func (s *Supervisor) drainInboxLocked(key string) {
	in := s.inboxes[key]
	if in == nil {
		return
	}
	for {
		select {
		case sub := <-in.Output():
			switch sub.Kind {
			case inbox.KindTaskResult:
				var report inbox.TaskReport
				if json.Unmarshal(sub.Payload, &report) == nil && report.Final != "" {
					s.pending[key] = append(s.pending[key], Event{Class: TaskResult, Text: report.Note()})
				}
			case inbox.KindSteer:
				var steer struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(sub.Payload, &steer) == nil && steer.Text != "" {
					s.pending[key] = append(s.pending[key], Event{Class: Prompt, Text: steer.Text})
				}
			}
		default:
			return
		}
	}
}

// popLocked takes the lowest-class event, oldest first within a class.
func (s *Supervisor) popLocked(key string) (Event, bool) {
	pending := s.pending[key]
	if len(pending) == 0 {
		return Event{}, false
	}
	best := 0
	for i := 1; i < len(pending); i++ {
		if pending[i].Class < pending[best].Class {
			best = i
		}
	}
	next := pending[best]
	s.pending[key] = append(pending[:best], pending[best+1:]...)
	if len(s.pending[key]) == 0 {
		delete(s.pending, key)
	}
	return next, true
}
