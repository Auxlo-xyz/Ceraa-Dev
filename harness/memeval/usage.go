package memeval

import (
	"encoding/json"
	"fmt"

	"ceraa/internal/config"
)

// Usage is the ledger record for one key: how many times the block injected
// it and how many times the model then opened it. It aliases the ranking's own
// type so an evaluation can never disagree with what the block did.
type Usage = config.MemoryUsage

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

// UsageWeight is the ranking multiplier for a key's history, by the same
// formula the matcher applies.
func UsageWeight(u Usage) float64 { return config.MemoryUsageWeight(u) }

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
