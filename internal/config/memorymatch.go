package config

import (
	"sort"
	"strings"
	"time"
)

// The memory matcher. Compacted session memories are scored the same way
// skills are, a deterministic lexical match with no embeddings, so an
// incoming user message can be checked against everything the harness has
// folded away at a cost measured in single-digit milliseconds. One entry is
// one memory: the fold's memory text only, never the discarded chat, since
// the block the model sees names the memory and recall fetches the details.
// The scoring itself is the shared textmatch core; what lives here is the
// domain shape: one document per memory, the recall caps, the topic line.

// MemoryDoc is one compacted entry offered to the matcher.
type MemoryDoc struct {
	SessionID string    // archive (session) the entry came from
	Seq       int       // entry sequence inside that archive
	At        time.Time // when the fold happened
	Memory    string
}

// MemoryMatch is one scored memory.
type MemoryMatch struct {
	Doc   MemoryDoc
	Score float64
	// Topic is the memory's first meaningful line, trimmed to a block-line
	// length, so the related-memory note can name what matched without
	// pasting the memory in.
	Topic string
}

const (
	// maxMemoryMatches caps the block: the model aims recall from the topic
	// lines, and a longer list costs more than it guides.
	maxMemoryMatches = 3

	// memoryTopicMax is the longest a topic line's text runs.
	memoryTopicMax = 72
)

// MemoryIndex is the built corpus: one bm25Index over the memories, so a
// session's per-message matches do no rework. Build once, invalidate when
// the archives change, and every query after that is a scan over one small
// field.
type MemoryIndex struct {
	docs []MemoryDoc
	ix   *bm25Index
}

// BuildMemoryIndex tokenizes every memory once.
func BuildMemoryIndex(docs []MemoryDoc) *MemoryIndex {
	texts := make([]string, len(docs))
	for i, doc := range docs {
		texts[i] = doc.Memory
	}
	return &MemoryIndex{docs: docs, ix: newBM25Index(texts)}
}

// Match scores the query against the corpus and returns the fits, highest
// first, capped at maxMemoryMatches and cut at the confidence floor. An
// empty result means nothing fit well enough to surface. A match passes the
// evidence gate when it shows a query bigram intact in the memory, or two
// or more distinct terms anywhere in it: a single shared word is never a
// memory coming back.
func (ix *MemoryIndex) Match(query string) []MemoryMatch {
	if ix == nil || len(ix.docs) == 0 {
		return nil
	}
	q := tokenizeText(query)
	if len(q) == 0 {
		return nil
	}

	weights := queryWeights(q, skillSynonymSiblings)
	bigrams := bigramsOf(q)

	matches := []MemoryMatch{}
	for i, doc := range ix.docs {
		ev := newEvidence()
		score := ix.ix.scoreDoc(i, weights, bigrams, &ev)
		if score <= 0 {
			continue
		}
		score += textTrigramWeight * trigramOverlap(q, doc.Memory)
		if score < textMinMatchScore || (!ev.bigram && len(ev.terms) < 2) {
			continue
		}
		matches = append(matches, MemoryMatch{Doc: doc, Score: score, Topic: memoryTopic(doc.Memory)})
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

// memoryTopic condenses a memory to its first meaningful line, the shape the
// related-memory block quotes.
func memoryTopic(memory string) string {
	topic := ""
	for _, line := range strings.Split(memory, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		topic = line
		break
	}
	if topic == "" {
		topic = strings.TrimSpace(memory)
	}
	topic = strings.Join(strings.Fields(topic), " ")
	runes := []rune(topic)
	if len(runes) > memoryTopicMax {
		topic = strings.TrimSpace(string(runes[:memoryTopicMax])) + "..."
	}
	return topic
}
