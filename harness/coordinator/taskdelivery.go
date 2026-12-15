package coordinator

import (
	"context"
	"encoding/json"
	"time"

	"ceraa/harness/inbox"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// Background delegation is global: every surface runs children in the
// background and the model has no foreground option. Delivery therefore
// cannot be a per-surface afterthought. The coordinator owns the shared
// wiring: a task tool with no Deliver hook gets one that submits the
// report to this runner's session inbox, where handleInbox appends it as
// a synthetic turn at the next tool boundary. A surface with its own
// wake path (Telegram's supervisor, which also starts a run on an idle
// session) sets Deliver itself before constructing the runner and keeps
// it; this wiring only fills the gap, so a future surface inherits
// background delivery by default instead of silently refusing or, worse,
// running children synchronously.

// wireBackgroundDelivery fills TaskTool.Deliver when the surface left it
// unset, creating the session inbox when the surface provided none. It
// returns the possibly-updated config. signals, when non-nil, is pinged
// after each delivery so a waiting run knows a report is in flight to
// the inbox even before the inbox relay makes it readable.
func wireBackgroundDelivery(cfg RunnerConfig, store *sessionstore.Store, reg *tool.Registry, signals chan struct{}) RunnerConfig {
	if reg == nil {
		return cfg
	}
	entry, found := reg.Get("subagent")
	if !found {
		return cfg
	}
	taskTool, ok := entry.(*tool.TaskTool)
	if !ok || taskTool.Deliver != nil {
		return cfg
	}
	if cfg.Inbox == nil {
		in, err := inbox.New(context.Background(), nil, 0)
		if err != nil {
			return cfg
		}
		cfg.Inbox = in
	}
	runInbox := cfg.Inbox
	taskTool.Deliver = func(done tool.TaskCompletion) {
		report := inbox.TaskReport{TaskID: done.ID, Kind: done.Kind, State: done.State, Requests: done.Requests, Final: done.Final}
		// Record the outcome on the child before delivering it, the same
		// durable trace the Telegram bridge writes: a restart must not
		// report a finished child as interrupted.
		if store != nil {
			if child, loadErr := store.Load(done.ID); loadErr == nil && child.TaskState == "" {
				child.TaskState = done.State
				_ = store.Save(child)
			}
		}
		payload, err := json.Marshal(report)
		if err != nil {
			return
		}
		_ = runInbox.Submit(context.Background(), inbox.Submission{
			ID:       inbox.RequestID("task:" + done.ID),
			Kind:     inbox.KindTaskResult,
			Payload:  payload,
			Received: time.Now(),
		})
		if signals != nil {
			select {
			case signals <- struct{}{}:
			default:
			}
		}
	}
	return cfg
}

// taskTool returns the registry's subagent tool, or nil.
func (r *Runner) taskTool() *tool.TaskTool {
	if r.reg == nil {
		return nil
	}
	entry, found := r.reg.Get("subagent")
	if !found {
		return nil
	}
	taskTool, _ := entry.(*tool.TaskTool)
	return taskTool
}

// waitForTaskReports holds a finishing run open until every background
// child it spawned has delivered and the reports are appended to the
// session. Surfaces with an idle wake (Telegram) never set
// WaitForBackgroundTasks and never call this: their supervisor starts a
// fresh run on the report. Surfaces with no wake (one-shot CLI, the
// terminal) set it, because ending the turn, or the process, with a
// child still running would strand the report. The child still ran in
// the background the whole time; only the turn's ending waits.
func (r *Runner) waitForTaskReports(ctx context.Context, sess *sessionstore.Session) error {
	taskTool := r.taskTool()
	if taskTool == nil {
		return nil
	}
	expected, appended := 0, 0
	for {
		select {
		case <-r.taskSignals:
			expected++
			continue
		default:
		}
		n, err := r.handleInbox(ctx, sess)
		if err != nil {
			return err
		}
		appended += n
		if taskTool.InflightCount() == 0 && appended >= expected {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.taskSignals:
			expected++
		case <-time.After(25 * time.Millisecond):
		}
	}
}
