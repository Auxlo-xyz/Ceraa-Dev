package config

import (
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The memory matcher. Compacted session memories are scored the same way
// skills are, a deterministic lexical match with no embeddings, so an
// incoming user message can be checked against everything the harness has
// folded away at a cost measured in single-digit milliseconds. One entry is
// one memory scored across two fields: the fold's memory text at the higher
// weight, and a compact extract of the discarded chat (user turns, tool
// names, commands, paths) at a lower one, since the nouns a short follow-up
// names often live in what was thrown away. The scoring itself is the
// shared textmatch core; what lives here is the domain shape: one document
// per memory, the recall caps, the topic line.

// MemoryDoc is one compacted entry offered to the matcher.
type MemoryDoc struct {
	SessionID  string    // archive (session) the entry came from
	Seq        int       // entry sequence inside that archive
	EntryIndex int       // zero-based entry position inside the session's archive
	HasEntry   bool      // whether EntryIndex was populated from an archive
	At         time.Time // when the fold happened
	WorkDir    string    // workspace base name where the fold was created
	// Privacy is the privacy scope the entry belongs to. Empty is
	// legacy and reads as owner-private.
	Privacy string
	// Trust is the source trust in (0,1]: owner-stated facts rank above
	// extractor guesses and decay slower. Zero is legacy/unknown and
	// reads as neutral, so old corpora keep their order.
	Trust float64
	// Source names the write path (compaction, goal-close; remember
	// and extractor legacy) for provenance in the block and audit surfaces.
	Source string
	// Entities are declared exact names (a client, product, person).
	// A query carrying one verbatim is decisive evidence and earns a
	// boost a shared ordinary word never does.
	Entities []string
	Memory   string
	// Discarded is the compact extract of the chat the fold dropped away:
	// user turns and the nouns of what was done, not the tool chatter. A
	// hit here says the work touched the topic, not that the memory says it,
	// which is why it counts at the lower field weight.
	Discarded string
	// Uncompacted marks a live session document rather than a folded
	// entry. The asking session never matches its own uncompacted
	// document: it is already in context.
	Uncompacted bool
}

// MemoryQuery is what a match runs against. Primary is the user's message
// and carries the full weight. Secondary is the session's own context (its
// title, the active goal's objective, the working directory's name) at a
// lower one, so a short follow-up like "human check" still carries the
// entities of the conversation it belongs to instead of matching every
// unrelated session that shares its words. CurrentSession and WorkDir, when
// set, lift memories folded in the asking session or workspace.
type MemoryQuery struct {
	Primary        string
	Secondary      string
	CurrentSession string
	WorkDir        string
	// PrivacyScope is the asking run's privacy scope. Only records
	// visible from it match. Empty is the legacy caller shape and
	// reads as owner; an unresolved surface passes PrivacyNone.
	PrivacyScope string
	// Usage is the ranking feedback for this store: how often the block showed
	// a key and how often it was then opened. The weight applies in the scoring
	// loop, before the sort and the cap, so a repeatedly ignored entry loses
	// its slot to a better one instead of just being reordered among the kept.
	Usage map[string]MemoryUsage
	// Now pins the recency clock. Zero reads the wall clock; tests and
	// the evaluator set it so decay order is measurable, not racy.
	Now time.Time
	// MaxMatches caps returned matches for the model tier. Zero
	// keeps the standard caps.
	MaxMatches int
}

// MemoryUsage is one key's history: injected into the block, opened by the
// model, last turn touched. The runtime writes it, the ranking reads it and
// the evaluator scores it, so one type serves all three.
type MemoryUsage struct {
	Injected int `json:"injected,omitempty"`
	Opened   int `json:"opened,omitempty"`
	Last     int `json:"last,omitempty"`
}

// MemoryUsageKey names an injected memory: the seq pins what the block showed
// and the entry index names what recall would open.
func MemoryUsageKey(doc MemoryDoc) string {
	if doc.HasEntry {
		return fmt.Sprintf("%s/%d/%d", doc.SessionID, doc.Seq, doc.EntryIndex)
	}
	return fmt.Sprintf("%s/%d", doc.SessionID, doc.Seq)
}

// OpenUsageKey names an opened entry independently of the seq it was shown
// under: recall names (session, entry), so the credit follows that pair.
func OpenUsageKey(session string, entry int) string {
	return "open:" + session + "/" + strconv.Itoa(entry)
}

// NoteUsageKey names a note in the ledger; injection and open share it.
func NoteUsageKey(doc NoteDoc) string {
	if doc.Path != "" {
		return "note:" + doc.Path
	}
	return "note:" + doc.Slug
}

// MemoryUsageWeight is the multiplier for a key's history: an opened key is
// untouched, one injected repeatedly and never opened is demoted, little
// history is unjudged. The floor is deliberate - demotion reorders, it never
// hides a strong match.
func MemoryUsageWeight(u MemoryUsage) float64 {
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

// memoryUsageWeightFor merges an entry's injection history with the opens
// recall recorded for it.
func memoryUsageWeightFor(usage map[string]MemoryUsage, doc MemoryDoc) float64 {
	if len(usage) == 0 {
		return 1
	}
	u := usage[MemoryUsageKey(doc)]
	if doc.HasEntry {
		u.Opened += usage[OpenUsageKey(doc.SessionID, doc.EntryIndex)].Opened
	}
	return MemoryUsageWeight(u)
}

// noteUsageWeight reads a note's history from the shared ledger key.
func noteUsageWeight(usage map[string]MemoryUsage, doc NoteDoc) float64 {
	if len(usage) == 0 {
		return 1
	}
	return MemoryUsageWeight(usage[NoteUsageKey(doc)])
}

// MemoryMatch is one scored memory.
type MemoryMatch struct {
	Doc MemoryDoc
	// Score is the adjusted relevance: the weighted field scores plus the
	// same-session, same-workdir, and recency multipliers. The confidence
	// floor is read on the raw score before those multipliers, so a boost
	// lifts the ranking, never a coincidence over the line.
	Score float64
	// Topic is the memory's best-matching line, trimmed to a block-line
	// length, so the related-memory note can name what matched without
	// pasting the memory in.
	Topic string
	// Terms are the query's own terms that occur in the memory, heaviest
	// first: the reason it matched, short enough for the block line.
	Terms []string
	// Snippet is a bounded excerpt of the memory around the topic line:
	// enough for the model to judge the match without a round trip.
	Snippet string
}

const (
	// maxMemoryMatches caps the block: the model aims recall from the topic
	// lines, and a longer list costs more than it guides.
	maxMemoryMatches = 3

	// maxMemoryMatchesPerSession caps how many entries one archive can take
	// of the block, so one old noisy session cannot crowd out every slot.
	maxMemoryMatchesPerSession = 2

	// memoryTopicMax is the longest a topic line's text runs.
	memoryTopicMax = 72

	// Field weights. The memory text is the recall surface; the discarded
	// extract is the long tail the fold threw away.
	memoryFieldWeightMemory    = 1.5
	memoryFieldWeightDiscarded = 0.6

	// memoryContextWeight is the fraction of full weight a secondary query
	// term carries, so session context steers without drowning the message.
	memoryContextWeight = 0.4

	// memorySameSessionBoost lifts an entry folded in the asking session.
	memorySameSessionBoost = 1.3

	// memorySameWorkDirBoost lifts an entry created in the same workspace.
	memorySameWorkDirBoost = 1.2
)

// memoryRecencyWeight is the age decay: a fold from this hour ranks at the
// full 1.3x, the weight eases through 1.0 at about two weeks and floors at
// 0.75, so a stale high-frequency log cannot outrank last hour's work on
// the same words.
func memoryRecencyWeight(age time.Duration) float64 {
	days := age.Hours() / 24
	w := 0.75 + 0.55*math.Exp(-days/14)
	if w > memorySameSessionBoost {
		w = memorySameSessionBoost
	}
	return w
}

// memoryTrustWeight maps source trust to a ranking multiplier. Legacy
// docs (Trust 0) are neutral. The spread is deliberately bounded: trust
// reorders near-equal lexical matches, it never manufactures relevance
// (the confidence floor is read on the raw score, before this).
func memoryTrustWeight(trust float64) float64 {
	if trust <= 0 {
		return 1
	}
	if trust > 1 {
		trust = 1
	}
	return 0.7 + 0.5*trust
}

// memoryDecayWeight is recency decay scaled by trust: a high-trust fact
// (owner-stated) ages slowly, a low-trust extractor guess ages fast.
// Legacy docs keep the plain recency curve.
func memoryDecayWeight(age time.Duration, trust float64) float64 {
	if trust <= 0 {
		return memoryRecencyWeight(age)
	}
	if trust > 1 {
		trust = 1
	}
	days := age.Hours() / 24
	if days < 0 {
		days = 0
	}
	// Half-life in days runs 5 (trust 0) to 45 (trust 1).
	halfLife := 5 + 40*trust
	w := 0.55 + 0.75*math.Exp(-days/halfLife)
	if w > memorySameSessionBoost {
		w = memorySameSessionBoost
	}
	return w
}

// staleLowTrust reports whether a doc has decayed out of matching: old,
// low trust, and never opened. It is dropped, not merely demoted, so a
// stale guess cannot spend block budget forever. An exact declared
// entity in the query still surfaces it: naming the thing is intent.
func staleLowTrust(doc MemoryDoc, now time.Time, usage map[string]MemoryUsage, exactEntity bool) bool {
	if exactEntity || doc.Trust <= 0 || doc.Trust >= 0.65 || doc.At.IsZero() {
		return false
	}
	if now.Sub(doc.At) < 180*24*time.Hour {
		return false
	}
	return memoryUsageWeightFor(usage, doc) <= 1 && usage[MemoryUsageKey(doc)].Opened == 0 &&
		(!doc.HasEntry || usage[OpenUsageKey(doc.SessionID, doc.EntryIndex)].Opened == 0)
}

// exactEntityHit reports whether the query carries one of the doc's
// declared entities verbatim (case-insensitive, whole phrase).
func exactEntityHit(query string, entities []string) bool {
	if len(entities) == 0 || query == "" {
		return false
	}
	low := " " + strings.Join(strings.Fields(strings.ToLower(query)), " ") + " "
	for _, e := range entities {
		e = strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(e))), " ")
		if len(e) >= 3 && strings.Contains(low, " "+e+" ") {
			return true
		}
	}
	return false
}

