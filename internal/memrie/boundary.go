package memrie

import (
	"strings"

	"ceraa/internal/config"
)

// The Ceraa-side boundary check. The engine filters scope in SQL
// before ranking, but cutover must not trust that alone: version
// skew or an engine bug would otherwise become cross-scope
// disclosure with a blocker log line as the only trace. Every hit
// is re-checked here, by scope and status, before anything is
// injected or rendered, and a blocker verdict gates the engine
// block out entirely in favour of the old store.

// hitVisible reports whether a hit may reach a run in runScope.
// An unstamped scope reads as owner-private, the legacy rule, so a
// group run drops it and an owner run keeps it.
func hitVisible(runScope string, h Hit) bool {
	return config.PrivacyVisible(runScope, h.Scope)
}

// injectableStatus reports whether a status may enter an injected
// block. Active and undetermined (labelled, never settled) may;
// forgotten, superseded, and anything unrecognised may not. An
// unstamped status is unrecognised: the engine stamps every hit,
// so empty is version skew, not a legacy shape to wave through.
func injectableStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "active", "undetermined":
		return true
	}
	return false
}

// FilterInjectable drops every hit the run scope may not see or
// whose status must not be injected. It returns the kept hits and
// how many were dropped.
func FilterInjectable(hits []Hit, runScope string) ([]Hit, int) {
	kept := make([]Hit, 0, len(hits))
	dropped := 0
	for _, h := range hits {
		if !hitVisible(runScope, h) || !injectableStatus(h.Status) {
			dropped++
			continue
		}
		kept = append(kept, h)
	}
	return kept, dropped
}

// FilterRecall drops hits outside the run scope and forgotten hits
// from an explicit recall answer. Superseded hits stay, marked as
// retired in the rendering: opening one by search is a feature,
// injecting one as current fact is not. History answers pass
// keepForgotten so labelled forgotten claims remain readable as
// history, still scope-filtered.
func FilterRecall(hits []Hit, runScope string, keepForgotten bool) ([]Hit, int) {
	kept := make([]Hit, 0, len(hits))
	dropped := 0
	for _, h := range hits {
		status := strings.ToLower(strings.TrimSpace(h.Status))
		if !hitVisible(runScope, h) || (status == "forgotten" && !keepForgotten) {
			dropped++
			continue
		}
		kept = append(kept, h)
	}
	return kept, dropped
}

// gated reports whether a verdict blocks the engine block from
// injection. Classification used to feed instrumentation only; a
// blocker now returns the old block even in cutover mode.
func gated(v Verdict) bool { return v.Classification == ClassBlocker }
