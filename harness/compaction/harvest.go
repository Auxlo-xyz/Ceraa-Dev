package compaction

import (
	"strings"

	"ceraa/internal/config"
	"ceraa/internal/memrie"
)

// Session-authored memory harvest. The model that lived the session
// writes the durable rules, corrections, decisions, and preferences
// into the summary's Memory Harvest section, in the same
// pass that writes the summary, and this parser turns those bullets
// into typed claims deterministically. There is no second extractor
// model and no cue-word guessing over the transcript: the session
// knows what happened, and the harness only validates shape, caps,
// dedupe, supersession, and privacy scope before anything is stored.
// Harvest is how durable facts reach the claim store, the hot-delta
// overlay, and bond consolidation; there is no write tool.

const (
	// harvestHeading is the summary section the template requires and
	// this parser reads. One name, shared by both.
	harvestHeading = "Memory Harvest"
	// legacyHarvestHeading is the plain alternate name for the same
	// section. Stored summaries may carry either form, so the parser
	// reads both; only fresh memories are held to the template heading.
	legacyHarvestHeading = "Worth remembering long term"
	// maxHarvestClaims caps one fold's harvest. A summary that wants
	// more than eight durable facts is recording task state, not
	// standing memory, and the cap keeps a noisy fold from flooding
	// the store, the overlay, and bond.
	maxHarvestClaims = 8
	// minHarvestChars rejects stubs ("- rule: yes") that carry no fact.
	minHarvestChars = 8
)

// harvestClaim is one parsed bullet before the store gates.
type harvestClaim struct {
	typ        config.ClaimType
	text       string
	key        string
	correction bool
}

// harvestLabels maps the four bullet labels the template teaches to
// claim types. Rules and corrections are both constraints; the
// correction label additionally supersedes a same-key claim, because
// the session author wrote it knowing it replaces an earlier fact.
var harvestLabels = map[string]struct {
	typ        config.ClaimType
	correction bool
}{
	"rule":       {config.ClaimConstraint, false},
	"correction": {config.ClaimConstraint, true},
	"decision":   {config.ClaimDecision, false},
	"preference": {config.ClaimPreference, false},
}

// parseMemoryHarvest reads the Memory Harvest section of a
// summary. Anything that is not a labelled bullet is ignored: the
// section is machine-read, and prose the model added around the
// bullets must not become a durable fact by accident.
func parseMemoryHarvest(memory string) []harvestClaim {
	var out []harvestClaim
	seen := map[string]bool{}
	inSection := false
	for _, line := range strings.Split(memory, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			heading := strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
			inSection = strings.EqualFold(heading, harvestHeading) || strings.EqualFold(heading, legacyHarvestHeading)
			continue
		}
		if !inSection || len(out) >= maxHarvestClaims {
			continue
		}
		bullet := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trimmed, "-"), "*"))
		if bullet == trimmed {
			continue // not a bullet
		}
		// The key may ride before the colon ("correction [key: x]:")
		// or after it ("correction: [key: x] text"); extract it first,
		// because its own colon would otherwise split the label, and a
		// model that wrote the fact should not lose it to bracket
		// placement.
		key := ""
		if i := strings.Index(bullet, "[key:"); i >= 0 {
			end := strings.Index(bullet[i:], "]")
			if end < 0 {
				continue
			}
			key = strings.TrimSpace(bullet[i+len("[key:") : i+end])
			bullet = strings.TrimSpace(bullet[:i] + " " + bullet[i+end+1:])
		}
		label, rest, ok := strings.Cut(bullet, ":")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		spec, ok := harvestLabels[strings.ToLower(strings.TrimSpace(label))]
		if !ok {
			continue
		}
		text := strings.Join(strings.Fields(rest), " ")
		if len([]rune(text)) < minHarvestChars || strings.EqualFold(text, "none") {
			continue
		}
		dedupe := string(spec.typ) + "\x00" + strings.ToLower(text)
		if seen[dedupe] {
			continue
		}
		seen[dedupe] = true
		out = append(out, harvestClaim{typ: spec.typ, text: text, key: config.NormalizeClaimKey(key), correction: spec.correction})
	}
	return out
}

