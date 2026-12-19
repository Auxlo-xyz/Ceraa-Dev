package config

import (
	"sort"
	"strings"
	"time"
)

// Hot delta overlay: rule, correction, and constraint claims that
// landed after the session's bond snapshot. The standing core stays
// frozen in the cached prefix while the cache is warm; freshness rides
// a tiny uncached tail block instead, so a correction is visible next
// turn at zero prefix churn. Reconciliation is free: a fold, a new
// session, or a tier change refreshes the snapshot and the overlay
// clears because its claims are inside the core by then.
//
// Only hard claims ride the overlay: constraints from any source, and
// preferences the owner stated explicitly (remember). Ordinary facts
// wait for consolidation; putting everything here would rebuild the
// prefix cost in the tail.

func isHotClaim(c Claim) bool {
	if c.Type == ClaimConstraint {
		return true
	}
	return c.Type == ClaimPreference && strings.EqualFold(c.Source, "remember")
}

// HotDeltaCap sizes the overlay by tier, in chars and items. Above the
// cap the newest claims win and the rest wait for the next core
// refresh: an unbounded tail costs more per turn than the one-time
// prefix rewrite it exists to avoid.
func HotDeltaCap(tier ModelTier) (chars, items int) {
	switch tier {
	case TierSmall:
		return 1400, 6
	case TierLarge:
		return 2000, 8
	default:
		return 1600, 8
	}
}

// HotDeltaBlock renders claims visible to runScope, created or updated
// after since, not already shown in this session epoch. It returns the
// block and the claim ids it carries so the caller can mark them shown
// and never pay for the same correction twice. Privacy is resolved
// before conflict resolution, so a group claim can never surface in an
// owner overlay or suppress an owner claim.
func HotDeltaBlock(claimsPath, runScope string, since time.Time, shown map[string]bool, capChars, maxItems int) (string, []string) {
	if claimsPath == "" || since.IsZero() {
		return "", nil
	}
	claims, err := ActiveClaims(claimsPath, "")
	if err != nil {
		return "", nil
	}
	visible := claims[:0]
	for _, c := range claims {
		if PrivacyVisible(runScope, c.Privacy) {
			visible = append(visible, c)
		}
	}
	claims = resolveClaimConflicts(visible)
	var hot []Claim
	for _, c := range claims {
		if !isHotClaim(c) || shown[c.ID] {
			continue
		}
		if !c.UpdatedAt.After(since) {
			continue
		}
		hot = append(hot, c)
	}
	if len(hot) == 0 {
		return "", nil
	}
	sort.Slice(hot, func(i, j int) bool {
		if !hot[i].UpdatedAt.Equal(hot[j].UpdatedAt) {
			return hot[i].UpdatedAt.Before(hot[j].UpdatedAt)
		}
		return hot[i].ID < hot[j].ID
	})
	if maxItems > 0 && len(hot) > maxItems {
		hot = hot[len(hot)-maxItems:]
	}
	const head = "<hot-delta>\nNew rules and corrections since the standing core was frozen. These override older memory where they conflict.\n"
	const tail = "\n</hot-delta>"
	if capChars <= 0 {
		capChars, _ = HotDeltaCap(TierStandard)
	}
	var lines []string
	var ids []string
	used := len(head) + len(tail)
	// Newest first under the cap, rendered oldest first.
	for i := len(hot) - 1; i >= 0; i-- {
		line := "- " + hot[i].Text
		if hot[i].Undetermined {
			line += " (undetermined; versions: " + strings.Join(hot[i].Conflicts, " | ") + ")"
		}
		if used+len(line)+1 > capChars && len(lines) > 0 {
			continue
		}
		if used+len(line)+1 > capChars {
			line = line[:capChars-used-1]
		}
		lines = append([]string{line}, lines...)
		ids = append([]string{hot[i].ID}, ids...)
		used += len(line) + 1
	}
	if len(lines) == 0 {
		return "", nil
	}
	return head + strings.Join(lines, "\n") + tail, ids
}
