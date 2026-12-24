package sessionstore

import (
	"reflect"

	"ceraa/harness/redact"
)

// Incremental redaction watermark.
//
// Save runs several times per tool step, and redacting the whole
// history on each one made persistence O(history) with regexes. The
// watermark records, per field, the exact value the last save in this
// process left behind after scrubbing, plus the literal generation it
// scrubbed under. A field whose current value still equals its mark
// under the same generation is already the bytes that were persisted,
// so scrubbing it again could only reproduce them; it is skipped.
//
// Correctness rules, in order:
//   - A changed literal generation invalidates every mark. A secret
//     registered after a field was scrubbed can be sitting in that
//     field, so the next save re-redacts everything.
//   - Any field whose value differs from its mark is re-redacted.
//     That covers appended entries (no mark), in-place edits, fold
//     rewrites that shift entries across indexes, and structured
//     args mutated through a shared map (marks hold a deep snapshot,
//     compared by value, not by map identity).
//   - A session loaded from disk has no watermark, so its first save
//     redacts in full: the record may predate a literal registration
//     or this watermark entirely.
//   - The watermark is keyed to the session id, so a struct copy that
//     became a different session never inherits marks.
type redactWatermark struct {
	sessionID string
	gen       uint64
	title     string
	messages  []messageRedactMark
	ops       []opRedactMark
	runs      []runRedactMark
	events    []string
	attempts  []attemptRedactMark
	external  []externalRedactMark
}

type messageRedactMark struct {
	content          string
	toolResult       string
	reasoning        string
	toolCallArgs     string
	hasToolCall      bool
	toolCallsArgs    []string
	compactionMemory string
	compactionRecent string
	hasCompaction    bool
}

type opRedactMark struct {
	args     map[string]any
	specArgs map[string]any
	output   string
	err      string
}

type runRedactMark struct {
	user string
	err  string
}

type attemptRedactMark struct {
	summary string
	uris    []string
}

type externalRedactMark struct {
	result map[string]any
	err    string
}

