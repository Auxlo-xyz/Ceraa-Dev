package config

import (
	"math"
	"math/bits"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The shared lexical scoring core behind the memory matcher and the skill
// matcher. Both score short prose deterministically, with no embeddings: a
// BM25 pass over an inverted posting index, a bigram boost for query phrases
// found intact, and a char-trigram tiebreaker for compound and partial
// words. What the matchers supply is their domain shape: which fields to
// index, the caps and floors of their output, and the synonym tables.
//
// The constants live here so the two matchers cannot drift apart: the same
// k1 and b so short text is not penalized against paragraphs, the same
// boost so "landing page" means the same thing in both rankings.

const (
	// Short-text BM25: a slightly lower length normalization than the
	// default so a two-line entry is not penalized against a paragraph.
	textBM25K1 = 1.2
	textBM25B  = 0.4

	// A query bigram found intact in the text multiplies its score: two
	// adjacent words are intent, one shared word is noise.
	textBigramBoost = 1.5

	// Char trigram overlap breaks ties between compound and partial words
	// (auth vs authentication) at a weight too small to rank on its own.
	textTrigramWeight = 0.08

	// Siblings pulled in through the synonym clusters count at this
	// fraction of an exact match.
	textSynonymWeight = 0.6

	// textMinMatchScore is the confidence floor. Below it the match is a
	// coincidence of boilerplate, and silence beats a wrong match.
	textMinMatchScore = 0.35

	// textRareTermIDF is the rarity bar the evidence gate's single-term
	// escape reads: a term this rare across the corpus (roughly one
	// document in twelve or fewer) is an identifier or filename, and a
	// lone hit on it can be a match. A lone hit on a common word never is.
	textRareTermIDF = 2.0

	// textStrongTermIDF is the middle bar a lone full-weight term must also
	// clear: uncommon enough to name something, and its own field score over
	// twice the confidence floor. Between it and textRareTermIDF a shared
	// but specific word can still surface its document.
	textStrongTermIDF = 1.5
)

// bm25Posting is one occurrence of a term in a document: its doc index and
// within-doc frequency. Storing inverted postings instead of raw forward token
// slices keeps index memory compact and lets queries touch only documents
// that actually carry the query's terms.
type bm25Posting struct {
	doc uint32
	tf  uint16
}

// bm25Index is one scored field of a corpus stored as an inverted index over
// terms and intact adjacent bigrams, so repeated queries do no per-document
// map allocations or full-corpus scans.
type bm25Index struct {
	docCount       int
	lengths        []uint32
	avgLen         float64
	postings       map[string][]bm25Posting
	bigramPostings map[uint64][]uint32
}

// queryTerm is one weighted term in a compiled query.
type queryTerm struct {
	term   string
	weight float64
}

// bm25Query holds the compiled query terms and hashed adjacent bigrams so a
// multi-field match builds them once instead of iterating maps per document.
type bm25Query struct {
	terms   []queryTerm
	bigrams []uint64
}

// bm25Hit is one document's score and matched evidence for a single field.
type bm25Hit struct {
	doc        uint32
	score      float64
	termMask   uint64
	extraTerms []int
	bigram     bool
}

// newBM25Index builds the inverted posting and bigram index in one pass
// without retaining raw token slices in memory.
func newBM25Index(texts []string) *bm25Index {
	ix := &bm25Index{
		docCount:       len(texts),
		lengths:        make([]uint32, len(texts)),
		postings:       map[string][]bm25Posting{},
		bigramPostings: map[uint64][]uint32{},
	}
	if len(texts) == 0 {
		return ix
	}
	tf := map[string]int{}
	seenBigrams := map[uint64]struct{}{}
	var totalLen uint64
	for i, text := range texts {
		clear(tf)
		clear(seenBigrams)
		var docLen uint32
		var prevTok string
		hasPrev := false
		scanTokens(text, func(tok string) {
			docLen++
			tf[tok]++
			if hasPrev {
				h := hashBigram(prevTok, tok)
				if _, ok := seenBigrams[h]; !ok {
					seenBigrams[h] = struct{}{}
					ix.bigramPostings[h] = append(ix.bigramPostings[h], uint32(i))
				}
			}
			prevTok = tok
			hasPrev = true
		})
		ix.lengths[i] = docLen
		totalLen += uint64(docLen)
		for tok, count := range tf {
			clamped := uint16(math.MaxUint16)
			if count < int(math.MaxUint16) {
				clamped = uint16(count)
			}
			ix.postings[tok] = append(ix.postings[tok], bm25Posting{
				doc: uint32(i),
				tf:  clamped,
			})
		}
	}
	ix.avgLen = float64(totalLen) / float64(len(texts))
	return ix
}

// size is the number of documents in the corpus.
func (ix *bm25Index) size() int {
	if ix == nil {
		return 0
	}
	return ix.docCount
}

// idf is the term's inverse document frequency, the rarity statistic both
// the BM25 scoring and the evidence gate's single-term escape read, so the
// two can never disagree about how rare a term is.
func (ix *bm25Index) idf(term string) float64 {
	if ix == nil || ix.docCount == 0 {
		return 0
	}
	return ix.idfForDF(len(ix.postings[term]))
}

func (ix *bm25Index) idfForDF(df int) float64 {
	if df == 0 || ix.docCount == 0 {
		return 0
	}
	return math.Log(1 + (float64(ix.docCount)-float64(df)+0.5)/(float64(df)+0.5))
}

// newBM25Query compiles query weights and bigrams once for batch scoring.
func newBM25Query(weights map[string]float64, bigrams map[[2]string]bool) bm25Query {
	terms := make([]queryTerm, 0, len(weights))
	for term, w := range weights {
		terms = append(terms, queryTerm{term: term, weight: w})
	}
	var bhashes []uint64
	if len(bigrams) > 0 {
		bhashes = make([]uint64, 0, len(bigrams))
		for pair := range bigrams {
			bhashes = append(bhashes, hashBigram(pair[0], pair[1]))
		}
	}
	return bm25Query{terms: terms, bigrams: bhashes}
}

// scoreQuery scores all matching documents in the field via the inverted
// posting lists, allocating only for documents that actually contain a query
// term.
func (ix *bm25Index) scoreQuery(q bm25Query) []bm25Hit {
	if ix == nil || ix.docCount == 0 || ix.avgLen == 0 || len(q.terms) == 0 {
		return nil
	}
	pos := make([]int32, ix.docCount)
	var hits []bm25Hit
	for ti, qt := range q.terms {
		posts := ix.postings[qt.term]
		if len(posts) == 0 {
			continue
		}
		idf := ix.idfForDF(len(posts))
		if idf == 0 {
			continue
		}
		coeff := qt.weight * idf * (textBM25K1 + 1)
		for _, p := range posts {
			d := int(p.doc)
			idx := pos[d] - 1
			if idx < 0 {
				idx = int32(len(hits))
				pos[d] = idx + 1
				hits = append(hits, bm25Hit{doc: p.doc})
			}
			denorm := textBM25K1 * (1 - textBM25B + textBM25B*float64(ix.lengths[d])/ix.avgLen)
			tf := float64(p.tf)
			hits[idx].score += coeff * tf / (tf + denorm)
			if ti < 64 {
				hits[idx].termMask |= 1 << uint(ti)
			} else {
				hits[idx].extraTerms = append(hits[idx].extraTerms, ti)
			}
		}
	}
	if len(hits) == 0 {
		return nil
	}
	for _, bh := range q.bigrams {
		for _, d := range ix.bigramPostings[bh] {
			if idx := pos[d] - 1; idx >= 0 && hits[idx].score > 0 {
				hits[idx].score *= textBigramBoost
				hits[idx].bigram = true
			}
		}
	}
	return hits
}

func appendUniqueTermIdx(dst []int, idx int) []int {
	for _, existing := range dst {
		if existing == idx {
			return dst
		}
	}
	return append(dst, idx)
}

func mergeTermEvidence(mask *uint64, extra *[]int, addMask uint64, addExtra []int) {
	*mask |= addMask
	for _, ti := range addExtra {
		*extra = appendUniqueTermIdx(*extra, ti)
	}
}

func evidenceTermCount(mask uint64, extra []int) int {
	return bits.OnesCount64(mask) + len(extra)
}

func hashBigram(a, b string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(a); i++ {
		h ^= uint64(a[i])
		h *= prime64
	}
	h ^= 0
	h *= prime64
	for i := 0; i < len(b); i++ {
		h ^= uint64(b[i])
		h *= prime64
	}
	return h
}

// queryWeights builds the weighted query vocabulary: exact tokens at full
// weight, plus the siblings the synonym clusters pull in at the reduced
// weight. A token already in the query keeps its full weight even if a
// sibling could have reached it.
func queryWeights(query []string, siblings map[string]map[string]bool) map[string]float64 {
	weights := map[string]float64{}
	for _, tok := range query {
		weights[tok] = 1.0
	}
	for _, tok := range query {
		for sibling := range siblings[tok] {
			if _, ok := weights[sibling]; !ok {
				weights[sibling] = textSynonymWeight
			}
		}
	}
	return weights
}

// idfScaledWeights reweights a query for topic-line selection by corpus
// rarity: the BM25 pass already scores rare terms higher, but the line
// picker summed raw query weights, so a line repeating common words beat
// the line carrying the rare name the query actually turned on. Scaling
// by the max IDF across the matcher's fields makes the
// topic line the rare-term line.
func idfScaledWeights(weights map[string]float64, indexes ...*bm25Index) map[string]float64 {
	if len(weights) == 0 {
		return weights
	}
	out := make(map[string]float64, len(weights))
	for term, w := range weights {
		idf := 0.0
		for _, ix := range indexes {
			if v := ix.idf(term); v > idf {
				idf = v
			}
		}
		out[term] = w * idf
	}
	return out
}

// bigramsOf collects the query's adjacent token pairs, in order: adjacent
// tokens after boilerplate is dropped, so "landing page" survives
// "design a landing page".
func bigramsOf(query []string) map[[2]string]bool {
	bigrams := map[[2]string]bool{}
	for i := 0; i+1 < len(query); i++ {
		bigrams[[2]string{query[i], query[i+1]}] = true
	}
	return bigrams
}

// queryTrigrams is the precomputed char-trigram index of a query, built once
// per query so scoring multiple candidate docs allocates nothing per doc.
type queryTrigrams struct {
	pos map[uint64]int
}

func newQueryTrigrams(query []string) queryTrigrams {
	pos := map[uint64]int{}
	for _, tok := range query {
		if len(tok) < 3 {
			k := trigramKey(tok)
			if _, ok := pos[k]; !ok {
				pos[k] = len(pos)
			}
			continue
		}
		for i := 0; i+3 <= len(tok); i++ {
			k := trigramKey(tok[i : i+3])
			if _, ok := pos[k]; !ok {
				pos[k] = len(pos)
			}
		}
	}
	return queryTrigrams{pos: pos}
}

func trigramKey(s string) uint64 {
	switch len(s) {
	case 1:
		return 1<<56 | uint64(s[0])
	case 2:
		return 2<<56 | uint64(s[0]) | uint64(s[1])<<8
	case 3:
		return 3<<56 | uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16
	default:
		const (
			offset64 = 14695981039346656037
			prime64  = 1099511628211
		)
		var h uint64 = offset64
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime64
		}
		return h
	}
}