// memorySynonymClusters are the general work and verification equivalences
// memory recall needs: what the model says ("verify the fix") and what a
// memory says ("checked, tests pass") meet through these. Project-specific
// nouns ride in through the discarded extract rather than a table here.
var memorySynonymClusters = [][]string{
	{"check", "verify", "audit", "validate", "test"},
	{"detect", "detector", "heuristic", "score"},
	{"listen", "audio", "playback"},
	{"browser", "page", "upload", "click"},
}

// memorySynonymSiblings maps each cluster term to its siblings, flattened once.
var memorySynonymSiblings = buildSynonymSiblings(memorySynonymClusters)

// MemoryIndex is the built corpus: two inverted bm25 fields over the
// memories (the memory text and the discarded extract), so a session's
// per-message matches touch only postings of matching terms.
type MemoryIndex struct {
	docs     []MemoryDoc
	mem      *bm25Index
	disc     *bm25Index
	entities entityIndex
}

// BuildMemoryIndex builds the inverted indexes over every memory and
// discarded extract once.
func BuildMemoryIndex(docs []MemoryDoc) *MemoryIndex {
	mem := make([]string, len(docs))
	disc := make([]string, len(docs))
	texts := make([][]string, len(docs))
	for i, doc := range docs {
		mem[i] = doc.Memory
		// Declared entities join the low field so a verbatim name
		// generates a candidate even when the memory text paraphrases it.
		disc[i] = doc.Discarded
		if len(doc.Entities) > 0 {
			disc[i] += " " + strings.Join(doc.Entities, " ")
		}
		texts[i] = []string{doc.Memory, disc[i]}
	}
	return &MemoryIndex{docs: docs, mem: newBM25Index(mem), disc: newBM25Index(disc), entities: buildEntityIndex(texts)}
}