// redactForPersistence scrubs credential-shaped and registered secret
// values out of everything the record retains: message text, tool-call
// arguments, operation args and spec args (the translated command, file
// content and request body ride there), tool summaries inside those
// args, outputs, errors, compaction memories, attempt summaries and
// external-action results. Execution already ran on the raw values;
// the stored copy is history, and history must not become the place a
// credential outlives its store. Structured args are copied, never
// mutated in place, because the live spec shares the map. The secret
// and env_var/secrets/env_vars reference keys keep their values: they name stored
// secret, they are not one.
//
// Fields unchanged since the last save under the same literal
// generation skip the scrub; see the watermark rules above.
func redactForPersistence(sess *Session) {
	if sess == nil {
		return
	}
	gen := redact.Generation()
	old := sess.redactMark
	if old != nil && (old.sessionID != sess.ID || old.gen != gen) {
		old = nil
	}
	next := &redactWatermark{sessionID: sess.ID, gen: gen}
	// Mark counts are captured before the slices are truncated for
	// reuse below; len(old.messages) is zero from that point on.
	var oldMessages, oldOps, oldRuns, oldEvents, oldAttempts, oldExternal int
	if old != nil {
		oldMessages = len(old.messages)
		oldOps = len(old.ops)
		oldRuns = len(old.runs)
		oldEvents = len(old.events)
		oldAttempts = len(old.attempts)
		oldExternal = len(old.external)
		// Reuse the mark slices: each index is read before it is
		// rewritten, so in-place reuse cannot lose a mark early.
		next.messages = old.messages[:0]
		next.ops = old.ops[:0]
		next.runs = old.runs[:0]
		next.events = old.events[:0]
		next.attempts = old.attempts[:0]
		next.external = old.external[:0]
	}

	if old == nil || sess.Title != old.title {
		sess.Title = redact.SecretsInText(sess.Title)
	}
	next.title = sess.Title

	for i := range sess.Messages {
		m := &sess.Messages[i]
		var mark messageRedactMark
		marked := old != nil && i < oldMessages
		if marked {
			// Copy before next.messages[i] overwrites the slot.
			mark = old.messages[i]
		}
		m.Content = redactField(m.Content, mark.content, marked)
		m.ToolResult = redactField(m.ToolResult, mark.toolResult, marked)
		m.Reasoning = redactField(m.Reasoning, mark.reasoning, marked)
		nextMark := messageRedactMark{
			content:    m.Content,
			toolResult: m.ToolResult,
			reasoning:  m.Reasoning,
		}
		if m.ToolCall != nil {
			m.ToolCall.Args = redactArgsField(m.ToolCall.Args, mark.toolCallArgs, marked && mark.hasToolCall)
			nextMark.toolCallArgs = m.ToolCall.Args
			nextMark.hasToolCall = true
		}
		if len(m.ToolCalls) > 0 {
			args := mark.toolCallsArgs[:0]
			for j := range m.ToolCalls {
				markedArg := marked && j < len(mark.toolCallsArgs)
				var markedValue string
				if markedArg {
					markedValue = mark.toolCallsArgs[j]
				}
				m.ToolCalls[j].Args = redactArgsField(m.ToolCalls[j].Args, markedValue, markedArg)
				args = append(args, m.ToolCalls[j].Args)
			}
			nextMark.toolCallsArgs = args
		}
		if m.Compaction != nil {
			m.Compaction.Memory = redactField(m.Compaction.Memory, mark.compactionMemory, marked && mark.hasCompaction)
			m.Compaction.Recent = redactField(m.Compaction.Recent, mark.compactionRecent, marked && mark.hasCompaction)
			nextMark.compactionMemory = m.Compaction.Memory
			nextMark.compactionRecent = m.Compaction.Recent
			nextMark.hasCompaction = true
		}
		next.messages = append(next.messages, nextMark)
	}

	for i := range sess.Operations {
		op := &sess.Operations[i]
		var mark opRedactMark
		marked := old != nil && i < oldOps
		if marked {
			mark = old.ops[i]
		}
		var argsSnapshot, specSnapshot map[string]any
		op.Args, argsSnapshot = redactArgsMapField(op.Args, mark.args, marked)
		op.SpecArgs, specSnapshot = redactArgsMapField(op.SpecArgs, mark.specArgs, marked)
		op.Output = redactField(op.Output, mark.output, marked)
		op.Error = redactField(op.Error, mark.err, marked)
		next.ops = append(next.ops, opRedactMark{
			args:     argsSnapshot,
			specArgs: specSnapshot,
			output:   op.Output,
			err:      op.Error,
		})
	}

	for i := range sess.Runs {
		var mark runRedactMark
		marked := old != nil && i < oldRuns
		if marked {
			mark = old.runs[i]
		}
		sess.Runs[i].User = redactField(sess.Runs[i].User, mark.user, marked)
		sess.Runs[i].Error = redactField(sess.Runs[i].Error, mark.err, marked)
		next.runs = append(next.runs, runRedactMark{user: sess.Runs[i].User, err: sess.Runs[i].Error})
	}

	for i := range sess.RunEvents {
		marked := old != nil && i < oldEvents
		var markedValue string
		if marked {
			markedValue = old.events[i]
		}
		sess.RunEvents[i].Error = redactField(sess.RunEvents[i].Error, markedValue, marked)
		next.events = append(next.events, sess.RunEvents[i].Error)
	}

	for i := range sess.Attempts {
		var mark attemptRedactMark
		marked := old != nil && i < oldAttempts
		if marked {
			mark = old.attempts[i]
		}
		sess.Attempts[i].Summary = redactField(sess.Attempts[i].Summary, mark.summary, marked)
		nextMark := attemptRedactMark{summary: sess.Attempts[i].Summary}
		if len(sess.Attempts[i].Evidence) > 0 {
			uris := mark.uris[:0]
			for j := range sess.Attempts[i].Evidence {
				markedURI := marked && j < len(mark.uris)
				var markedValue string
				if markedURI {
					markedValue = mark.uris[j]
				}
				sess.Attempts[i].Evidence[j].URI = redactField(sess.Attempts[i].Evidence[j].URI, markedValue, markedURI)
				uris = append(uris, sess.Attempts[i].Evidence[j].URI)
			}
			nextMark.uris = uris
		}
		next.attempts = append(next.attempts, nextMark)
	}

	for i := range sess.ExternalActions {
		var mark externalRedactMark
		marked := old != nil && i < oldExternal
		if marked {
			mark = old.external[i]
		}
		var resultSnapshot map[string]any
		sess.ExternalActions[i].Result, resultSnapshot = redactArgsMapField(sess.ExternalActions[i].Result, mark.result, marked)
		sess.ExternalActions[i].Error = redactField(sess.ExternalActions[i].Error, mark.err, marked)
		next.external = append(next.external, externalRedactMark{
			result: resultSnapshot,
			err:    sess.ExternalActions[i].Error,
		})
	}

	sess.redactMark = next
}

func redactField(current, marked string, ok bool) string {
	if ok && current == marked {
		return current
	}
	return redact.SecretsInText(current)
}

func redactArgsField(current, marked string, ok bool) string {
	if ok && current == marked {
		return current
	}
	return redactArgsJSON(current)
}

// redactArgsMapField returns the map to persist and the snapshot to
// mark it with. An unchanged map keeps its old snapshot, so a repeat
// save pays the comparison walk and no copy.
func redactArgsMapField(current, snapshot map[string]any, ok bool) (map[string]any, map[string]any) {
	if ok && argsEqual(current, snapshot) {
		return current, snapshot
	}
	redacted := redactArgsMap(current)
	return redacted, snapshotArgs(redacted)
}

// snapshotArgs deep-copies the JSON-shaped values args carry, so a
// later in-place mutation through a shared map or slice is visible to
// argsEqual instead of silently matching its own mark.
func snapshotArgs(args map[string]any) map[string]any {
	if args == nil {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = snapshotValue(v)
	}
	return out
}

func snapshotValue(v any) any {
	switch value := v.(type) {
	case map[string]any:
		return snapshotArgs(value)
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = snapshotValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(value))
		for i, item := range value {
			out[i] = snapshotArgs(item)
		}
		return out
	case []string:
		return append([]string(nil), value...)
	case map[string]string:
		out := make(map[string]string, len(value))
		for k, item := range value {
			out[k] = item
		}
		return out
	default:
		return v
	}
}

func argsEqual(a, b map[string]any) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !valueEqual(av, bv) {
			return false
		}
	}
	return true
}

func valueEqual(a, b any) bool {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		return ok && argsEqual(av, bv)
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !valueEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case []map[string]any:
		bv, ok := b.([]map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !argsEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case []string:
		bv, ok := b.([]string)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if av[i] != bv[i] {
				return false
			}
		}
		return true
	case map[string]string:
		bv, ok := b.(map[string]string)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, item := range av {
			if bv[k] != item {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}