// trigramOverlap is the share of the query's char trigrams that also appear
// in the given text.
func trigramOverlap(query []string, texts ...string) float64 {
	return trigramOverlapPrepared(newQueryTrigrams(query), texts...)
}

func trigramOverlapPrepared(qt queryTrigrams, texts ...string) float64 {
	total := len(qt.pos)
	if total == 0 {
		return 0
	}
	var hitMask uint64
	var extraHits map[int]struct{}
	matched := 0
	record := func(s string) {
		idx, ok := qt.pos[trigramKey(s)]
		if !ok {
			return
		}
		if idx < 64 {
			bit := uint64(1) << uint(idx)
			if hitMask&bit == 0 {
				hitMask |= bit
				matched++
			}
			return
		}
		if extraHits == nil {
			extraHits = map[int]struct{}{}
		}
		if _, seen := extraHits[idx]; !seen {
			extraHits[idx] = struct{}{}
			matched++
		}
	}
	for _, text := range texts {
		if matched == total {
			break
		}
		scanTokens(text, func(tok string) {
			if matched == total {
				return
			}
			if len(tok) < 3 {
				record(tok)
				return
			}
			for i := 0; i+3 <= len(tok); i++ {
				record(tok[i : i+3])
			}
		})
	}
	return float64(matched) / float64(total)
}

