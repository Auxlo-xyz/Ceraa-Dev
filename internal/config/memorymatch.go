package config

import (
	"math"
	"sort"
	"strings"
	"time"
)

// The memory matcher. Compacted session summaries are scored the same way
// skills are, a deterministic lexical match with no embeddings, so an
// incoming user message can be checked against everything the harness has
// folded away at a cost measured in single-digit milliseconds. One entry is
// one memory: the fold's summary text only, never the discarded chat, since
// the block the model sees names the memory and recall fetches the details.

// MemoryDoc is one compacted entry offered to the matcher.
type MemoryDoc struct {
	SessionID string    // archive (session) the entry came from
	Seq       int       // entry sequence inside that archive
	At        time.Time // when the fold happened
	Summary   string
}

// MemoryMatch is one scored memory.
type MemoryMatch struct {
	Doc   MemoryDoc
	Score float64
	// Topic is the memory's first meaningful line, trimmed to a block-line
	// length, so the related-memory note can name what matched without
	// pasting the summary in.
	Topic string
}

const (
	// Short-text BM25 constants, the same shape the skill matcher uses so a
	// two-line summary is not penalized against a paragraph.
	memoryBM25K1 = 1.2
	memoryBM25B  = 0.4

	// A query bigram found intact in the summary multiplies its score: two
	// adjacent words are intent, one shared word is noise.
	memoryBigramBoost = 1.5

	// Char trigram overlap breaks compound and partial-word ties at a weight
	// too small to rank on its own.
	memoryTrigramWeight = 0.08

	// Siblings pulled in through the synonym clusters count at this fraction
	// of an exact match.
	memorySynonymWeight = 0.6

	// minMemoryMatchScore is the confidence floor. Below it the match is a
	// coincidence of boilerplate, and silence beats a wrong memory.
	minMemoryMatchScore = 0.35

	// maxMemoryMatches caps the block: the model aims recall from the topic
	// lines, and a longer list costs more than it guides.
	maxMemoryMatches = 3

	// memoryTopicMax is the longest a topic line's text runs.
	memoryTopicMax = 72
)

// MemoryIndex is the built corpus: pre-tokenized summaries with their
// document frequencies, so a session's per-message matches do no rework.
// Build once, invalidate when the archives change, and every query after
// that is a scan over one small field.
type MemoryIndex struct {
	docs    []MemoryDoc
	tokens  [][]string
	lengths []float64
	avgLen  float64
	df      map[string]int
}

// BuildMemoryIndex tokenizes every summary once.
func BuildMemoryIndex(docs []MemoryDoc) *MemoryIndex {
	ix := &MemoryIndex{docs: docs, df: map[string]int{}}
	for _, doc := range docs {
		toks := tokenizeSkillText(doc.Summary)
		ix.tokens = append(ix.tokens, toks)
		ix.lengths = append(ix.lengths, float64(len(toks)))
		ix.avgLen += float64(len(toks))
		seen := map[string]bool{}
		for _, tok := range toks {
			if !seen[tok] {
				seen[tok] = true
				ix.df[tok]++
			}
		}
	}
	if len(docs) > 0 {
		ix.avgLen /= float64(len(docs))
	}
	return ix
}

// memoryEvidence carries what a summary matched with, kept beside the score
// because the floor alone cannot separate signal from coincidence: the score
// of one shared mid-frequency word scales with corpus size (idf grows with
// N), so a surfaced memory always has to show more than that.
type memoryEvidence struct {
	terms  map[string]bool
	bigram bool
}

