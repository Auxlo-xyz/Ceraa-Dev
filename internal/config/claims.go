package config

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/harness/redact"
	"ceraa/internal/atomicfile"
	"ceraa/internal/sessiontombstone"
)

// The claim store: durable personal facts as typed records, matched per
// turn and never standing in context. Storage is an append-only JSONL log
// beside the notes directory, the same substrate family as the note files
// and the compaction archive: no new database, every write is one line,
// and the current state is the fold of the log by claim id. A correction
// appends a new claim and a superseded copy of the old one, so history is
// auditable and nothing is rewritten in place.
//
// Delivery is matching only. Claims join the related-memory block through
// the same lexical evidence gate as compacted memories (see MatchClaims),
// as a pointer plus a short snippet under the block caps. Precision over
// recall: a miss costs one recall call, a false positive costs context on
// every turn it rides.

type ClaimType string

const (
	ClaimProfile    ClaimType = "profile"
	ClaimPreference ClaimType = "preference"
	ClaimConstraint ClaimType = "constraint"
	ClaimGoal       ClaimType = "goal"
	ClaimDecision   ClaimType = "decision"
	ClaimPerson     ClaimType = "person"
)

// ClaimTypeFromName validates an extractor or tool supplied type. An
// invented type is discarded rather than written, the same rule the old
// memory log writer applied.
func ClaimTypeFromName(name string) (ClaimType, bool) {
	switch ClaimType(strings.ToLower(strings.TrimSpace(name))) {
	case ClaimProfile, ClaimPreference, ClaimConstraint, ClaimGoal, ClaimDecision, ClaimPerson:
		return ClaimType(strings.ToLower(strings.TrimSpace(name))), true
	}
	return "", false
}

type ClaimStatus string

const (
	ClaimActive     ClaimStatus = "active"
	ClaimSuperseded ClaimStatus = "superseded"
	ClaimForgotten  ClaimStatus = "forgotten"
)

