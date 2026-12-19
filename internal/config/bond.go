package config

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"ceraa/internal/atomicfile"
)

// bond.md is the standing core: identity, preferences, and rules that
// ride every owner turn under a hard cap, Muse MEMORY.md style but
// deliberately smaller. Everything else stays pull or matched: topic,
// people, and group notes under the notes directory, claims with
// provenance and supersession, compaction originals behind recall.
// The generated section is consolidated deterministically from active
// claims, never by asking a model to evaluate recommendations, so a
// 30B model receives the same core a frontier model does, only less
// of the matched tail.

const (
	bondGeneratedOpen  = "<!-- ceraa:generated-bond -->"
	bondGeneratedClose = "<!-- /ceraa:generated-bond -->"
	bondGeneratedCap   = 6000
)

// BondFile is the standing-core location: CERAA_BOND_FILE overrides,
// else bond.md beside the notes directory.
func BondFile() string {
	if f := strings.TrimSpace(os.Getenv("CERAA_BOND_FILE")); f != "" {
		return f
	}
	return filepath.Join(filepath.Dir(NotesDir()), "bond.md")
}

// ModelTier sizes the deterministic context snapshot. Small models
// fumble recommendation-style blocks, so they get capped core, delta,
// and top matches only; larger models get the fuller snapshot.
type ModelTier string

const (
	TierSmall    ModelTier = "small"
	TierStandard ModelTier = "standard"
	TierLarge    ModelTier = "large"
)

// TierBudgets caps every injected block in chars for one tier.
type TierBudgets struct {
	BondChars           int
	RelatedChars        int
	RecentCombinedChars int
	PackChars           int
	MaxClaims           int
	MaxNotes            int
	MaxMemories         int
}

func BudgetsForTier(tier ModelTier) TierBudgets {
	switch tier {
	case TierSmall:
		return TierBudgets{BondChars: 1400, RelatedChars: 1000, RecentCombinedChars: 1800, PackChars: 500, MaxClaims: 3, MaxNotes: 2, MaxMemories: 2}
	case TierLarge:
		return TierBudgets{BondChars: 4500, RelatedChars: 3200, RecentCombinedChars: 7000, PackChars: 2000, MaxClaims: 6, MaxNotes: 4, MaxMemories: 4}
	default:
		return TierBudgets{BondChars: 2600, RelatedChars: 1800, RecentCombinedChars: 4200, PackChars: 1200, MaxClaims: 4, MaxNotes: 2, MaxMemories: 3}
	}
}

var modelParamsRe = regexp.MustCompile(`(?i)(?:^|[^0-9])(\d+(?:\.\d+)?)\s*b(?:[^a-z]|$)`)

// TierForModel resolves the tier: CERAA_MODEL_TIER wins, then a
// parameter count in the model name (30b and under is small), then
// the context window. Unknown models are standard, never small by
// guess, because starving a capable model costs more than the cap
// saves.
func TierForModel(model string, contextLimit int) ModelTier {
	switch ModelTier(strings.ToLower(strings.TrimSpace(os.Getenv("CERAA_MODEL_TIER")))) {
	case TierSmall, TierStandard, TierLarge:
		return ModelTier(strings.ToLower(strings.TrimSpace(os.Getenv("CERAA_MODEL_TIER"))))
	}
	if m := modelParamsRe.FindStringSubmatch(model); m != nil {
		if n, err := strconv.ParseFloat(m[1], 64); err == nil {
			switch {
			case n <= 32:
				return TierSmall
			case n >= 100:
				return TierLarge
			default:
				return TierStandard
			}
		}
	}
	switch {
	case contextLimit > 0 && contextLimit <= 65536:
		return TierSmall
	case contextLimit >= 262144:
		return TierLarge
	default:
		return TierStandard
	}
}

// RenderBond returns the capped <bond> block, or "" when no bond
// exists yet. Truncation takes whole lines from the tail so a rule
// is never half-shown.
func RenderBond(path string, budgetChars int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	body := strings.TrimSpace(string(raw))
	if body == "" {
		return ""
	}
	body = strings.ReplaceAll(body, "</bond>", "< /bond>")
	const head = "<bond>\nStanding core about the user. Already selected; use it directly.\n"
	const tail = "\n</bond>"
	if budgetChars <= 0 {
		budgetChars = BudgetsForTier(TierStandard).BondChars
	}
	room := budgetChars - len(head) - len(tail)
	if room <= 0 {
		return ""
	}
	if len(body) > room {
		cut := body[:room]
		if i := strings.LastIndex(cut, "\n"); i > 0 {
			cut = cut[:i]
		}
		body = strings.TrimSpace(cut)
	}
	if body == "" {
		return ""
	}
	return head + body + tail
}

