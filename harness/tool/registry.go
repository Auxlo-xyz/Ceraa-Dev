package tool

import (
	"ceraa/internal/envs"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"ceraa/harness/operation"
)

// Tool is a capability with a schema and translator.
type Tool interface {
	Name() string
	Description() string
	Schema() map[string]any
	Translate(args map[string]any) (operation.Spec, error)
	TranslateResult(op operation.Operation) string
}

// Runner is an optional interface tools can implement for direct execution.
type Runner interface {
	Run(spec operation.Spec) (string, error)
}

type SequentialTool interface {
	Sequential() bool
}

// SequentialQueueTool names the lane a sequential tool runs on.
//
// The default lane serialises a sequential tool against every other one, which
// is safe but coarse: it meant a batch holding one edit and one browser session
// ran them one after the other even though they share nothing. Naming a lane
// lets a batch carry an edit and a browser action at once, while two edits
// still never interleave.
//
// It is optional, and a tool that does not implement it behaves exactly as it
// did before this existed.
type SequentialQueueTool interface {
	SequentialQueue() string
}

type MutationKeyer interface {
	MutationKey(args map[string]any) string
}

// Registry holds available tools.
type Registry struct {
	tools map[string]Tool
	// hidden names tools that still execute but are not offered to the model.
	//
	// This exists for the tool a set of narrow ones replaced. Sessions recorded
	// before the split still contain calls to it, and those calls have to run
	// when the history is replayed, but showing the model both shapes teaches it
	// the shape that was the problem. Get resolves hidden tools, All includes
	// them for internal consumers, and only the catalogue the model reads leaves
	// them out.
	hidden map[string]bool
}

func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool), hidden: make(map[string]bool)}
}

func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) Register(t Tool) {
	// Registering is the only step a new tool needs for name resolution,
	// including garbled names: every call funnels through canonicalToolName
	// in harness/coordinator, which sanitizes before this lookup. Do not add
	// name handling here.
	r.tools[t.Name()] = t
	delete(r.hidden, t.Name())
}

// RegisterHidden makes a tool executable without offering it to the model.
func (r *Registry) RegisterHidden(t Tool) {
	r.tools[t.Name()] = t
	r.hidden[t.Name()] = true
}

// Remove drops a tool by name, reporting whether it was there.
//
// A child agent must not be able to delegate further, and a child tool set that
// still advertised the task tool would invite exactly that. Rebuilding a registry
// to exclude one tool is heavier than removing it, and the registry is not
// shared: a child builds its own.
func (r *Registry) Remove(name string) bool {
	if _, ok := r.tools[name]; !ok {
		return false
	}
	delete(r.tools, name)
	delete(r.hidden, name)
	return true
}

func (r *Registry) All() []Tool {
	out := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Offered is the catalogue the model is shown: every tool except the hidden
// ones. All is unchanged and still returns everything, because the script tool
// and the inventories walk it and have no reason to know a tool was ever hidden.
func (r *Registry) Offered() []Tool {
	all := r.All()
	if len(r.hidden) == 0 {
		return all
	}
	out := make([]Tool, 0, len(all))
	for _, t := range all {
		if !r.hidden[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

// Tool definitions are converted directly by the coordinator.
// BashTool - executes shell commands.
type BashTool struct{}

func (b *BashTool) Name() string { return "bash" }
func (b *BashTool) Description() string {
	return "Execute a bash command and return the combined stdout/stderr output. The shell remembers its working directory and exported variables between calls."
}
func (b *BashTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
			"timeout": map[string]any{"type": "integer", "description": "Timeout in seconds (default 900, max 3600)."},
		},
		"required": []string{"command"},
	}
}
func (b *BashTool) Translate(args map[string]any) (operation.Spec, error) {
	cmd, ok := args["command"].(string)
	if !ok || strings.ContainsRune(cmd, 0) {
		return operation.Spec{}, fmt.Errorf("invalid command")
	}
	return operation.Spec{
		Type: "shell",
		Args: map[string]any{
			"command": cmd,
			"timeout": args["timeout"],
		},
	}, nil
}
func (b *BashTool) TranslateResult(op operation.Operation) string {
	// A failed shell already comes back as a structured view in Output: the
	// exit code on its own line, then the captured output (shellFailureView).
	// Joining Error on top repeats the same status line, so fall back to it
	// only when there is no view to carry it.
	if op.Output != "" {
		return op.Output
	}
	return outputWithErrors(op)
}

// outputWithErrors joins a tool's output and error into one string, the
// shape every tool that keeps both fields returns.
func outputWithErrors(op operation.Operation) string {
	var parts []string
	if op.Output != "" {
		parts = append(parts, op.Output)
	}
	if op.Error != "" {
		parts = append(parts, "Error: "+op.Error)
	}
	return strings.Join(parts, "\n")
}

// ReadTool - reads files or lists directories.
type ReadTool struct{}

func (r *ReadTool) Name() string        { return "read" }
func (r *ReadTool) Description() string { return "Read file contents or list a directory's entries." }
func (r *ReadTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string", "description": "Absolute or relative path"},
			"offset": map[string]any{"type": "integer", "description": "First line to return, counting from 1."},
			"limit":  map[string]any{"type": "integer", "description": "How many lines to return from offset."},
		},
		"required": []string{"path"},
	}
}
func (r *ReadTool) Translate(args map[string]any) (operation.Spec, error) {
	p, ok := args["path"].(string)
	if !ok || p == "" {
		return operation.Spec{}, fmt.Errorf("path is required")
	}
	spec := map[string]any{"path": p}
	// Carried only when given, so a read without a range keeps the exact spec
	// shape it has always had and an older session replays unchanged.
	offset, hasOffset := positiveIntArg(args["offset"])
	limit, hasLimit := positiveIntArg(args["limit"])
	if hasOffset {
		spec["offset"] = offset
	}
	if hasLimit {
		spec["limit"] = limit
	}
	// A limit with no offset is a read of the first N lines, which is a
	// reasonable thing to ask for. Naming it in the spec is what makes the
	// operation able to tell it from a whole-file read.
	return operation.Spec{Type: "read", Args: spec}, nil
}