func charTrigrams(tok string) []string {
	if len(tok) < 3 {
		return []string{tok}
	}
	grams := make([]string, 0, len(tok)-2)
	for i := 0; i+3 <= len(tok); i++ {
		grams = append(grams, tok[i:i+3])
	}
	return grams
}

// textStopwords is the boilerplate an objective or message carries
// ("create a", "build me a", "set up") that says nothing about what fits.
var textStopwords = map[string]bool{
	"a": true, "an": true, "add": true, "and": true, "be": true, "build": true,
	"create": true, "do": true, "for": true, "get": true, "help": true, "i": true,
	"in": true, "is": true, "it": true, "just": true, "make": true, "me": true, "my": true,
	"need": true, "new": true, "now": true, "of": true, "on": true, "or": true, "please": true, "run": true,
	"set": true, "should": true, "that": true, "the": true, "this": true,
	"to": true, "try": true, "up": true, "use": true, "using": true, "want": true, "with": true,
}

// foldSuffix folds the common plural and verb endings so "pages", "page" and
// "page's" match, and "designing" matches "design". A handful of rules beats
// pulling in a stemmer; the char trigrams cover the residue.
func foldSuffix(tok string) string {
	if len(tok) <= 3 {
		return tok
	}
	switch {
	case strings.HasSuffix(tok, "ies") && len(tok) > 4:
		return tok[:len(tok)-3] + "y"
	case strings.HasSuffix(tok, "sses") || strings.HasSuffix(tok, "shes") ||
		strings.HasSuffix(tok, "ches") || strings.HasSuffix(tok, "xes") ||
		strings.HasSuffix(tok, "zes"):
		return tok[:len(tok)-2]
	case strings.HasSuffix(tok, "ing") && len(tok) > 5:
		stem := tok[:len(tok)-3]
		return trimDoubled(stem)
	case strings.HasSuffix(tok, "ed") && len(tok) > 4:
		return trimDoubled(tok[:len(tok)-2])
	case strings.HasSuffix(tok, "s") && !strings.HasSuffix(tok, "ss") && !strings.HasSuffix(tok, "us"):
		return tok[:len(tok)-1]
	}
	return tok
}