// HarvestMemoryClaims parses a summary's worth-remembering
// section and stores each bullet as a claim with compaction
// provenance, stamped with the folded session's privacy scope. It
// returns how many claims were newly written. Dedupe, text caps, and
// secret redaction live in AddClaim; this layer adds the harvest cap,
// the resurrection guard, and correction supersession.
func HarvestMemoryClaims(claimsPath, sessionID, privacy, memory string) (int, error) {
	return harvestMemoryClaims(claimsPath, sessionID, privacy, memory, "compaction", "")
}

// HarvestMemoryClaimsAs is HarvestMemoryClaims with the speaker
// named, for a caller that knows who stated the harvested facts.
// The author stamps both stores; it never widens the privacy
// scope, so a group claim stays group memory whoever authored it.
func HarvestMemoryClaimsAs(claimsPath, sessionID, privacy, memory, authorID string) (int, error) {
	return harvestMemoryClaims(claimsPath, sessionID, privacy, memory, "compaction", authorID)
}

// harvestMemoryClaims is HarvestMemoryClaims with the write path named,
// so an idle or session-close micro-harvest (microharvest.go) stores
// through the same parser and gates and differs only in provenance.
func harvestMemoryClaims(claimsPath, sessionID, privacy, memory, source, authorID string) (int, error) {
	proposals := parseMemoryHarvest(memory)
	if len(proposals) == 0 || strings.TrimSpace(claimsPath) == "" {
		return 0, nil
	}
	privacy = config.NormalizePrivacy(privacy)
	// Speaker attribution where known. Callers fold whole sessions,
	// and stored session messages carry no speaker stamp, so a
	// group fold usually cannot name one author for its bullets:
	// those claims stay unattributed rather than guessing. An
	// owner-scope session is the owner's own surface and stamps
	// "owner" (config.ClaimAuthor); a group claim never does.
	authorID = config.ClaimAuthor(privacy, authorID)
	existing, err := config.LoadClaims(claimsPath)
	if err != nil {
		return 0, err
	}
	written := 0
	for _, p := range proposals {
		claim := config.Claim{
			Type:       p.typ,
			Text:       p.text,
			Privacy:    privacy,
			SessionID:  sessionID,
			Source:     source,
			Confidence: "high",
			Key:        p.key,
			AuthorID:   authorID,
		}
		if p.correction && p.key != "" {
			// The session author marked this a correction of a keyed
			// fact: retire the newest active same-key claim in this
			// privacy scope in the same append, rather than leaving
			// equal-trust versions to read back undetermined.
			var newest *config.Claim
			for i := range existing {
				old := &existing[i]
				if old.Status != config.ClaimActive || config.NormalizeClaimKey(old.Key) != p.key ||
					config.NormalizePrivacy(old.Privacy) != privacy ||
					strings.EqualFold(strings.Join(strings.Fields(old.Text), " "), p.text) {
					continue
				}
				if newest == nil || old.UpdatedAt.After(newest.UpdatedAt) {
					newest = old
				}
			}
			if newest != nil {
				claim.Supersedes = newest.ID
			}
		}
		// A claim the owner forgot or a correction superseded must
		// not resurrect when a later summary carries the old bullet
		// forward.
		if config.ClaimRetired(claimsPath, claim) {
			continue
		}
		stored, isNew, err := config.AddClaim(claimsPath, claim)
		if err != nil {
			continue // one bad bullet never blocks the rest of the harvest
		}
		if isNew {
			written++
			existing = append(existing, stored)
		}
	}
	memrie.DualHarvest(sessionID, privacy, memory, written, authorID)
	return written, nil
}