// positiveIntArg narrows a JSON-decoded number to a positive int, treating
// anything else as absent.
//
// A zero or negative offset would otherwise become a slice bound that reads
// nothing or panics, and passing one through is worse than ignoring it.
func positiveIntArg(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		if n := int(typed); n > 0 && float64(n) == typed {
			return n, true
		}
	case int:
		if typed > 0 {
			return typed, true
		}
	}
	return 0, false
}
func (r *ReadTool) TranslateResult(op operation.Operation) string {
	return op.Output
}

// WriteTool - writes/overwrites files.
type WriteTool struct{}

func (w *WriteTool) Name() string { return "write" }
func (w *WriteTool) Description() string {
	return "Create, overwrite or append a single file at the given path."
}
func (w *WriteTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string"},
			"content": map[string]any{"type": "string", "description": "File contents"},
			"mode":    map[string]any{"type": "string", "enum": []string{"replace", "append"}, "description": "replace (default) overwrites; append adds to the end."},
		},
		"required": []string{"path", "content"},
	}
}
func (w *WriteTool) Translate(args map[string]any) (operation.Spec, error) {
	p, _ := args["path"].(string)
	c, _ := args["content"].(string)
	if p == "" {
		return operation.Spec{}, fmt.Errorf("path is required")
	}
	spec := map[string]any{"path": p, "content": c}
	if mode, _ := args["mode"].(string); mode != "" {
		spec["mode"] = mode
	}
	return operation.Spec{Type: "write", Args: spec}, nil
}
func (w *WriteTool) TranslateResult(op operation.Operation) string {
	return "written"
}
func (w *WriteTool) Sequential() bool { return true }

func (w *WriteTool) SequentialQueue() string { return "file" }
func (w *WriteTool) MutationKey(args map[string]any) string {
	path, _ := args["path"].(string)
	return path
}

// DeleteFileTool - removes one file through the edit layer.
//
// It exists so a whole-file removal stays inside the tools that capture a
// rollback snapshot, instead of being the one mutation that has to go through
// bash.
type DeleteFileTool struct{}

func (d *DeleteFileTool) Name() string { return "delete_file" }
func (d *DeleteFileTool) Description() string {
	return "Delete one file at the given path."
}
func (d *DeleteFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
		"required": []string{"path"},
	}
}
func (d *DeleteFileTool) Translate(args map[string]any) (operation.Spec, error) {
	p, _ := args["path"].(string)
	if p == "" {
		return operation.Spec{}, fmt.Errorf("path is required")
	}
	return operation.Spec{Type: "delete_file", Args: map[string]any{"path": p}}, nil
}
func (d *DeleteFileTool) TranslateResult(op operation.Operation) string {
	if op.Output != "" {
		return op.Output
	}
	return "deleted"
}
func (d *DeleteFileTool) Sequential() bool        { return true }
func (d *DeleteFileTool) SequentialQueue() string { return "file" }
func (d *DeleteFileTool) MutationKey(args map[string]any) string {
	path, _ := args["path"].(string)
	return path
}

