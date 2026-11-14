package llm

import (
	"strings"
	"sync"
	"time"
)

// The live model lists for the subscription providers.
//
// The baked lists in subscription.go are what the binary shipped with. A
// provider's own models endpoint is the current truth, and it drifts between
// releases: ids retire, new ones appear, names change. The modelrefresh package
// (internal/modelrefresh) polls those endpoints on a timer and hands what it
// finds to SetRefreshedModels; the pickers then read the live list through
// SubscriptionModels. A provider that cannot be read keeps its baked list, so a
// picker never shows less than what shipped.
type refreshedEntry struct {
	models []string
	at     time.Time
}

var (
	refreshedMu    sync.RWMutex
	refreshedLists = map[string]refreshedEntry{}
)

// SetRefreshedModels stores one provider's live-fetched model list and returns
// how many ids it kept.
//
// Empty and whitespace ids are dropped, duplicates are dropped
// case-insensitively, and upstream order is kept: the providers order their own
// catalogs meaningfully (Cline's free tier first, OpenCode's free tier first),
// and a picker that re-sorted would hide that. An empty cleaned list is refused
// and returns zero without touching the store, so a malformed response can never
// blank a picker. at is the read time, for diagnostics.
func SetRefreshedModels(subscription string, models []string, at time.Time) int {
	cleaned := make([]string, 0, len(models))
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		key := strings.ToLower(model)
		if seen[key] {
			continue
		}
		seen[key] = true
		cleaned = append(cleaned, model)
	}
	if len(cleaned) == 0 {
		return 0
	}
	refreshedMu.Lock()
	refreshedLists[subscription] = refreshedEntry{models: cleaned, at: at}
	refreshedMu.Unlock()
	return len(cleaned)
}

// RefreshedModels returns the live-fetched list for a subscription, with the
// time it was read. The bool is false when nothing has been fetched for it, and
// the caller then falls back to the baked list.
func RefreshedModels(subscription string) ([]string, time.Time, bool) {
	refreshedMu.RLock()
	entry, ok := refreshedLists[subscription]
	refreshedMu.RUnlock()
	if !ok {
		return nil, time.Time{}, false
	}
	return append([]string(nil), entry.models...), entry.at, true
}

// ClearRefreshedModels drops every live-fetched list, so pickers read the baked
// lists again. A logout or account switch calls it; tests use it to isolate.
func ClearRefreshedModels() {
	refreshedMu.Lock()
	refreshedLists = map[string]refreshedEntry{}
	refreshedMu.Unlock()
}