type memoryCandidate struct {
	doc            uint32
	primaryScore   float64
	secondaryScore float64
	primaryMask    uint64
	primaryExtra   []int
	primaryBigram  bool
	entity         bool
	secondaryMask  uint64
	secondaryExtra []int
}

type scoredMemory struct {
	docIdx int
	score  float64
}

// Match scores the query against the corpus and returns the fits, highest
// first, capped at maxMemoryMatches with at most maxMemoryMatchesPerSession
// per archive, and cut at the confidence floor. An empty result means
// nothing fit well enough to surface. Primary and secondary evidence are
// tracked separately so boilerplate context words cannot combine with a
// single common primary word to pass the gate, while a rich secondary
// context still carries short follow-up prompts.
func (ix *MemoryIndex) Match(q MemoryQuery) []MemoryMatch {
	if ix == nil || len(ix.docs) == 0 {
		return nil
	}
	primary := tokenizeText(q.Primary)
	secondary := tokenizeText(q.Secondary)
	if len(primary) == 0 && len(secondary) == 0 {
		return nil
	}
	primaryWeights := queryWeights(primary, memorySynonymSiblings)
	primaryQuery := newBM25Query(primaryWeights, bigramsOf(primary))

	var secondaryWeights map[string]float64
	var secondaryQuery bm25Query
	if len(secondary) > 0 {
		secondaryWeights = queryWeights(secondary, memorySynonymSiblings)
		secondaryQuery = newBM25Query(secondaryWeights, nil)
	}

	pos := make([]int32, len(ix.docs))
	var candidates []memoryCandidate
	candFor := func(doc uint32) *memoryCandidate {
		idx := pos[doc] - 1
		if idx < 0 {
			idx = int32(len(candidates))
			pos[doc] = idx + 1
			candidates = append(candidates, memoryCandidate{doc: doc})
		}
		return &candidates[idx]
	}

	for _, h := range ix.mem.scoreQuery(primaryQuery) {
		c := candFor(h.doc)
		c.primaryScore += memoryFieldWeightMemory * h.score
		mergeTermEvidence(&c.primaryMask, &c.primaryExtra, h.termMask, h.extraTerms)
		if h.bigram {
			c.primaryBigram = true
		}
	}
	for _, h := range ix.disc.scoreQuery(primaryQuery) {
		c := candFor(h.doc)
		c.primaryScore += memoryFieldWeightDiscarded * h.score
		mergeTermEvidence(&c.primaryMask, &c.primaryExtra, h.termMask, h.extraTerms)
		if h.bigram {
			c.primaryBigram = true
		}
	}
	if len(secondary) > 0 {
		for _, h := range ix.mem.scoreQuery(secondaryQuery) {
			c := candFor(h.doc)
			c.secondaryScore += memoryFieldWeightMemory * memoryContextWeight * h.score
			mergeTermEvidence(&c.secondaryMask, &c.secondaryExtra, h.termMask, h.extraTerms)
		}
		for _, h := range ix.disc.scoreQuery(secondaryQuery) {
			c := candFor(h.doc)
			c.secondaryScore += memoryFieldWeightDiscarded * memoryContextWeight * h.score
			mergeTermEvidence(&c.secondaryMask, &c.secondaryExtra, h.termMask, h.extraTerms)
		}
	}
	// A query carrying a document's rare name surfaces it through the
	// entity index even when the single shared token cannot clear the
	// evidence gate below on a small corpus.
	for _, key := range queryEntityKeys(q.Primary) {
		for _, docIdx := range ix.entities[key] {
			c := candFor(uint32(docIdx))
			if !c.entity {
				c.primaryScore += entityHitScore
			}
			c.entity = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	primaryTopicWeights := idfScaledWeights(primaryWeights, ix.mem, ix.disc)
	var secondaryTopicWeights map[string]float64
	if len(secondaryWeights) > 0 {
		secondaryTopicWeights = idfScaledWeights(secondaryWeights, ix.mem, ix.disc)
	}
	primaryGrams := newQueryTrigrams(primary)
	now := q.Now
	if now.IsZero() {
		now = time.Now()
	}
	var scored []scoredMemory
	for i := range candidates {
		c := &candidates[i]
		rawScore := c.primaryScore + c.secondaryScore
		if rawScore <= 0 || rawScore+textTrigramWeight < textMinMatchScore {
			continue
		}
		primaryOK := c.entity || c.primaryBigram ||
			evidenceTermCount(c.primaryMask, c.primaryExtra) >= 2 ||
			singleRareTermMasked(ix, c.primaryMask, c.primaryExtra, primaryQuery.terms) ||
			singleStrongTermMasked(ix, c.primaryMask, c.primaryExtra, primaryQuery.terms, c.primaryScore)
		secondaryCarry := len(secondary) > 0 &&
			(evidenceTermCount(c.secondaryMask, c.secondaryExtra) >= 2 ||
				singleRareTermMasked(ix, c.secondaryMask, c.secondaryExtra, secondaryQuery.terms) ||
				singleStrongTermMasked(ix, c.secondaryMask, c.secondaryExtra, secondaryQuery.terms, c.secondaryScore))
		docIdx := int(c.doc)
		doc := ix.docs[docIdx]
		if !PrivacyVisible(q.PrivacyScope, doc.Privacy) {
			continue
		}
		exact := exactEntityHit(q.Primary, doc.Entities)
		if !primaryOK && !secondaryCarry && !exact {
			continue
		}
		if staleLowTrust(doc, now, q.Usage, exact) {
			continue
		}
		if doc.Uncompacted && q.CurrentSession != "" && doc.SessionID == q.CurrentSession {
			continue
		}
		score := rawScore + textTrigramWeight*trigramOverlapPrepared(primaryGrams, doc.Memory, doc.Discarded)
		if score < textMinMatchScore {
			continue
		}
		adjusted := score
		if q.CurrentSession != "" && doc.SessionID == q.CurrentSession {
			adjusted *= memorySameSessionBoost
		}
		if q.WorkDir != "" && doc.WorkDir != "" && doc.WorkDir == q.WorkDir {
			adjusted *= memorySameWorkDirBoost
		}
		if !doc.At.IsZero() {
			adjusted *= memoryDecayWeight(now.Sub(doc.At), doc.Trust)
		}
		adjusted *= memoryTrustWeight(doc.Trust)
		if exact {
			adjusted *= 1.35
		}
		// Scope exactness: a record from the asking scope itself
		// outranks an equally matching shared record. Visibility is
		// unchanged; this only orders what may already be seen.
		if scope := strings.TrimSpace(q.PrivacyScope); scope != "" && scope != PrivacyNone &&
			NormalizePrivacy(doc.Privacy) == scope && scope != PrivacyShared {
			adjusted *= 1.1
		}
		// Usage feedback lands here, before the sort and the cap: an entry the
		// block kept showing and nobody opened must lose its slot to a better
		// one that never fit under the cap.
		adjusted *= memoryUsageWeightFor(q.Usage, doc)
		scored = append(scored, scoredMemory{docIdx: docIdx, score: adjusted})
	}
	if len(scored) == 0 {
		return nil
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		di, dj := ix.docs[scored[i].docIdx], ix.docs[scored[j].docIdx]
		if !di.At.Equal(dj.At) {
			return di.At.After(dj.At)
		}
		return di.Seq > dj.Seq
	})
	capMatches := maxMemoryMatches
	if q.MaxMatches > 0 {
		capMatches = q.MaxMatches
	}
	kept := make([]MemoryMatch, 0, capMatches)
	perSession := map[string]int{}
	for _, s := range scored {
		doc := ix.docs[s.docIdx]
		if perSession[doc.SessionID] >= maxMemoryMatchesPerSession {
			continue
		}
		perSession[doc.SessionID]++
		topic := ""
		if best := bestScoringLine(doc, primaryTopicWeights); best != "" {
			topic = trimMemoryTopic(best)
		} else if len(secondaryTopicWeights) > 0 {
			if best := bestScoringLine(doc, secondaryTopicWeights); best != "" {
				topic = trimMemoryTopic(best)
			}
		}
		if topic == "" {
			topic = memoryTopic(doc, nil)
		}
		kept = append(kept, MemoryMatch{
			Doc:     doc,
			Score:   s.score,
			Topic:   topic,
			Terms:   matchTerms(doc.Memory+" "+doc.Discarded, primaryWeights, memoryTermsMax),
			Snippet: memorySnippet(doc, topic),
		})
		if len(kept) == capMatches {
			break
		}
	}
	return kept
}

// memoryTermsMax caps the named reasons on one block line.
const memoryTermsMax = 3

// memorySnippetMax bounds the inlined excerpt.
const memorySnippetMax = 240

// matchTerms names why a document matched: the query terms it actually
// contains, heaviest first, capped. The weights are the same ones the score
// used, so the named reason is the one that counted.
func matchTerms(text string, weights map[string]float64, max int) []string {
	if len(weights) == 0 {
		return nil
	}
	have := make(map[string]bool)
	for _, tok := range tokenizeText(text) {
		have[tok] = true
	}
	terms := make([]queryTerm, 0, len(weights))
	for term, w := range weights {
		if have[term] {
			terms = append(terms, queryTerm{term: term, weight: w})
		}
	}
	sort.Slice(terms, func(i, j int) bool {
		if terms[i].weight != terms[j].weight {
			return terms[i].weight > terms[j].weight
		}
		return terms[i].term < terms[j].term
	})
	if len(terms) > max {
		terms = terms[:max]
	}
	out := make([]string, len(terms))
	for i, t := range terms {
		out[i] = t.term
	}
	return out
}

// memorySnippet returns a one-paragraph excerpt starting at the topic line
// when it can be found, else at the memory's start, capped hard. It is the
// cheap half of "use recall": the model can judge relevance from it, and
// only opens the entry when the snippet is not enough.
func memorySnippet(doc MemoryDoc, topic string) string {
	text := strings.TrimSpace(doc.Memory)
	if text == "" {
		text = strings.TrimSpace(doc.Discarded)
	}
	if text == "" {
		return ""
	}
	if topic != "" {
		if i := strings.Index(text, strings.TrimSuffix(topic, "…")); i > 0 {
			text = text[i:]
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > memorySnippetMax {
		text = string(r[:memorySnippetMax]) + "…"
	}
	return text
}

// singleStrongTermMasked is the gate's middle escape: one full-weight term
// that is not rare enough for the identifier bar still names the memory when
// its own field score is decisive and the term is uncommon rather than
// boilerplate. The tiny-corpus case stays silent because a word shared by a
// handful of documents never clears textStrongTermIDF there.
func singleStrongTermMasked(ix *MemoryIndex, mask uint64, extra []int, terms []queryTerm, score float64) bool {
	if evidenceTermCount(mask, extra) != 1 || score < 2*textMinMatchScore {
		return false
	}
	idx := firstEvidenceTermIndex(mask, extra)
	if idx < 0 || idx >= len(terms) {
		return false
	}
	qt := terms[idx]
	if qt.weight < 1.0 {
		return false
	}
	idf := ix.mem.idf(qt.term)
	if disc := ix.disc.idf(qt.term); disc > idf {
		idf = disc
	}
	return idf >= textStrongTermIDF
}

// singleRareTermMasked is the evidence gate's escape hatch: with exactly one
// matched term, the match passes only when that term is rare across the
// corpus (a lone identifier or filename, not a shared word) and entered the
// query at full weight, not as a synonym's softer sibling.
func singleRareTermMasked(ix *MemoryIndex, mask uint64, extra []int, terms []queryTerm) bool {
	if evidenceTermCount(mask, extra) != 1 {
		return false
	}
	var idx int
	if mask != 0 {
		idx = bits.TrailingZeros64(mask)
	} else {
		idx = extra[0]
	}
	if idx < 0 || idx >= len(terms) {
		return false
	}
	qt := terms[idx]
	if qt.weight < 1.0 {
		return false
	}
	return ix.mem.idf(qt.term) >= textRareTermIDF || ix.disc.idf(qt.term) >= textRareTermIDF
}

// memoryTopic condenses a memory to the line that carries the match: the
// highest-scoring non-heading line of the memory or its discarded extract,
// scored by the query's weights. When nothing scores, it falls back to the
// first line under ## Progress, then ## Decisions, then the memory's own
// first line, never the objective section's instruction line, which is what
// a plain first-line rule used to surface.
func bestScoringLine(doc MemoryDoc, weights map[string]float64) string {
	if len(weights) == 0 {
		return ""
	}
	best, bestScore := "", 0.0
	scan := func(text string) {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			s := 0.0
			scanTokens(line, func(tok string) {
				s += weights[tok]
			})
			if s > bestScore {
				best, bestScore = line, s
			}
		}
	}
	scan(doc.Memory)
	scan(doc.Discarded)
	return best
}

func memoryTopic(doc MemoryDoc, weights map[string]float64) string {
	if best := bestScoringLine(doc, weights); best != "" {
		return trimMemoryTopic(best)
	}
	for _, heading := range []string{"progress", "decisions", "findings"} {
		if line := firstLineUnder(doc.Memory, heading); line != "" {
			return trimMemoryTopic(line)
		}
	}
	return trimMemoryTopic(firstNonHeading(doc.Memory, doc.Discarded))
}

// firstLineUnder returns the first content line under the named heading.
func firstLineUnder(text, heading string) string {
	under := false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			name := strings.ToLower(strings.TrimSpace(strings.TrimLeft(trimmed, "#")))
			under = strings.HasPrefix(name, heading)
			continue
		}
		if under && trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// firstNonHeading returns the first text's first content line, falling back
// to the second's.
func firstNonHeading(texts ...string) string {
	for _, text := range texts {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				return line
			}
		}
	}
	return ""
}

// trimMemoryTopic collapses whitespace and cuts the topic to its length cap.
func trimMemoryTopic(topic string) string {
	topic = strings.Join(strings.Fields(topic), " ")
	runes := []rune(topic)
	if len(runes) > memoryTopicMax {
		topic = strings.TrimSpace(string(runes[:memoryTopicMax])) + "..."
	}
	return topic
}