// batchEditRecordSchema is one edit record: a replacement, a replace-all, or a
// range between two anchors. Types only: the definition is resent every turn,
// so a property description costs more than it teaches.
func batchEditRecordSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"old_text":    map[string]any{"type": "string"},
			"new_text":    map[string]any{"type": "string"},
			"occurrence":  map[string]any{"type": "integer"},
			"replace_all": map[string]any{"type": "boolean"},
			"start":       map[string]any{"type": "string"},
			"end":         map[string]any{"type": "string"},
		},
	}
}

type EditTool struct{}

func (e *EditTool) Name() string { return "edit_line" }

// Description states the failure modes, because a tool that fails silently is
// worse than one that is missing: the model believes it edited a file that is
// unchanged. Both failures here are deterministic and the model can correct
// itself from the message.
//
// The failure modes are stated because a tool that fails silently is worse than
// one that is missing: the model believes it edited a file that is unchanged.
// Both are deterministic and the model can correct itself from the message.
//
// Which of this and batch_edit_file to reach for is guidance, and guidance
// belongs in the prompt's toolrules rather than in a description — a description
// is the tool's contract, and a rule about when to prefer it over a sibling is
// the prompt's job. TestDescriptionsCarryNoUsageGuidance enforces that split.
func (e *EditTool) Description() string {
	return "Replace one exact region in a file. The region may span multiple lines. " +
		"The match must be unique unless occurrence, 1-based, picks a repeat."
}
func (e *EditTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string"},
			"old_text":    map[string]any{"type": "string", "description": "Exact region to replace"},
			"new_text":    map[string]any{"type": "string", "description": "Replacement text"},
			"occurrence":  map[string]any{"type": "integer", "description": "1-based match index, optional"},
			"replace_all": map[string]any{"type": "boolean", "description": "Replace every occurrence"},
		},
		"required": []string{"path", "old_text", "new_text"},
	}
}
func (e *EditTool) Translate(args map[string]any) (operation.Spec, error) {
	p, _ := args["path"].(string)
	oldText, _ := args["old_text"].(string)
	newText, _ := args["new_text"].(string)
	if p == "" || oldText == "" {
		return operation.Spec{}, fmt.Errorf("path and non-empty old_text are required")
	}
	spec := map[string]any{"path": p, "old_text": oldText, "new_text": newText}
	// Carried only when given, so a spec written before this field keeps its
	// original shape and an older session replays unchanged.
	if n := occurrenceFromAny(args["occurrence"]); n > 0 {
		spec["occurrence"] = n
	}
	if all, _ := args["replace_all"].(bool); all {
		spec["replace_all"] = true
	}
	return operation.Spec{Type: "edit_line", Args: spec}, nil
}
func (e *EditTool) TranslateResult(op operation.Operation) string { return "edited" }
func (e *EditTool) Sequential() bool                              { return true }
func (e *EditTool) SequentialQueue() string                       { return "file" }
func (e *EditTool) MutationKey(args map[string]any) string {
	path, _ := args["path"].(string)
	return path
}

// BatchEditFileTool applies several changes to one file as a single operation.
//
// It exists because edit_line cannot express a change set: making five separate
// edits costs five round trips and five chances to half-apply, and a model that
// gives up halfway leaves a file in a state neither it nor the user asked for.
// Everything or nothing.
type BatchEditFileTool struct{}

func (b *BatchEditFileTool) Name() string { return "batch_edit_file" }
func (b *BatchEditFileTool) Description() string {
	return "Apply region replacements atomically: one file via path+edits, or several via files; any failure writes nothing. apply:false validates only. Edits: old_text/new_text, replace_all, or start/end anchors."
}
func (b *BatchEditFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":  map[string]any{"type": "string"},
			"apply": map[string]any{"type": "boolean"},
			"files": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":  map[string]any{"type": "string"},
						"edits": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
					},
				},
			},
			"edits": map[string]any{
				"type":        "array",
				"description": "in order, atomic",
				"items":       batchEditRecordSchema(),
			},
		},
		"oneOf": []any{
			map[string]any{"required": []string{"path", "edits"}},
			map[string]any{"required": []string{"files"}},
		},
	}
}