// Match scores the query against the corpus and returns the fits, highest
// first, capped at maxMemoryMatches and cut at the confidence floor. An
// empty result means nothing fit well enough to surface. A match passes the
// evidence gate when it shows a query bigram intact in the summary, or two
// or more distinct terms anywhere in it: a single shared word is never a
// memory coming back.
func (ix *MemoryIndex) Match(query string) []MemoryMatch {
	if ix == nil || len(ix.docs) == 0 {
		return nil
	}
	q := tokenizeSkillText(query)
	if len(q) == 0 {
		return nil
	}

	// The query vocabulary: exact tokens at full weight, plus the siblings
	// the synonym clusters pull in at the reduced weight.
	weights := map[string]float64{}
	for _, tok := range q {
		weights[tok] = 1.0
	}
	for _, tok := range q {
		for sibling := range skillSynonymSiblings[tok] {
			if _, ok := weights[sibling]; !ok {
				weights[sibling] = memorySynonymWeight
			}
		}
	}
	bigrams := map[[2]string]bool{}
	for i := 0; i+1 < len(q); i++ {
		bigrams[[2]string{q[i], q[i+1]}] = true
	}

	matches := []MemoryMatch{}
	for i, doc := range ix.docs {
		toks := ix.tokens[i]
		if len(toks) == 0 {
			continue
		}
		ev := memoryEvidence{terms: map[string]bool{}}
		tf := map[string]int{}
		for _, tok := range toks {
			tf[tok]++
			if _, wanted := weights[tok]; wanted {
				ev.terms[tok] = true
			}
		}
		score := 0.0
		denorm := memoryBM25K1 * (1 - memoryBM25B + memoryBM25B*ix.lengths[i]/ix.avgLen)
		for term, qw := range weights {
			count := tf[term]
			if count == 0 {
				continue
			}
			df := ix.df[term]
			if df == 0 {
				continue
			}
			idf := math.Log(1 + (float64(len(ix.docs))-float64(df)+0.5)/(float64(df)+0.5))
			score += qw * idf * float64(count) * (memoryBM25K1 + 1) / (float64(count) + denorm)
		}
		if score <= 0 {
			continue
		}
		for pair := range bigrams {
			for j := 0; j+1 < len(toks); j++ {
				if toks[j] == pair[0] && toks[j+1] == pair[1] {
					score *= memoryBigramBoost
					ev.bigram = true
					break
				}
			}
		}
		score += memoryTrigramWeight * memoryTrigramOverlap(q, doc.Summary)
		if score < minMemoryMatchScore || (!ev.bigram && len(ev.terms) < 2) {
			continue
		}
		matches = append(matches, MemoryMatch{Doc: doc, Score: score, Topic: memoryTopic(doc.Summary)})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		if matches[i].Doc.SessionID != matches[j].Doc.SessionID {
			return matches[i].Doc.SessionID < matches[j].Doc.SessionID
		}
		return matches[i].Doc.Seq < matches[j].Doc.Seq
	})
	if len(matches) > maxMemoryMatches {
		matches = matches[:maxMemoryMatches]
	}
	return matches
}

// memoryTrigramOverlap is the share of the query's char trigrams that also
// appear in the summary's text.
func memoryTrigramOverlap(query []string, summary string) float64 {
	qgrams := map[string]bool{}
	for _, tok := range query {
		for _, g := range charTrigrams(tok) {
			qgrams[g] = true
		}
	}
	if len(qgrams) == 0 {
		return 0
	}
	dgrams := map[string]bool{}
	for _, tok := range tokenizeSkillText(summary) {
		for _, g := range charTrigrams(tok) {
			dgrams[g] = true
		}
	}
	hit := 0
	for g := range qgrams {
		if dgrams[g] {
			hit++
		}
	}
	return float64(hit) / float64(len(qgrams))
}

// memoryTopic condenses a summary to its first meaningful line, the shape the
// related-memory block quotes.
func memoryTopic(summary string) string {
	topic := ""
	for _, line := range strings.Split(summary, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		topic = line
		break
	}
	if topic == "" {
		topic = strings.TrimSpace(summary)
	}
	topic = strings.Join(strings.Fields(topic), " ")
	runes := []rune(topic)
	if len(runes) > memoryTopicMax {
		topic = strings.TrimSpace(string(runes[:memoryTopicMax])) + "..."
	}
	return topic
}
