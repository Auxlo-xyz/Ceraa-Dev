package config

import (
	"math"
	"sort"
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
	SessionID string    // archive (session) the entry came from
	Seq       int       // entry sequence inside that archive
	At        time.Time // when the fold happened
	Memory    string
	// Discarded is the compact extract of the chat the fold dropped away:
	// user turns and the nouns of what was done, not the tool chatter. A
	// hit here says the work touched the topic, not that the memory says it,
	// which is why it counts at the lower field weight.
	Discarded string
}

// MemoryQuery is what a match runs against. Primary is the user's message
// and carries the full weight. Secondary is the session's own context (its
// title, the active goal's objective, the working directory's name) at a
// lower one, so a short follow-up like "human check" still carries the
// entities of the conversation it belongs to instead of matching every
// unrelated session that shares its words. CurrentSession, when set, lifts
// memories folded in the session that is asking.
type MemoryQuery struct {
	Primary        string
	Secondary      string
	CurrentSession string
}

// MemoryMatch is one scored memory.
type MemoryMatch struct {
	Doc MemoryDoc
	// Score is the adjusted relevance: the weighted field scores plus the
	// same-session and recency multipliers. The confidence floor is read on
	// the raw score before those multipliers, so a boost lifts the ranking,
	// never a coincidence over the line.
	Score float64
	// Topic is the memory's best-matching line, trimmed to a block-line
	// length, so the related-memory note can name what matched without
	// pasting the memory in.
	Topic string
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

// MemoryIndex is the built corpus: two bm25 fields over the memories (the
// memory text and the discarded extract), so a session's per-message
// matches do no rework. Build once, invalidate when the archives change,
// and every query after that is a scan over one small field.
type MemoryIndex struct {
	docs []MemoryDoc
	mem  *bm25Index
	disc *bm25Index
}

// BuildMemoryIndex tokenizes every memory and discarded extract once.
func BuildMemoryIndex(docs []MemoryDoc) *MemoryIndex {
	mem := make([]string, len(docs))
	disc := make([]string, len(docs))
	for i, doc := range docs {
		mem[i] = doc.Memory
		disc[i] = doc.Discarded
	}
	return &MemoryIndex{docs: docs, mem: newBM25Index(mem), disc: newBM25Index(disc)}
}

// Match scores the query against the corpus and returns the fits, highest
// first, capped at maxMemoryMatches with at most maxMemoryMatchesPerSession
// per archive, and cut at the confidence floor. An empty result means
// nothing fit well enough to surface. A match passes the evidence gate when
// it shows a query bigram intact, two or more distinct terms, or one rare
// term at full query weight: a lone identifier or filename is a memory
// coming back, a lone common word or synonym never is.
func (ix *MemoryIndex) Match(q MemoryQuery) []MemoryMatch {
	if ix == nil || len(ix.docs) == 0 {
		return nil
	}
	primary := tokenizeText(q.Primary)
	if len(primary) == 0 {
		return nil
	}
	secondary := tokenizeText(q.Secondary)

	weights := queryWeights(primary, memorySynonymSiblings)
	contextWeights := queryWeights(secondary, nil)
	bigrams := bigramsOf(primary)

	now := time.Now()
	matches := []MemoryMatch{}
	for i, doc := range ix.docs {
		ev := newEvidence()
		score := memoryFieldWeightMemory * (ix.mem.scoreDoc(i, weights, bigrams, &ev) +
			memoryContextWeight*ix.mem.scoreDoc(i, contextWeights, nil, &ev))
		score += memoryFieldWeightDiscarded * (ix.disc.scoreDoc(i, weights, bigrams, &ev) +
			memoryContextWeight*ix.disc.scoreDoc(i, contextWeights, nil, &ev))
		if score <= 0 {
			continue
		}
		score += textTrigramWeight * trigramOverlap(primary, doc.Memory, doc.Discarded)
		if score < textMinMatchScore || (!ev.bigram && len(ev.terms) < 2 && !singleRareTerm(ix, ev, weights)) {
			continue
		}
		adjusted := score
		if q.CurrentSession != "" && doc.SessionID == q.CurrentSession {
			adjusted *= memorySameSessionBoost
		}
		if !doc.At.IsZero() {
			adjusted *= memoryRecencyWeight(now.Sub(doc.At))
		}
		matches = append(matches, MemoryMatch{Doc: doc, Score: adjusted, Topic: memoryTopic(doc, weights)})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		if !matches[i].Doc.At.Equal(matches[j].Doc.At) {
			return matches[i].Doc.At.After(matches[j].Doc.At)
		}
		return matches[i].Doc.Seq > matches[j].Doc.Seq
	})
	kept := make([]MemoryMatch, 0, maxMemoryMatches)
	perSession := map[string]int{}
	for _, match := range matches {
		if perSession[match.Doc.SessionID] >= maxMemoryMatchesPerSession {
			continue
		}
		perSession[match.Doc.SessionID]++
		kept = append(kept, match)
		if len(kept) == maxMemoryMatches {
			break
		}
	}
	return kept
}

// singleRareTerm is the evidence gate's escape hatch: with exactly one
// matched term, the match passes only when that term is rare across the
// corpus (a lone identifier or filename, not a shared word) and entered the
// query at full weight, not as a synonym's softer sibling.
func singleRareTerm(ix *MemoryIndex, ev matchEvidence, weights map[string]float64) bool {
	if len(ev.terms) != 1 {
		return false
	}
	for term := range ev.terms {
		if weights[term] < 1.0 {
			return false
		}
		return ix.mem.idf(term) >= textRareTermIDF || ix.disc.idf(term) >= textRareTermIDF
	}
	return false
}

// memoryTopic condenses a memory to the line that carries the match: the
// highest-scoring non-heading line of the memory or its discarded extract,
// scored by the query's weights. When nothing scores, it falls back to the
// first line under ## Progress, then ## Decisions, then the memory's own
// first line, never the objective section's instruction line, which is what
// a plain first-line rule used to surface.
func memoryTopic(doc MemoryDoc, weights map[string]float64) string {
	best, bestScore := "", 0.0
	scan := func(text string) {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			s := 0.0
			for _, tok := range tokenizeText(line) {
				s += weights[tok]
			}
			if s > bestScore {
				best, bestScore = line, s
			}
		}
	}
	scan(doc.Memory)
	scan(doc.Discarded)
	if best != "" {
		return trimMemoryTopic(best)
	}
	for _, heading := range []string{"progress", "decisions"} {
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
