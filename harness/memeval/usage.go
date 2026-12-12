package memeval

import (
	"encoding/json"
	"fmt"
)

// Usage is what one related-memory key cost and earned: how many times it was
// injected into a block, and how many times the model then opened it.
//
// The ledger is written by the runtime (injection and recall/read opens) and
// read back by two consumers: the ranking, which demotes a key that keeps
// matching but is never opened, and this package, which scores it. Keeping the
// type here rather than in the storage layer is what lets both sides share one
// definition without the evaluator depending on anything.
type Usage struct {
	Injected int `json:"injected,omitempty"`
	Opened   int `json:"opened,omitempty"`
	// Last is the matcher turn the key was last touched, for pruning only.
	Last int `json:"last,omitempty"`
}

// UsageLedger is the on-disk shape: one map keyed the same way the block keys
// its entries (session/seq/entry for memories, open:session/entry for an open
// that named no injected key, note:path for notes).
type UsageLedger struct {
	Entries map[string]Usage `json:"entries"`
}

// ParseUsage reads a ledger file. An empty or malformed ledger is an error the
// caller can ignore; scoring without usage is the default, not a failure.
func ParseUsage(data []byte) (map[string]Usage, error) {
	var ledger UsageLedger
	if err := json.Unmarshal(data, &ledger); err != nil {
		return nil, fmt.Errorf("usage ledger: %w", err)
	}
	if ledger.Entries == nil {
		return map[string]Usage{}, nil
	}
	return ledger.Entries, nil
}

// UsageWeight is the ranking multiplier for a key's history: a key that was
// injected repeatedly and never opened is demoted, a key that was opened is
// left alone, and a key with little history is unjudged. The floor is
// deliberate - demotion reorders, it never hides a strong match.
func UsageWeight(u Usage) float64 {
	if u.Opened > 0 {
		return 1
	}
	switch {
	case u.Injected >= 3:
		return 0.5
	case u.Injected == 2:
		return 0.75
	}
	return 1
}

// Ignored counts the keys that were injected at least twice and never opened:
// the block's cost with no return, the number the ranking is trying to shrink.
func Ignored(usage map[string]Usage) int {
	n := 0
	for _, u := range usage {
		if u.Injected >= 2 && u.Opened == 0 {
			n++
		}
	}
	return n
}
