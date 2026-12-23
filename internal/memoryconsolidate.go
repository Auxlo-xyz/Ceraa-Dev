package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/atomicfile"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/memrie"
	"ceraa/internal/provision"
)

// Background memory consolidation: the Muse-style maintenance pass.
// It regenerates bond.md (known-facts core plus detail index below the
// rendered slice) and people/group pages from claims and notes, and
// folds any legacy MEMORY.md into bond.md. When a note-learner model
// is configured it may rewrite bond prose; its output is validated
// (bounded, claim citations must exist, no markers) and any failure
// falls back to the deterministic projection. Manual text outside
// generated markers is preserved by the config layer either way.
//
// The job is input-hash gated: unchanged claims and notes cost one
// hash, not a model call, and identical output writes nothing, so the
// bond file (and therefore new sessions' cache prefix) only moves
// when memory actually changed.

// The rewrite prompt asks for background notes in plain sentences,
// not a dossier. Citations are kept in the file so the rewrite can
// be checked against the claim log, then stripped at render
// (config.CleanBondBodyForRender), so the model that reads the bond
// never sees them.
const bondConsolidatePrompt = `You write background notes about one person, in plain sentences, from the facts and topic summaries below.
Use Markdown sections: ## About them, ## What they prefer, ## Things to always respect, ## People, ## Goals and decisions, ## What has been coming up. Omit empty sections, and do not add a title.
Use only facts present in the input, and write them the way you would describe someone you know well, not as records. Keep every claim id citation in square brackets after its sentence, exactly as given: the citations are for checking and are removed before the notes are shown. When versions conflict, say plainly that it is not settled yet and give both versions in sentences. No preamble, no invented facts, under 4500 characters.`

var claimCitationRe = regexp.MustCompile(`\[clm_[0-9a-f]+\]`)

// ConsolidateMemoryBackground runs one maintenance pass. Safe to call
// on a timer; hash gating makes unchanged inputs cheap.
//
// Ownership follows CERAA_MEMORY_ENGINE (see memrie.RunConsolidation):
// off runs the old pass only; shadow runs the old pass, which solely
// owns bond.md, the detail index and the notes/pages tree, plus the
// engine pass, which writes only its database and cannot race the
// files; memrie runs the engine pass only and the old pass is
// disabled, so bond/index/pages are engine-owned and the old files
// stay frozen as the rollback. The engine leg runs in the background
// (provisioning may download the sidecar, and the idle sweep has
// folds to get to); passes never overlap, and a skipped pass is
// harmless because both sides are hash-gated and the next sweep
// retries.
func ConsolidateMemoryBackground(main llm.ProviderConfig) {
	switch memrie.ModeFromEnv() {
	case memrie.ModeOff:
		consolidateMemoryOld(main)
	case memrie.ModeShadow:
		consolidateMemoryOld(main)
		memrieConsolidationPass()
	default: // memrie: engine owns bond/index/pages, old pass disabled
		memrieConsolidationPass()
	}
}

var memrieConsolidationMu sync.Mutex

// memrieConsolidationPass is a seam for tests, which run the engine
// leg synchronously against a fake sidecar.
var memrieConsolidationPass = func() {
	if !memrieConsolidationMu.TryLock() {
		return
	}
	go func() {
		defer memrieConsolidationMu.Unlock()
		bin, _ := provision.EnsureMemrie()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		// oldPass is unreachable here: off and shadow already ran
		// it above, and memrie mode must never run it. Passing the
		// no-op keeps RunConsolidation the single routing table
		// without giving this goroutine a second old pass to race
		// the sweep's.
		memrie.RunConsolidation(ctx, bin, func() {})
	}()
}

// consolidateMemoryOld is the old-store maintenance pass described
// at the top of this file. It runs in off and shadow modes only.
func consolidateMemoryOld(main llm.ProviderConfig) {
	notesDir := config.NotesDir()
	claimsPath := config.ClaimsFile()
	bondPath := config.BondFile()

	input, claimIDs, _ := config.BondProseInput(claimsPath, notesDir)
	// Hash claims input plus note file stamps so note edits also
	// refresh the index and pages.
	// Hash the whole claim log, not just the owner bond input: a
	// group-only claim change must still refresh its group page.
	hashInput := input
	if raw, err := os.ReadFile(claimsPath); err == nil {
		hashInput += string(raw)
	}
	for _, d := range config.LoadNoteDocsFrom(notesDir) {
		hashInput += d.Slug + d.UpdatedAt.String() + d.About + d.Body
	}
	sum := sha256.Sum256([]byte(hashInput))
	hash := hex.EncodeToString(sum[:16])
	statePath := filepath.Join(notesDir, ".consolidation-state")
	_, legacyErr := os.Stat(filepath.Join(notesDir, "MEMORY.md"))
	legacyMemory := legacyErr == nil
	if raw, err := os.ReadFile(statePath); err == nil && strings.TrimSpace(string(raw)) == hash {
		if !legacyMemory {
			return
		}
		// Migration-only pass: memory inputs are unchanged, so keep the
		// existing rendered core byte-stable and just fold the legacy
		// index/manual text into bond.md. The state hash stays valid
		// after MEMORY.md is removed, so the next pass gates out.
		prose := config.ExistingBondProse(bondPath)
		if err := config.ConsolidateMemory(notesDir, claimsPath, bondPath, prose); err != nil {
			logger.Warn("memory consolidation: " + err.Error())
		}
		return
	}

	prose := ""
	if learnCfg, useLLM := noteLearnConfigFromENV(main); useLLM && strings.TrimSpace(input) != "" {
		hardIDs := hardRuleIDs(input)
		if proseRewriteDue(notesDir, claimIDs, len(input), time.Now()) {
			if rewritten, ok := rewriteBondProse(learnCfg, input, claimIDs, hardIDs); ok {
				prose = rewritten
				recordProseRewrite(notesDir, claimIDs, time.Now())
			} else {
				logger.Warn("memory consolidation: model prose rejected, deterministic fallback")
			}
		} else if existing := config.ExistingBondProse(bondPath); existing != "" && proseStillValid(existing, claimIDs, hardIDs) {
			// Not due: keep the last verified rewrite byte-stable.
			// Rewriting trivial churn would move new sessions' cache
			// prefix for no freshness gain; the deterministic core
			// and hot-delta overlay already carry new hard claims.
			prose = existing
		}
	}
	if err := config.ConsolidateMemory(notesDir, claimsPath, bondPath, prose); err != nil {
		logger.Warn("memory consolidation: " + err.Error())
		return
	}
	_ = os.MkdirAll(notesDir, 0o700)
	_ = atomicfile.Write(statePath, []byte(hash+"\n"), 0o600)
}