// trimDoubled undoes the doubling a verb picks up before -ing and -ed
// (running -> run, planned -> plan) without touching real double letters
// further in (falling -> fall is fine, calling -> call too).
func trimDoubled(stem string) string {
	n := len(stem)
	if n > 3 && stem[n-1] == stem[n-2] && !strings.HasSuffix(stem, "ll") {
		return stem[:n-1]
	}
	return stem
}

// splitCamel breaks an identifier into its words at the lower-to-upper and
// acronym-end boundaries, so "LandingPageKit" matches "landing page".
func splitCamel(word string) []string {
	runes := []rune(word)
	if len(runes) < 3 {
		return []string{word}
	}
	parts := []string{}
	start := 0
	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]) ||
			(i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			parts = append(parts, string(runes[start:i]))
			start = i
		}
	}
	parts = append(parts, string(runes[start:]))
	return parts
}

func emitToken(part string, yield func(string)) {
	tok := strings.ToLower(part)
	if textStopwords[tok] {
		return
	}
	tok = foldSuffix(tok)
	if tok == "" {
		return
	}
	yield(tok)
}

func scanCamelASCII(word string, yield func(string)) {
	if len(word) < 3 {
		emitToken(word, yield)
		return
	}
	isUpper := func(b byte) bool { return b >= 'A' && b <= 'Z' }
	isLower := func(b byte) bool { return b >= 'a' && b <= 'z' }
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	start := 0
	for i := 1; i < len(word); i++ {
		if isUpper(word[i]) && (isLower(word[i-1]) || isDigit(word[i-1]) ||
			(i+1 < len(word) && isLower(word[i+1]))) {
			emitToken(word[start:i], yield)
			start = i
		}
	}
	emitToken(word[start:], yield)
}

func scanWordTokens(word string, ascii bool, yield func(string)) {
	if ascii {
		scanCamelASCII(word, yield)
		return
	}
	for _, part := range splitCamel(word) {
		emitToken(part, yield)
	}
}

// scanTokens streams normalized tokens from s without allocating a full
// token slice.
func scanTokens(s string, yield func(string)) {
	wordStart := -1
	wordASCII := true
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			isWord := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
			if isWord {
				if wordStart < 0 {
					wordStart = i
					wordASCII = true
				}
			} else if wordStart >= 0 {
				scanWordTokens(s[wordStart:i], wordASCII, yield)
				wordStart = -1
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if wordStart < 0 {
				wordStart = i
			}
			wordASCII = false
		} else if wordStart >= 0 {
			scanWordTokens(s[wordStart:i], wordASCII, yield)
			wordStart = -1
		}
		i += size
	}
	if wordStart >= 0 {
		scanWordTokens(s[wordStart:], wordASCII, yield)
	}
}