// ConsolidateBondIfStale regenerates the generated section when the
// claim log is newer than bond.md. Manual text outside the generated
// markers is preserved verbatim. Deterministic: active owner claims,
// conflict-resolved, trust then recency order, superseded excluded,
// each line carrying its claim id as provenance.
func ConsolidateBondIfStale(claimsPath, bondPath string) error {
	if claimsPath == "" || bondPath == "" {
		return nil
	}
	claimsInfo, err := os.Stat(claimsPath)
	if err != nil {
		return nil
	}
	if bondInfo, err := os.Stat(bondPath); err == nil && !claimsInfo.ModTime().After(bondInfo.ModTime()) {
		return nil
	}
	claims, err := ActiveClaims(claimsPath, "")
	if err != nil {
		return err
	}
	owner := claims[:0]
	for _, c := range claims {
		if NormalizePrivacy(c.Privacy) == PrivacyOwner {
			owner = append(owner, c)
		}
	}
	claims = resolveClaimConflicts(owner)
	sort.SliceStable(claims, func(i, j int) bool {
		if ClaimTrust(claims[i]) != ClaimTrust(claims[j]) {
			return ClaimTrust(claims[i]) > ClaimTrust(claims[j])
		}
		return claims[i].UpdatedAt.After(claims[j].UpdatedAt)
	})
	sections := []struct {
		title string
		types map[ClaimType]bool
	}{
		{"User", map[ClaimType]bool{ClaimProfile: true}},
		{"Preferences", map[ClaimType]bool{ClaimPreference: true}},
		{"Rules", map[ClaimType]bool{ClaimConstraint: true}},
		{"People", map[ClaimType]bool{ClaimPerson: true}},
		{"Goals and decisions", map[ClaimType]bool{ClaimGoal: true, ClaimDecision: true}},
	}
	var gen strings.Builder
	gen.WriteString(bondGeneratedOpen + "\n# bond\n")
	for _, sec := range sections {
		var lines []string
		for _, c := range claims {
			if !sec.types[c.Type] {
				continue
			}
			line := "- " + c.Text + " [" + c.ID + "]"
			if c.Undetermined {
				line = "- UNDETERMINED, conflicting versions, do not treat as settled: " + c.Text + " | also: " + strings.Join(c.Conflicts, " | ") + " [" + c.ID + "]"
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			continue
		}
		gen.WriteString("\n## " + sec.title + "\n")
		for _, line := range lines {
			if gen.Len()+len(line)+1 > bondGeneratedCap {
				break
			}
			gen.WriteString(line + "\n")
		}
	}
	gen.WriteString(bondGeneratedClose + "\n")

	existing := ""
	if raw, err := os.ReadFile(bondPath); err == nil {
		existing = string(raw)
	}
	var out string
	if i := strings.Index(existing, bondGeneratedOpen); i >= 0 {
		if j := strings.Index(existing[i:], bondGeneratedClose); j >= 0 {
			end := i + j + len(bondGeneratedClose)
			out = existing[:i] + strings.TrimSpace(gen.String()) + existing[end:]
		}
	}
	if out == "" {
		out = gen.String()
		if strings.TrimSpace(existing) != "" {
			out += "\n" + strings.TrimSpace(existing) + "\n"
		}
	}
	if out == existing {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(bondPath), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(bondPath, []byte(out), 0o600)
}

// EnsureMemoryLayout scaffolds the Muse-style file layout under
// the notes directory: MEMORY.md index plus topics, people, and
// groups folders. Existing files are never touched. Note matching
// already walks subdirectories, so files dropped there join the
// matched block with no further wiring.
func EnsureMemoryLayout(notesDir string) error {
	if strings.TrimSpace(notesDir) == "" {
		return nil
	}
	for _, sub := range []string{"topics", "people", "groups"} {
		if err := os.MkdirAll(filepath.Join(notesDir, sub), 0o700); err != nil {
			return err
		}
	}
	index := filepath.Join(notesDir, "MEMORY.md")
	if _, err := os.Stat(index); os.IsNotExist(err) {
		body := "# Memory\n\nStanding core lives in bond.md. Detail lives in topics/, people/, and groups/ notes, matched per message and readable on demand.\n"
		return atomicfile.Write(index, []byte(body), 0o600)
	}
	return nil
}