func (b *BatchEditFileTool) Translate(args map[string]any) (operation.Spec, error) {
	rawFiles, hasFiles := args["files"]
	if hasFiles {
		// An empty files array is not a request for a multi-file batch; it is
		// what a model emits alongside path when it means the single-file
		// shape. Treating the key as present made the exclusivity check reject
		// the call it was actually trying to make.
		if entries, ok := rawFiles.([]any); ok && len(entries) == 0 {
			hasFiles = false
		}
	}
	if hasFiles && args["path"] != nil {
		return operation.Spec{}, errors.New(`files and path are mutually exclusive; send {"path":"file","edits":[...]} or {"files":[{"path":"file","edits":[...]}]}`)
	}
	if hasFiles {
		entries, ok := rawFiles.([]any)
		if !ok || len(entries) == 0 {
			return operation.Spec{}, errors.New("files must be a non-empty array of {path, edits} objects")
		}
		files := make([]map[string]any, 0, len(entries))
		for i, entry := range entries {
			call, ok := entry.(map[string]any)
			if !ok {
				return operation.Spec{}, fmt.Errorf("files[%d] is not an object with path and edits", i)
			}
			p, _ := call["path"].(string)
			if p == "" {
				return operation.Spec{}, fmt.Errorf("files[%d] has no path", i)
			}
			edits, err := translateBatchEdits(call["edits"], fmt.Sprintf("files[%d]", i))
			if err != nil {
				return operation.Spec{}, err
			}
			files = append(files, map[string]any{"path": p, "edits": edits})
		}
		return operation.Spec{Type: "batch_edit_file", Args: batchSpecArgs(map[string]any{"files": files}, args)}, nil
	}
	path, _ := args["path"].(string)
	if path == "" {
		return operation.Spec{}, errors.New("path is required")
	}
	edits, err := translateBatchEdits(args["edits"], "edits")
	if err != nil {
		return operation.Spec{}, err
	}
	return operation.Spec{Type: "batch_edit_file", Args: batchSpecArgs(map[string]any{"path": path, "edits": edits}, args)}, nil
}

// batchSpecArgs carries apply only when it was explicitly false: a default call
// keeps the exact spec shape it has always had, so older sessions replay
// unchanged, and the executor's default stays "write".
func batchSpecArgs(spec, args map[string]any) map[string]any {
	if v, ok := args["apply"].(bool); ok && !v {
		spec["apply"] = false
	}
	return spec
}

// translateBatchEdits normalises one file's edit list; the label names where a
// malformed entry lives, which in a multi-file batch is not always "edits".
func translateBatchEdits(raw any, label string) ([]map[string]any, error) {
	rawEdits, _ := raw.([]any)
	if len(rawEdits) == 0 {
		return nil, fmt.Errorf("%s is required and must not be empty", label)
	}
	edits := make([]map[string]any, 0, len(rawEdits))
	for i, entry := range rawEdits {
		pair, ok := entry.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s edit %d is not an object", label, i)
		}
		oldText, _ := pair["old_text"].(string)
		newText, _ := pair["new_text"].(string)
		start, _ := pair["start"].(string)
		end, _ := pair["end"].(string)
		if start != "" && end == "" {
			return nil, fmt.Errorf("%s edit %d has a start anchor without an end anchor", label, i+1)
		}
		if start != "" && oldText != "" {
			return nil, fmt.Errorf("%s edit %d has both old_text and start/end anchors; send one", label, i+1)
		}
		if start == "" && oldText == "" {
			return nil, fmt.Errorf("%s edit %d has neither old_text nor start/end anchors", label, i+1)
		}
		normalized := map[string]any{"new_text": newText}
		if start != "" {
			normalized["start"] = start
			normalized["end"] = end
		} else {
			normalized["old_text"] = oldText
		}
		if n := occurrenceFromAny(pair["occurrence"]); n > 0 {
			normalized["occurrence"] = n
		}
		if all, _ := pair["replace_all"].(bool); all {
			normalized["replace_all"] = true
		}
		edits = append(edits, normalized)
	}
	return edits, nil
}

func (b *BatchEditFileTool) TranslateResult(op operation.Operation) string { return "edited" }
func (b *BatchEditFileTool) Sequential() bool                              { return true }
func (b *BatchEditFileTool) SequentialQueue() string                       { return "file" }
func (b *BatchEditFileTool) MutationKey(args map[string]any) string {
	path, _ := args["path"].(string)
	return path
}

// occurrenceFromAny narrows a JSON-decoded occurrence to a positive int, treating
// anything else as absent.
//
// A zero, a negative or a non-number is not a request for a particular match, and
// forwarding one would quietly turn "old_text must be unique" into a replacement
// of whichever match happened to sit at that position.
func occurrenceFromAny(value any) int {
	switch typed := value.(type) {
	case float64:
		if n := int(typed); n > 0 {
			return n
		}
	case int:
		if typed > 0 {
			return typed
		}
	}
	return 0
}