// tokenizeText lowercases, splits on punctuation and camelCase boundaries,
// drops the boilerplate words and folds the suffixes. It is the one
// tokenizer both the query and the corpus go through, so they meet in the
// same normalized space.
func tokenizeText(s string) []string {
	var tokens []string
	scanTokens(s, func(tok string) {
		tokens = append(tokens, tok)
	})
	return tokens
}

// The shared matcher core: memory and note matching are one algorithm
// over two fields (a high field and a low field) with per-corpus field
// weights, filters, adjustments and caps. Query preparation, candidate
// accumulation and the evidence gates live here once; each matcher
// keeps only what genuinely differs.

// matchQuery is a prepared primary/secondary query: tokens, weights
// and BM25 query forms.
type matchQuery struct {
	primary          []string
	secondary        []string
	primaryWeights   map[string]float64
	secondaryWeights map[string]float64
	primaryQuery     bm25Query
	secondaryQuery   bm25Query
}

func prepareMatchQuery(q MemoryQuery) (matchQuery, bool) {
	mq := matchQuery{
		primary:   tokenizeText(q.Primary),
		secondary: tokenizeText(q.Secondary),
	}
	if len(mq.primary) == 0 && len(mq.secondary) == 0 {
		return mq, false
	}
	mq.primaryWeights = queryWeights(mq.primary, memorySynonymSiblings)
	mq.primaryQuery = newBM25Query(mq.primaryWeights, bigramsOf(mq.primary))
	if len(mq.secondary) > 0 {
		mq.secondaryWeights = queryWeights(mq.secondary, memorySynonymSiblings)
		mq.secondaryQuery = newBM25Query(mq.secondaryWeights, nil)
	}
	return mq, true
}

// topicWeights is the IDF-scaled weights topic lines are scored by.
func (mq matchQuery) topicWeights(high, low *bm25Index) (primary, secondary map[string]float64) {
	primary = idfScaledWeights(mq.primaryWeights, high, low)
	if len(mq.secondaryWeights) > 0 {
		secondary = idfScaledWeights(mq.secondaryWeights, high, low)
	}
	return primary, secondary
}

// matchCandidate accumulates one document's primary and secondary
// evidence separately, so boilerplate context words cannot combine
// with a single common primary word to pass the gate, while a rich
// secondary context still carries short follow-up prompts.
type matchCandidate struct {
	doc            uint32
	primaryScore   float64
	secondaryScore float64
	primaryMask    uint64
	primaryExtra   []int
	primaryBigram  bool
	// primaryInHigh records a full-weight primary term matched in the
	// high field; the note gate counts it, the memory gate does not.
	primaryInHigh  bool
	entity         bool
	secondaryMask  uint64
	secondaryExtra []int
}

// collectCandidates accumulates candidates in a fixed order (high
// primary, low primary, high secondary, low secondary, entity hits):
// candidate creation order is observable through sort ties, so it is
// part of the contract, not an implementation detail.
func collectCandidates(docCount int, high, low *bm25Index, highWeight, lowWeight float64, mq matchQuery, entities entityIndex, primaryText string) []matchCandidate {
	pos := make([]int32, docCount)
	var candidates []matchCandidate
	candFor := func(doc uint32) *matchCandidate {
		idx := pos[doc] - 1
		if idx < 0 {
			idx = int32(len(candidates))
			pos[doc] = idx + 1
			candidates = append(candidates, matchCandidate{doc: doc})
		}
		return &candidates[idx]
	}
	for _, h := range high.scoreQuery(mq.primaryQuery) {
		c := candFor(h.doc)
		c.primaryScore += highWeight * h.score
		mergeTermEvidence(&c.primaryMask, &c.primaryExtra, h.termMask, h.extraTerms)
		if h.bigram {
			c.primaryBigram = true
		}
		if hasExactPrimaryHit(h.termMask, h.extraTerms, mq.primaryQuery.terms) {
			c.primaryInHigh = true
		}
	}
	for _, h := range low.scoreQuery(mq.primaryQuery) {
		c := candFor(h.doc)
		c.primaryScore += lowWeight * h.score
		mergeTermEvidence(&c.primaryMask, &c.primaryExtra, h.termMask, h.extraTerms)
		if h.bigram {
			c.primaryBigram = true
		}
	}
	if len(mq.secondary) > 0 {
		for _, h := range high.scoreQuery(mq.secondaryQuery) {
			c := candFor(h.doc)
			c.secondaryScore += highWeight * memoryContextWeight * h.score
			mergeTermEvidence(&c.secondaryMask, &c.secondaryExtra, h.termMask, h.extraTerms)
		}
		for _, h := range low.scoreQuery(mq.secondaryQuery) {
			c := candFor(h.doc)
			c.secondaryScore += lowWeight * memoryContextWeight * h.score
			mergeTermEvidence(&c.secondaryMask, &c.secondaryExtra, h.termMask, h.extraTerms)
		}
	}
	// A query carrying a document's rare name surfaces it through the
	// entity index even when the single shared token cannot clear the
	// evidence gate on a small corpus.
	for _, key := range queryEntityKeys(primaryText) {
		for _, docIdx := range entities[key] {
			c := candFor(uint32(docIdx))
			if !c.entity {
				c.primaryScore += entityHitScore
			}
			c.entity = true
		}
	}
	return candidates
}

