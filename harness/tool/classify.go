package tool

import (
	"sort"
	"strings"
)

// PermissionPolicy is how the permission gate treats a tool before any
// argument shape is considered. The zero value is PermissionAsk, so a
// tool nobody classified asks instead of running ungated: the fail-open
// default is what let forget, goal, subagent, research and tg_react sit
// outside the gate with no deliberate decision recorded anywhere.
type PermissionPolicy int

const (
	// PermissionAsk prompts before every call.
	PermissionAsk PermissionPolicy = iota
	// PermissionNever never prompts. Only for tools whose worst case is
	// bounded and reversible, or whose children inherit the gate.
	PermissionNever
	// PermissionConditional prompts based on the argument shape; the
	// shape rules live in NeedsPermission beside this table.
	PermissionConditional
)

// Classification is the single declaration of what a tool is. Permission,
// plan mode, member restriction, summary injection, file-mutation
// indexing, read-only repeat safety and the Mini App tool board all
// derive from this table instead of keeping parallel name lists that
// drift at every rename (the edit merge renamed the tool and the member
// restriction list kept removing aliases, leaving members the write
// tool). Adding a tool means adding a row here; a test fails when a
// registered tool has none.
type Classification struct {
	// Mutating reports whether a call can change state anywhere.
	Mutating bool
	// ReadOnly reports whether repeating the call after an unknown
	// outcome is safe because it only observes.
	ReadOnly bool
	// MemberSafe reports whether a restricted group member keeps the
	// tool. Unsafe tools are removed from the member registry outright.
	MemberSafe bool
	// PlanSafe reports whether the tool may run in plan mode in every
	// shape. Tools with a read shape and a write shape (goal, schedule,
	// one, mcp_use) are false here and PlanModeAllowed admits only
	// their read shape.
	PlanSafe bool
	// SummaryRequired reports whether calls carry the injected summary
	// field. Silent and bespoke-rendered tools opt out.
	SummaryRequired bool
	// FileMutating reports whether the tool's whole purpose is changing
	// a file, so a completed call refreshes search indexes and counts
	// toward edit journals. Spec type names (edit_line, batch_edit_file)
	// classify too, because operation records carry spec types.
	FileMutating bool
	// Permission is the gate policy for the tool.
	Permission PermissionPolicy
}

// classifications is the table. Deliberate gate decisions for the tools
// the audit found ungated by omission:
//
//   - forget asks: retiring a memory is destructive and infrequent.
//   - goal never asks: it edits only the run's own plan, constantly,
//     and prompting on every plan update would make planning unusable.
//   - subagent and research never ask: children inherit the same
//     registry and gate, so the prompt belongs on the child's mutating
//     calls, not on delegation itself.
//   - tg_react never asks: one reversible reaction on the current chat.
var classifications = map[string]Classification{
	"bash": {
		Mutating: true, MemberSafe: true, SummaryRequired: true,
		Permission: PermissionConditional,
	},
	"read": {
		ReadOnly: true, MemberSafe: true, PlanSafe: true,
		SummaryRequired: true, Permission: PermissionConditional,
	},
	"write": {
		Mutating: true, SummaryRequired: true, FileMutating: true,
		Permission: PermissionAsk,
	},
	"edit": {
		Mutating: true, SummaryRequired: true, FileMutating: true,
		Permission: PermissionAsk,
	},
	// Spec type names the edit tool translates to; not registered tools,
	// but operation records and recorded sessions still name them.
	"edit_line": {
		Mutating: true, SummaryRequired: true, FileMutating: true,
		Permission: PermissionAsk,
	},
	"batch_edit_file": {
		Mutating: true, SummaryRequired: true, FileMutating: true,
		Permission: PermissionAsk,
	},
	"run_command_with_secret": {
		Mutating: true, SummaryRequired: true,
		Permission: PermissionConditional,
	},
	"list_secrets": {
		ReadOnly: true, SummaryRequired: true,
		Permission: PermissionNever,
	},
	"webfetch": {
		ReadOnly: true, MemberSafe: true, PlanSafe: true,
		SummaryRequired: true, Permission: PermissionNever,
	},
	"websearch": {
		ReadOnly: true, MemberSafe: true, PlanSafe: true,
		SummaryRequired: true, Permission: PermissionNever,
	},
	"one": {
		Mutating: true, SummaryRequired: true,
		Permission: PermissionConditional,
	},
	"subagent": {
		Mutating: true, MemberSafe: true, SummaryRequired: true,
		Permission: PermissionNever,
	},
	"research": {
		Mutating: true, MemberSafe: true, SummaryRequired: true,
		Permission: PermissionNever,
	},
	"question": {
		ReadOnly: true, PlanSafe: true,
		Permission: PermissionNever,
	},
	"goal": {
		Mutating: true, Permission: PermissionNever,
	},
	"recall": {
		ReadOnly: true, MemberSafe: true, PlanSafe: true,
		SummaryRequired: true, Permission: PermissionNever,
	},
	"forget": {
		Mutating: true, SummaryRequired: true,
		Permission: PermissionAsk,
	},
	"mcp_use": {
		Mutating: true, SummaryRequired: true,
		Permission: PermissionConditional,
	},
	// Telegram-registered tools. They are classified here, not in the
	// telegram package, so the Mini App board and the member registry
	// read the same rows the gate does.
	"schedule": {
		Mutating: true, SummaryRequired: true,
		Permission: PermissionConditional,
	},
	"send_media": {
		Mutating: true, SummaryRequired: true,
		Permission: PermissionAsk,
	},
	"tg_react": {
		Mutating: true, Permission: PermissionNever,
	},
}