// registerMcpTools lands one mcp companion's tool set. A deferred tool
// registers hidden: it still executes under its registry name (a recorded
// session that called it keeps running), but Offered, the catalogue the
// model reads, leaves it out. Only deferred tools hide; eager entries ride
// in the catalogue as builtins always have.
func registerMcpTools(r *Registry, tools []Tool) {
	for _, t := range tools {
		if d, ok := t.(interface{ Deferred() bool }); ok && d.Deferred() {
			r.RegisterHidden(t)
			continue
		}
		r.Register(t)
	}
}

// DefaultRegistry returns a registry with all built-in tools.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.Register(&BashTool{})
	r.Register(&ReadTool{})
	r.Register(&WriteTool{})
	r.Register(&DeleteFileTool{})
	r.Register(&EditTool{})
	r.Register(&BatchEditFileTool{})
	r.Register(&RunCommandWithSecretTool{})
	r.Register(&ListSecretsTool{})

	r.Register(&WebFetchTool{})
	// One is the connector layer over the user's connected apps: one tool for
	// every Gmail, Slack, Notion or HubSpot action, with the provider
	// credentials and the grant on One's side.
	r.Register(&OneTool{})
	// The retired tool faces are dropped from the registry outright. The
	// security and recon set lives in the Anomis CLI and reaches Ceraa as an
	// opt-in config mcp through the loader below (deferred, behind the
	// single mcp face), the browser moved to the standalone ocellus CLI,
	// and todowrite's plan argument moved into update_goal.
	// A recorded session that still calls one of those names fails fast with
	// "unknown tool" instead of resolving against a dead shape.
	// Registered without a factory and attached later by whoever knows how to build a
	// runner: the tool layer cannot import the coordinator, which imports this one.
	r.Register(NewTaskTool())
	r.Register(NewResearchTool())
	r.Register(&QuestionTool{})
	r.Register(&CreateGoalTool{})
	r.Register(&GetGoalTool{})
	r.Register(&UpdateGoalTool{})
	// Read-only recovery for what compaction summarized away: the archive is
	// pulled like a fetched page, never injected, so listing it beside the
	// goals it resembles is honest about what it is.
	r.Register(&RecallMemoryTool{})
	r.Register(&RememberTool{})

	// WebSearch with config from env
	provider := envs.Get("WEBSEARCH_PROVIDER")
	apiKey := os.Getenv("EXA_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	r.Register(NewWebSearchTool(apiKey, provider))

	// Third-party mcps from mcps.yaml: the same spawn-and-register
	// loop pointed at operator-supplied servers, behind the trust gate,
	// with their tools namespaced as name.tool.
	registerMcpTools(r, McpTools())

	// The deferred-catalogue faces: the two stable tools the model drives
	// deferred mcp tools through. Their schemas are tiny and constant, so
	// the tools array they join never changes shape mid-session no matter
	// what happens to the mcp roster behind them.
	for _, t := range McpFaceTools() {
		r.Register(t)
	}

	return r
}

// DefaultRegistryForUser returns the per-user registry. It once gated the
// skill proposer behind wording in the user's message; with the skill tools
// removed it is a plain alias, kept so front-ends can keep threading a
// per-user factory.
func DefaultRegistryForUser(user string) *Registry {
	return DefaultRegistry()
}

// ResolvePath returns the absolute path, following symlinks.
func ResolvePath(p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.Join(cwd, p), nil
}

// ResolvePathFrom resolves a path against an explicit base directory, falling
// back to the process working directory.
//
// A relative path from a model means "relative to where my commands run", and a
// shell tool runs in the session's workdir, which is often not the process
// working directory. Resolving against the process directory instead makes a
// file the model just created look missing, while the very same relative path
// worked moments earlier through bash.
func ResolvePathFrom(base, p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	root := strings.TrimSpace(base)
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		root = cwd
	}
	return filepath.Join(root, p), nil
}

// sanitizedEnv drops GODEBUG from the inherited environment, via the shared
// envs helper.
func sanitizedEnv() []string {
	return envs.Sanitized()
}

// RunBash executes a command for fallback cases.
func RunBash(command, workDir string, timeoutSec int) (string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	// Script on stdin, not argv: the process list is world-readable.
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader("{\n" + command + "\n} </dev/null\n")
	cmd.Env = sanitizedEnv()
	if workDir != "" {
		cmd.Dir = workDir
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