// gates applies the evidence gate: primary evidence passes on an
// entity hit, a bigram, two matched terms, or one rare or decisive
// term; secondary evidence carries a short follow-up the same way,
// minus the entity and bigram routes. highFieldGate additionally
// counts a full-weight primary hit in the high field (the note
// matcher's slug/meta rule).
func (c *matchCandidate) gates(mq matchQuery, high, low *bm25Index, highFieldGate bool) (primaryOK, secondaryCarry bool) {
	primaryOK = c.entity || c.primaryBigram ||
		(highFieldGate && c.primaryInHigh) ||
		evidenceTermCount(c.primaryMask, c.primaryExtra) >= 2 ||
		singleRareTerm(high, low, c.primaryMask, c.primaryExtra, mq.primaryQuery.terms) ||
		singleStrongTerm(high, low, c.primaryMask, c.primaryExtra, mq.primaryQuery.terms, c.primaryScore)
	secondaryCarry = len(mq.secondary) > 0 &&
		(evidenceTermCount(c.secondaryMask, c.secondaryExtra) >= 2 ||
			singleRareTerm(high, low, c.secondaryMask, c.secondaryExtra, mq.secondaryQuery.terms) ||
			singleStrongTerm(high, low, c.secondaryMask, c.secondaryExtra, mq.secondaryQuery.terms, c.secondaryScore))
	return primaryOK, secondaryCarry
}

func hasExactPrimaryHit(mask uint64, extra []int, terms []queryTerm) bool {
	for i, qt := range terms {
		if qt.weight < 1.0 {
			continue
		}
		if i < 64 {
			if mask&(uint64(1)<<uint(i)) != 0 {
				return true
			}
			continue
		}
		for _, idx := range extra {
			if idx == i {
				return true
			}
		}
	}
	return false
}

func firstEvidenceTermIndex(mask uint64, extra []int) int {
	if mask != 0 {
		for i := 0; i < 64; i++ {
			if mask&(uint64(1)<<uint(i)) != 0 {
				return i
			}
		}
	}
	if len(extra) > 0 {
		return extra[0]
	}
	return -1
}

// singleStrongTerm is the gate's middle escape: one full-weight term
// that is not rare enough for the identifier bar still names the
// document when its own field score is decisive and the term is
// uncommon rather than boilerplate. The tiny-corpus case stays silent
// because a word shared by a handful of documents never clears
// textStrongTermIDF there.
func singleStrongTerm(high, low *bm25Index, mask uint64, extra []int, terms []queryTerm, score float64) bool {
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
	idf := high.idf(qt.term)
	if other := low.idf(qt.term); other > idf {
		idf = other
	}
	return idf >= textStrongTermIDF
}

// singleRareTerm is the evidence gate's escape hatch: with exactly one
// matched term, the match passes only when that term is rare across
// the corpus (a lone identifier or filename, not a shared word) and
// entered the query at full weight, not as a synonym's softer sibling.
func singleRareTerm(high, low *bm25Index, mask uint64, extra []int, terms []queryTerm) bool {
	if evidenceTermCount(mask, extra) != 1 {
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
	return high.idf(qt.term) >= textRareTermIDF || low.idf(qt.term) >= textRareTermIDF
}
