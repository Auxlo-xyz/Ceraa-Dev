package config

import (
	"math"
	"strings"
	"unicode"
)

// The shared lexical scoring core behind the memory matcher and the skill
// matcher. Both score short prose deterministically, with no embeddings: a
// BM25 pass over pre-tokenized documents, a bigram boost for query phrases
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
)

// matchEvidence is what a document matched with, kept beside the score
// because the floor alone cannot separate signal from coincidence: the
// score of one shared mid-frequency word scales with corpus size (idf grows
// with N), so a surfaced match always has to carry more than that. inName
// is the skill matcher's extra gate: a hit in the skill's own name or
// trigger field is the highest-precision signal there is.
type matchEvidence struct {
	terms  map[string]bool
	bigram bool
	inName bool
}

func newEvidence() matchEvidence {
	return matchEvidence{terms: map[string]bool{}}
}

// absorb folds another field's evidence into this one, so a document scored
// across several fields reports what matched anywhere in it.
func (e *matchEvidence) absorb(other matchEvidence) {
	for tok := range other.terms {
		e.terms[tok] = true
	}
	if other.bigram {
		e.bigram = true
	}
}

// bm25Index is one scored field of a corpus: every document pre-tokenized
// once, with its document frequencies, so repeated matches do no rework.
type bm25Index struct {
	tokens  [][]string
	lengths []float64
	avgLen  float64
	df      map[string]int
}

// newBM25Index tokenizes every document once.
func newBM25Index(texts []string) *bm25Index {
	ix := &bm25Index{df: map[string]int{}}
	for _, text := range texts {
		toks := tokenizeText(text)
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
	if len(texts) > 0 {
		ix.avgLen /= float64(len(texts))
	}
	return ix
}

// size is the number of documents in the corpus.
func (ix *bm25Index) size() int {
	return len(ix.tokens)
}

// idf is the term's inverse document frequency, the rarity statistic both
// the BM25 scoring and the evidence gate's single-term escape read, so the
// two can never disagree about how rare a term is.
func (ix *bm25Index) idf(term string) float64 {
	df := ix.df[term]
	if df == 0 || ix.size() == 0 {
		return 0
	}
	return math.Log(1 + (float64(ix.size())-float64(df)+0.5)/(float64(df)+0.5))
}

// scoreDoc scores one document against the weighted query vocabulary: the
// BM25 term pass, then the bigram boost when a query bigram is found intact.
// Terms and bigram hits land in ev so the caller can apply its evidence
// gate. Zero means the document shares no weighted term with the query.
func (ix *bm25Index) scoreDoc(docIdx int, weights map[string]float64, bigrams map[[2]string]bool, ev *matchEvidence) float64 {
	toks := ix.tokens[docIdx]
	if len(toks) == 0 {
		return 0
	}
	tf := map[string]int{}
	for _, tok := range toks {
		tf[tok]++
		if _, wanted := weights[tok]; wanted {
			ev.terms[tok] = true
		}
	}
	denorm := textBM25K1 * (1 - textBM25B + textBM25B*ix.lengths[docIdx]/ix.avgLen)
	score := 0.0
	for term, qw := range weights {
		count := tf[term]
		if count == 0 {
			continue
		}
		idf := ix.idf(term)
		if idf == 0 {
			continue
		}
		score += qw * idf * float64(count) * (textBM25K1 + 1) / (float64(count) + denorm)
	}
	if score <= 0 {
		return 0
	}
	for pair := range bigrams {
		for j := 0; j+1 < len(toks); j++ {
			if toks[j] == pair[0] && toks[j+1] == pair[1] {
				score *= textBigramBoost
				ev.bigram = true
				break
			}
		}
	}
	return score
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

// trigramOverlap is the share of the query's char trigrams that also appear
// in the given text.
func trigramOverlap(query []string, texts ...string) float64 {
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
	for _, text := range texts {
		for _, tok := range tokenizeText(text) {
			for _, g := range charTrigrams(tok) {
				dgrams[g] = true
			}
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

func charTrigrams(tok string) []string {
	if len(tok) < 3 {
		return []string{tok}
	}
	grams := []string{}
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

// tokenizeText lowercases, splits on punctuation and camelCase boundaries,
// drops the boilerplate words and folds the suffixes. It is the one
// tokenizer both the query and the corpus go through, so they meet in the
// same normalized space.
func tokenizeText(s string) []string {
	words := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	tokens := []string{}
	for _, word := range words {
		for _, part := range splitCamel(word) {
			tok := strings.ToLower(part)
			if textStopwords[tok] {
				continue
			}
			tok = foldSuffix(tok)
			if tok == "" {
				continue
			}
			tokens = append(tokens, tok)
		}
	}
	return tokens
}