// Claim is one durable fact. Text is the fact in one sentence. Scope is
// the topic scope: "global", "project:<slug>", or "person:<name>".
// Privacy is the privacy scope (see privacy.go): who may see the claim.
// Empty is legacy and reads as owner-private. Source names the write
// path: "remember", "compaction", "extractor", or "goal-close".
type Claim struct {
	ID        string    `json:"id"`
	Type      ClaimType `json:"type"`
	Text      string    `json:"text"`
	Scope     string    `json:"scope,omitempty"`
	Privacy   string    `json:"privacy,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	// SessionIDs is every session that contributed this claim. SessionID
	// stays as the first contributor for older readers; cascade delete
	// removes a claim only when no contributor remains.
	SessionIDs []string    `json:"session_ids,omitempty"`
	Source     string      `json:"source,omitempty"`
	Confidence string      `json:"confidence,omitempty"` // high, medium; low never reaches the store
	Triggers   []string    `json:"triggers,omitempty"`
	Entities   []string    `json:"entities,omitempty"`
	Supersedes string      `json:"supersedes,omitempty"`
	Status     ClaimStatus `json:"status"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

const (
	claimTextMax    = 480
	claimTriggerMax = 12
)

// ClaimsFile is the claim log location: CERAA_CLAIMS_FILE overrides, else
// claims.jsonl beside the notes directory so one data root holds both.
func ClaimsFile() string {
	if f := strings.TrimSpace(os.Getenv("CERAA_CLAIMS_FILE")); f != "" {
		return f
	}
	return filepath.Join(filepath.Dir(NotesDir()), "claims.jsonl")
}

var claimsMu sync.Mutex

// claimID derives a stable id from type, scope, and normalized text, so a
// duplicate write lands on the same record instead of a second copy.
func claimID(c Claim) string {
	// Privacy joins the identity only outside owner scope, so legacy
	// owner claims keep their ids and the same fact stated in a group
	// is a separate record that cannot dedupe against, or retire, the
	// owner's copy.
	privacy := NormalizePrivacy(c.Privacy)
	if privacy == PrivacyOwner {
		privacy = ""
	}
	sum := sha256.Sum256([]byte(string(c.Type) + "\x00" + c.Scope + "\x00" + privacy + "\x00" + normalizeClaimText(c.Text)))
	return "clm_" + hex.EncodeToString(sum[:8])
}

func normalizeClaimText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// ClaimSessions returns every session that contributed the claim.
func ClaimSessions(c Claim) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range append([]string{c.SessionID}, c.SessionIDs...) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func withClaimSessions(c Claim, sessions []string) Claim {
	c.SessionIDs = sessions
	if len(sessions) > 0 {
		c.SessionID = sessions[0]
	} else {
		c.SessionID = ""
		c.SessionIDs = nil
	}
	return c
}

// LoadClaims folds the log at path into current state, newest version of
// each id wins. A missing file is an empty store, not an error.
func LoadClaims(path string) ([]Claim, error) {
	claimsMu.Lock()
	defer claimsMu.Unlock()
	return loadClaimsLocked(path)
}

func loadClaimsLocked(path string) ([]Claim, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	byID := map[string]Claim{}
	var order []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c Claim
		if json.Unmarshal([]byte(line), &c) != nil || c.ID == "" {
			continue // one torn line must not lose the store
		}
		if _, seen := byID[c.ID]; !seen {
			order = append(order, c.ID)
		}
		byID[c.ID] = c
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make([]Claim, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func appendClaimsLocked(path string, claims []Claim) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, c := range claims {
		if err := enc.Encode(c); err != nil {
			return err
		}
	}
	return f.Sync()
}

// AddClaim validates and appends one claim. It returns the stored claim
// and whether it was new: an active duplicate (same type, scope, and
// normalized text) is a no-op returning the existing record. When
// Supersedes names an active claim, that claim is retired in the same
// append. Low confidence is refused: a weak guess written to a durable
// store becomes a permanent false fact.
func AddClaim(path string, c Claim) (Claim, bool, error) {
	// A learned claim is durable plaintext matched into future turns:
	// a credential copied into one must not be stored or resurfaced.
	c.Text = redact.SecretsInText(strings.Join(strings.Fields(strings.TrimSpace(c.Text)), " "))
	for i := range c.Triggers {
		c.Triggers[i] = redact.SecretsInText(c.Triggers[i])
	}
	if c.Text == "" {
		return Claim{}, false, fmt.Errorf("claim text is empty")
	}
	if len([]rune(c.Text)) > claimTextMax {
		return Claim{}, false, fmt.Errorf("claim text over %d chars; state one fact in one sentence", claimTextMax)
	}
	if _, ok := ClaimTypeFromName(string(c.Type)); !ok {
		return Claim{}, false, fmt.Errorf("unknown claim type %q", c.Type)
	}
	c.Confidence = strings.ToLower(strings.TrimSpace(c.Confidence))
	if c.Confidence == "low" {
		return Claim{}, false, fmt.Errorf("low confidence claims are not stored")
	}
	if c.Confidence == "" {
		c.Confidence = "high"
	}
	if c.Scope == "" {
		c.Scope = "global"
	}
	c.Privacy = NormalizePrivacy(c.Privacy)
	if len(c.Triggers) > claimTriggerMax {
		c.Triggers = c.Triggers[:claimTriggerMax]
	}
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	c.Status = ClaimActive
	c.ID = claimID(c)

	if sessiontombstone.Is(sessiontombstone.Path(filepath.Dir(path)), c.SessionID) {
		return Claim{}, false, fmt.Errorf("session %s was deleted; its claims are not recorded", c.SessionID)
	}
	c = withClaimSessions(c, ClaimSessions(c))
	claimsMu.Lock()
	defer claimsMu.Unlock()
	existing, err := loadClaimsLocked(path)
	if err != nil {
		return Claim{}, false, err
	}
	byID := map[string]Claim{}
	for _, e := range existing {
		byID[e.ID] = e
		if e.ID == c.ID && e.Status == ClaimActive {
			// A duplicate from another session adds provenance, so
			// deleting the first session cannot erase a fact the
			// second also contributed.
			sessions := ClaimSessions(e)
			known := map[string]bool{}
			for _, id := range sessions {
				known[id] = true
			}
			added := false
			for _, id := range ClaimSessions(c) {
				if !known[id] {
					sessions = append(sessions, id)
					added = true
				}
			}
			if !added {
				return e, false, nil
			}
			e = withClaimSessions(e, sessions)
			e.UpdatedAt = now
			if err := appendClaimsLocked(path, []Claim{e}); err != nil {
				return Claim{}, false, err
			}
			return e, false, nil
		}
	}
	if c.Supersedes != "" && c.Supersedes != c.ID {
		if old, ok := byID[c.Supersedes]; ok && NormalizePrivacy(old.Privacy) != c.Privacy {
			return Claim{}, false, fmt.Errorf("claim %s is outside this privacy scope", c.Supersedes)
		}
	}
	writes := []Claim{c}
	if c.Supersedes != "" && c.Supersedes != c.ID {
		if old, ok := byID[c.Supersedes]; ok && old.Status == ClaimActive {
			old.Status = ClaimSuperseded
			old.UpdatedAt = now
			writes = append(writes, old)
		}
	}
	if err := appendClaimsLocked(path, writes); err != nil {
		return Claim{}, false, err
	}
	return c, true, nil
}

// ForgetClaim retires one active claim by id, or by exact normalized text
// match when idOrText is not an id. Returns the retired claim. It is the
// owner-scope form; ForgetClaimScoped enforces a run's privacy scope.
func ForgetClaim(path, idOrText string) (Claim, error) {
	return ForgetClaimScoped(path, idOrText, PrivacyOwner)
}

// ForgetClaimScoped is ForgetClaim bounded to claims the run may write:
// a group run can retire its own group's claims and nothing else, and a
// claim outside the scope reads as absent rather than confirming it
// exists.
func ForgetClaimScoped(path, idOrText, runScope string) (Claim, error) {
	claimsMu.Lock()
	defer claimsMu.Unlock()
	existing, err := loadClaimsLocked(path)
	if err != nil {
		return Claim{}, err
	}
	want := normalizeClaimText(idOrText)
	for _, c := range existing {
		if c.Status != ClaimActive || !PrivacyWritable(runScope, c.Privacy) {
			continue
		}
		if c.ID == idOrText || normalizeClaimText(c.Text) == want {
			c.Status = ClaimForgotten
			c.UpdatedAt = time.Now().UTC()
			if err := appendClaimsLocked(path, []Claim{c}); err != nil {
				return Claim{}, err
			}
			return c, nil
		}
	}
	return Claim{}, fmt.Errorf("no active claim matches %q", idOrText)
}

// ActiveClaims returns only active claims, optionally filtered by scope
// prefix. Superseded and forgotten claims never match or surface.
func ActiveClaims(path, scopePrefix string) ([]Claim, error) {
	all, err := LoadClaims(path)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, c := range all {
		if c.Status != ClaimActive {
			continue
		}
		if scopePrefix != "" && !strings.HasPrefix(c.Scope, scopePrefix) && c.Scope != "global" {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// ClaimMatch is one scored claim for the related-memory block.
type ClaimMatch struct {
	Claim   Claim
	Score   float64
	Topic   string
	Terms   []string
	Snippet string
}

const maxClaimMatches = 2

// MatchClaims scores active claims through the same lexical evidence gate
// as compacted memories by offering each claim as a memory document: the
// claim text is the high-weight field, type, scope, triggers, and entities
// are the low-weight field. The gate, caps, snippet, and usage demotion
// are inherited, not reimplemented. Project-scoped claims only surface in
// their workspace; person and global claims surface anywhere they match.
func MatchClaims(path string, q MemoryQuery) []ClaimMatch {
	claims, err := ActiveClaims(path, "")
	if err != nil || len(claims) == 0 {
		return nil
	}
	byID := map[string]Claim{}
	docs := make([]MemoryDoc, 0, len(claims))
	for _, c := range claims {
		if !PrivacyVisible(q.PrivacyScope, c.Privacy) {
			continue
		}
		if strings.HasPrefix(c.Scope, "project:") {
			slug := strings.TrimPrefix(c.Scope, "project:")
			if q.WorkDir == "" || NoteSlug(q.WorkDir, "") != slug {
				continue
			}
		}
		byID[c.ID] = c
		low := strings.Join(append([]string{string(c.Type), c.Scope}, append(c.Triggers, c.Entities...)...), " ")
		docs = append(docs, MemoryDoc{
			SessionID: "claim:" + c.ID,
			At:        c.UpdatedAt,
			Memory:    c.Text,
			Discarded: low,
		})
	}
	if len(docs) == 0 {
		return nil
	}
	matches := BuildMemoryIndex(docs).Match(q)
	out := make([]ClaimMatch, 0, len(matches))
	for _, m := range matches {
		c, ok := byID[strings.TrimPrefix(m.Doc.SessionID, "claim:")]
		if !ok {
			continue
		}
		out = append(out, ClaimMatch{Claim: c, Score: m.Score, Topic: m.Topic, Terms: m.Terms, Snippet: m.Snippet})
		if len(out) == maxClaimMatches {
			break
		}
	}
	return out
}

// SearchClaims finds active claims whose text, triggers, or entities
// contain every query term, for the recall tool. Deterministic substring
// over tokens, no ranking games: recall search is a lookup, not a match.
func SearchClaims(path, query string) ([]Claim, error) {
	return SearchClaimsScoped(path, query, PrivacyOwner)
}

// SearchClaimsScoped is SearchClaims bounded to claims visible from
// runScope.
func SearchClaimsScoped(path, query, runScope string) ([]Claim, error) {
	claims, err := ActiveClaims(path, "")
	if err != nil {
		return nil, err
	}
	visible := claims[:0]
	for _, c := range claims {
		if PrivacyVisible(runScope, c.Privacy) {
			visible = append(visible, c)
		}
	}
	claims = visible
	terms := tokenizeText(query)
	if len(terms) == 0 {
		return claims, nil
	}
	var out []Claim
	for _, c := range claims {
		hay := normalizeClaimText(c.Text + " " + strings.Join(c.Triggers, " ") + " " + strings.Join(c.Entities, " "))
		ok := true
		for _, t := range terms {
			if !strings.Contains(hay, t) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, c)
		}
	}
	return out, nil
}

// GetClaim returns one claim by id in any status, so recall can open a
// superseded claim and say so instead of pretending it never existed.
func GetClaim(path, id string) (Claim, bool, error) {
	all, err := LoadClaims(path)
	if err != nil {
		return Claim{}, false, err
	}
	for _, c := range all {
		if c.ID == id {
			return c, true, nil
		}
	}
	return Claim{}, false, nil
}

// ClaimUsageKey names a claim in the shared usage ledger.
func ClaimUsageKey(c Claim) string { return "claim:" + c.ID }

// ScrubClaimsForSessions physically removes claim text contributed only
// by the deleted sessions from the append-only log. Marking a claim
// forgotten would leave its text readable in the log forever, so the
// log is rewritten without those lines. A claim another session also
// contributed keeps its text and loses only the deleted provenance.
// Claims with no session provenance predate provenance tracking and
// cannot be attributed, so they stay.
func ScrubClaimsForSessions(path string, sessionIDs []string) (int, error) {
	deleted := map[string]bool{}
	for _, id := range sessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			deleted[id] = true
		}
	}
	if len(deleted) == 0 {
		return 0, nil
	}
	claimsMu.Lock()
	defer claimsMu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	// First pass: provenance is the union across every line for a
	// claim id, because a duplicate write appends a new line carrying
	// the added contributor while older lines name only the first.
	union := map[string]map[string]bool{}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines = append(lines, line)
		var c Claim
		if json.Unmarshal([]byte(line), &c) != nil || c.ID == "" {
			continue
		}
		if union[c.ID] == nil {
			union[c.ID] = map[string]bool{}
		}
		for _, id := range ClaimSessions(c) {
			union[c.ID][id] = true
		}
	}
	droppedIDs := map[string]bool{}
	keptSessions := map[string][]string{}
	for id, sessions := range union {
		if len(sessions) == 0 {
			continue
		}
		var kept []string
		for session := range sessions {
			if !deleted[session] {
				kept = append(kept, session)
			}
		}
		sort.Strings(kept)
		keptSessions[id] = kept
		if len(kept) == 0 {
			droppedIDs[id] = true
		}
	}
	if len(droppedIDs) == 0 {
		// Still strip deleted provenance from shared claims below.
		shared := false
		for _, line := range lines {
			var c Claim
			if json.Unmarshal([]byte(line), &c) == nil {
				for _, id := range ClaimSessions(c) {
					if deleted[id] {
						shared = true
					}
				}
			}
		}
		if !shared {
			return 0, nil
		}
	}
	var out []string
	removed := 0
	for _, line := range lines {
		var c Claim
		if json.Unmarshal([]byte(line), &c) != nil || c.ID == "" {
			out = append(out, line)
			continue
		}
		if droppedIDs[c.ID] {
			removed++
			continue
		}
		kept := keptSessions[c.ID]
		changed := false
		for _, id := range ClaimSessions(c) {
			if deleted[id] {
				changed = true
			}
		}
		if len(kept) != len(ClaimSessions(c)) {
			changed = true
		}
		if c.Supersedes != "" && droppedIDs[c.Supersedes] {
			c.Supersedes = ""
			changed = true
		}
		if !changed {
			out = append(out, line)
			continue
		}
		c = withClaimSessions(c, kept)
		encoded, err := json.Marshal(c)
		if err != nil {
			return 0, err
		}
		out = append(out, string(encoded))
	}
	body := ""
	if len(out) > 0 {
		body = strings.Join(out, "\n") + "\n"
	}
	if err := atomicfile.Write(path, []byte(body), 0o600); err != nil {
		return 0, err
	}
	return removed, nil
}
