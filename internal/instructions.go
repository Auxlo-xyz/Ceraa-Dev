package internal

import (
	"os"
	"path/filepath"
	"time"

	"ceraa/harness/instruction"
)

// InstructionRules returns the loader a RunnerConfig wants for the compiled
// project rules at root.
//
// Refresh-then-Snapshot rather than Snapshot alone, because a store's
// constructor reads nothing on purpose and Snapshot answers with the last good
// compile. A caller wiring only Snapshot would get an empty rule set forever on
// a project that has an AGENTS.md, which is the failure that looks like a
// project with no rules.
//
// The loader is called exactly once per run by the runner, so the refresh here is
// once per run too: an edit made mid-run is picked up by the next run rather than
// landing two revisions of the same rule in one transcript. That is the same
// boundary the memory sidekick uses for delivery it should not repeat.
//
// A proposer is optional. Without one the deterministic pass alone runs, which
// scopes every rule that names a real path and needs no model and no network at
// all - on this repo's own file that is 25 rules that previously could not be
// matched to anything. Adding one asks a model for the rest, and the filesystem
// still decides what survives.
func InstructionRules(root string, propose instruction.Proposer) func() instruction.Snapshot {
	store := instruction.NewStore(root, instruction.DefaultFile).WithProposer(propose)
	return func() instruction.Snapshot {
		store.Refresh()
		return store.Snapshot()
	}
}

// InstructionStale reports whether the file InstructionRules compiled from has
// changed since the caller last accepted a report. It stats root/AGENTS.md
// (mtime and size, the cheapest signal that says "recompile"); the file is
// missing only means nothing to recompile against, so it reads as unchanged.
//
// The closure primes its baseline on first call and re-baselines every time it
// reports a change, so a long run with several edits recompiles once per edit,
// not once per read. The runner calls it once per request through
// instructionSource.Snapshot, so the cost is one stat per step.
func InstructionStale(root string) func() bool {
	path := filepath.Join(root, instruction.DefaultFile)
	var primed bool
	var last time.Time
	var lastSize int64
	return func() bool {
		info, err := os.Stat(path)
		if err != nil {
			return false
		}
		if !primed {
			primed = true
			last, lastSize = info.ModTime(), info.Size()
			return false
		}
		if info.ModTime().Equal(last) && info.Size() == lastSize {
			return false
		}
		last, lastSize = info.ModTime(), info.Size()
		return true
	}
}