// Classify returns the classification declared for a tool name. Direct
// config-mcp tools register as name.tool and are classified as a class:
// mutating until proven otherwise, never member-safe or plan-safe, and
// gated by the mcp risk shape rules. The boolean is false only for a
// name nobody classified, which every consumer must treat fail-closed.
func Classify(name string) (Classification, bool) {
	if c, ok := classifications[name]; ok {
		return c, true
	}
	if i := strings.Index(name, "."); i > 0 && i < len(name)-1 {
		return Classification{
			Mutating: true, SummaryRequired: true,
			Permission: PermissionConditional,
		}, true
	}
	return Classification{}, false
}

// ClassifiedNames lists every name with a declared row, for tests that
// pin the table against the registry.
func ClassifiedNames() []string {
	out := make([]string, 0, len(classifications))
	for name := range classifications {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ReadOnly reports whether running the named tool cannot change
// anything, so repeating it after an unknown outcome is safe. An
// unclassified tool is not read-only: the cautious answer.
func ReadOnly(name string) bool {
	c, ok := Classify(name)
	return ok && c.ReadOnly
}

// ReadOnlyNames lists the read-only tools, for a test that pins the set.
func ReadOnlyNames() []string {
	out := []string{}
	for name, c := range classifications {
		if c.ReadOnly {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// MemberSafe reports whether a restricted group member keeps the tool.
// Unclassified tools are removed from the member registry.
func MemberSafe(name string) bool {
	c, ok := Classify(name)
	return ok && c.MemberSafe
}

// SummaryRequired reports whether calls to the tool carry the injected
// summary field. Unclassified tools require one: a new tool renders in
// the activity feed like every other until it opts out here.
func SummaryRequired(name string) bool {
	c, ok := Classify(name)
	if !ok {
		return true
	}
	return c.SummaryRequired
}

// FileMutating reports whether a completed call of this tool or spec
// type changed a file.
func FileMutating(name string) bool {
	c, ok := Classify(name)
	return ok && c.FileMutating
}

// Grantable reports whether an always-allow grant recorded under the
// bare tool name can ever match a call: the tool must ask (or ask
// conditionally) and its PermissionKey must be the bare name. Toggling
// one or mcp_use on the Mini App board recorded a grant no call could
// match while reporting success; the board refuses those now.
func Grantable(name string) bool {
	c, ok := Classify(name)
	if !ok || c.Permission == PermissionNever {
		return false
	}
	return PermissionKey(name, nil) == name
}