// hardRuleIDs extracts constraint claim ids from the prose input.
// Constraints are the hard rules a rewrite must never drop or soften.
func hardRuleIDs(input string) map[string]bool {
	ids := map[string]bool{}
	for _, line := range strings.Split(input, "\n") {
		if !strings.Contains(line, "(constraint)") {
			continue
		}
		if id := claimCitationRe.FindString(line); id != "" {
			ids[strings.Trim(id, "[]")] = true
		}
	}
	return ids
}

type proseRewriteState struct {
	ClaimIDs []string  `json:"claim_ids"`
	At       time.Time `json:"at"`
}

func proseRewriteStatePath(notesDir string) string {
	return filepath.Join(notesDir, ".bond-rewrite-state")
}

// proseRewriteDue gates the optional LLM rewrite: cold interval plus
// material churn or size. Consolidation itself runs on the idle
// sweep, so the cache is cold by construction; the interval stops
// back-to-back sweeps rewriting on every claim trickle, and churn
// stops trivial additions paying for prose polish. First rewrite is
// always due.
func proseRewriteDue(notesDir string, claimIDs map[string]bool, inputChars int, now time.Time) bool {
	raw, err := os.ReadFile(proseRewriteStatePath(notesDir))
	if err != nil {
		return true
	}
	var st proseRewriteState
	if json.Unmarshal(raw, &st) != nil {
		return true
	}
	if now.Sub(st.At) < time.Hour {
		return false
	}
	if inputChars > 4500 {
		return true
	}
	prev := make(map[string]bool, len(st.ClaimIDs))
	for _, id := range st.ClaimIDs {
		prev[id] = true
	}
	changed := 0
	for id := range claimIDs {
		if !prev[id] {
			changed++
		}
	}
	for id := range prev {
		if !claimIDs[id] {
			changed++
		}
	}
	base := len(prev)
	if base == 0 {
		return true
	}
	return float64(changed)/float64(base) >= 0.2
}

func recordProseRewrite(notesDir string, claimIDs map[string]bool, now time.Time) {
	ids := make([]string, 0, len(claimIDs))
	for id := range claimIDs {
		ids = append(ids, id)
	}
	raw, err := json.Marshal(proseRewriteState{ClaimIDs: ids, At: now.UTC()})
	if err != nil {
		return
	}
	_ = os.MkdirAll(notesDir, 0o700)
	_ = atomicfile.Write(proseRewriteStatePath(notesDir), raw, 0o600)
}

// proseStillValid reports whether an existing rewrite may be kept:
// every citation still names a live claim and every hard rule is
// still cited. A stale rewrite loses to deterministic projection.
func proseStillValid(prose string, claimIDs, hardIDs map[string]bool) bool {
	cited := map[string]bool{}
	for _, id := range claimCitationRe.FindAllString(prose, -1) {
		id = strings.Trim(id, "[]")
		if !claimIDs[id] {
			return false
		}
		cited[id] = true
	}
	for id := range hardIDs {
		if !cited[id] {
			return false
		}
	}
	return true
}

func rewriteBondProse(cfg llm.ProviderConfig, input string, claimIDs, hardIDs map[string]bool) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := llm.New(cfg)
	var out strings.Builder
	err := client.Stream(ctx, llm.StreamRequest{
		Messages: []llm.Item{
			{Kind: "text", Role: llm.RoleSystem, Text: bondConsolidatePrompt},
			{Kind: "text", Role: llm.RoleUser, Text: input},
		},
		MaxTokens: 1400,
	}, func(delta llm.ProviderResponse) {
		out.WriteString(delta.Content)
	})
	if err != nil {
		return "", false
	}
	prose := strings.TrimSpace(out.String())
	if prose == "" || len(prose) > 5000 {
		return "", false
	}
	if strings.Contains(prose, "ceraa:generated") || strings.Contains(prose, "</bond>") {
		return "", false
	}
	// Every citation must name a real input claim, and at least half
	// the input claims must survive the rewrite. A model that drops
	// or invents provenance loses to the deterministic projection.
	cited := map[string]bool{}
	for _, id := range claimCitationRe.FindAllString(prose, -1) {
		id = strings.Trim(id, "[]")
		if !claimIDs[id] {
			return "", false
		}
		cited[id] = true
	}
	if len(claimIDs) > 0 && len(cited)*2 < len(claimIDs) {
		return "", false
	}
	// Hard-rule coverage is absolute, not proportional: a rewrite
	// that drops one constraint loses even if it kept everything else.
	for id := range hardIDs {
		if !cited[id] {
			return "", false
		}
	}
	return prose, true
}
