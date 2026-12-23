package config

import (
	"ceraa/internal/envs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// bond.md is the one standing memory file: known user facts in the
// rendered core, then a detail index below that slice. Identity,
// preferences, and rules ride every owner turn under a hard cap.
// Topic, people, and group notes stay pull or matched under the notes
// directory, claims keep provenance and supersession, and compaction
// originals stay behind recall. The generated core is consolidated
// deterministically from active claims, never by asking a model to
// evaluate recommendations, so a 30B model receives the same core a
// frontier model does, only less of the matched tail.

const (
	bondGeneratedOpen    = "<!-- ceraa:generated-bond -->"
	bondGeneratedClose   = "<!-- /ceraa:generated-bond -->"
	memoryGeneratedOpen  = "<!-- ceraa:generated-memory -->"
	memoryGeneratedClose = "<!-- /ceraa:generated-memory -->"
	migratedMemoryOpen   = "<!-- ceraa:migrated-memory-manual -->"
	migratedMemoryClose  = "<!-- /ceraa:migrated-memory-manual -->"
	bondGeneratedCap     = 6000
)

// BondFile is the standing memory location: CERAA_BOND_FILE overrides,
// else bond.md beside the notes directory.
func BondFile() string {
	if f := strings.TrimSpace(envs.Raw("CERAA_BOND_FILE")); f != "" {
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
	switch ModelTier(strings.ToLower(strings.TrimSpace(envs.Raw("CERAA_MODEL_TIER")))) {
	case TierSmall, TierStandard, TierLarge:
		return ModelTier(strings.ToLower(strings.TrimSpace(envs.Raw("CERAA_MODEL_TIER"))))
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
	if _, stripped, ok := splitNoteFrontmatter(body); ok {
		body = strings.TrimSpace(stripped)
	}
	if body == "" {
		return ""
	}
	body = stripBondDetailSections(body)
	body = strings.ReplaceAll(body, "</bond>", "< /bond>")
	head := "<bond>\n" + BondHeader + "\n"
	const tail = "\n</bond>"
	if budgetChars <= 0 {
		budgetChars = BudgetsForTier(TierStandard).BondChars
	}
	room := budgetChars - len(head) - len(tail)
	if room <= 0 {
		return ""
	}
	if len(body) > room {
		body = capBondBody(body, room)
	}
	// Markers, the "# bond" heading, and claim citations stay in the
	// file for consolidation; the model reads background, not the
	// filing system. Cleaning after the cap keeps capBondBody's
	// manual-text reservation working on the marked file shape, and
	// cleaning only shrinks the body, so the budget still holds.
	body = CleanBondBodyForRender(body)
	if body == "" {
		return ""
	}
	return head + body + tail
}

// ConsolidateBondIfStale regenerates bond prose when the claim log is
// newer than bond.md. It is the deterministic fallback path; the
// background job (ConsolidateMemory) also refreshes the detail index
// inside bond.md and people/group pages, and may substitute validated
// model prose.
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
	return writeBondProjection(bondPath, resolveClaimsByPrivacy(claims), LoadNoteDocsFrom(NotesDir()), "")
}

// EnsureMemoryLayout scaffolds detail-note folders under the notes
// directory: topics, people, and groups. There is no MEMORY.md index
// file; the index lives inside bond.md below the rendered core slice.
// Existing files are never touched. Note matching already walks
// subdirectories, so files dropped there join the matched block with
// no further wiring.
func EnsureMemoryLayout(notesDir string) error {
	if strings.TrimSpace(notesDir) == "" {
		return nil
	}
	for _, sub := range []string{"topics", "people", "groups"} {
		if err := os.MkdirAll(filepath.Join(notesDir, sub), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// stripBondDetailSections removes the detail index and migrated legacy
// manual block from a bond body. RenderBond uses it so only the core
// slice reaches the cached prompt prefix; index churn below the slice
// cannot move that prefix.
func stripBondDetailSections(body string) string {
	body = removeMarkedSection(body, memoryGeneratedOpen, memoryGeneratedClose)
	body = removeMarkedSection(body, migratedMemoryOpen, migratedMemoryClose)
	return strings.TrimSpace(body)
}

func removeMarkedSection(body, open, close string) string {
	for {
		i := strings.Index(body, open)
		if i < 0 {
			return body
		}
		j := strings.Index(body[i:], close)
		if j < 0 {
			return strings.TrimSpace(body[:i])
		}
		end := i + j + len(close)
		body = strings.TrimSpace(body[:i] + "\n" + body[end:])
	}
}

func extractMarkedSection(body, open, close string) string {
	i := strings.Index(body, open)
	if i < 0 {
		return ""
	}
	rest := body[i:]
	j := strings.Index(rest, close)
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:j+len(close)])
}

func markedSectionBody(section, open, close string) string {
	section = strings.TrimSpace(section)
	section = strings.TrimPrefix(section, open)
	section = strings.TrimSuffix(section, close)
	return strings.TrimSpace(section)
}

// ExistingBondProse returns the generated core prose already in bond.md,
// or "" when there is none. Background consolidation uses it for a
// migration-only pass so folding a legacy MEMORY.md into bond.md does
// not churn the rendered core.
func ExistingBondProse(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	section := extractMarkedSection(string(raw), bondGeneratedOpen, bondGeneratedClose)
	return markedSectionBody(section, bondGeneratedOpen, bondGeneratedClose)
}

// capBondBody truncates whole lines while reserving a third of the
// budget for manual text outside the generated markers. Manual rules
// are operator-authored and must not be crowded out by generated prose
// on the small tier.
func capBondBody(body string, room int) string {
	capLines := func(text string, limit int) string {
		text = strings.TrimSpace(text)
		if len(text) <= limit {
			return text
		}
		cut := text[:limit]
		if i := strings.LastIndex(cut, "\n"); i > 0 {
			cut = cut[:i]
		}
		return strings.TrimSpace(cut)
	}
	i := strings.Index(body, bondGeneratedOpen)
	j := strings.Index(body, bondGeneratedClose)
	if i < 0 || j < i {
		return capLines(body, room)
	}
	generated := body[i : j+len(bondGeneratedClose)]
	manual := strings.TrimSpace(body[:i] + "\n" + body[j+len(bondGeneratedClose):])
	if manual == "" {
		return capLines(generated, room)
	}
	manualRoom := room / 3
	if len(manual) < manualRoom {
		manualRoom = len(manual)
	}
	gen := capLines(generated, room-manualRoom-1)
	man := capLines(manual, manualRoom)
	if man == "" {
		return gen
	}
	return gen + "\n" + man
}
