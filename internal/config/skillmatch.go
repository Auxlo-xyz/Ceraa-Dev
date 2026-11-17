package config

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Skill recommendation. When a run creates a goal, the coordinator matches the
// goal's objective against the skills installed under SkillsDir and, if one
// fits well enough, offers it to the model on the next tool result. The
// matching here is deliberately deterministic and dependency-free: a short
// objective (5-25 words) against 10-100 short skill blurbs is a lexical
// problem, and an embedding model would add multi-megabyte binaries and
// two orders of magnitude of latency for nothing this corpus needs.
//
// Three signals carry it: a field-weighted BM25 over the skill's name, tags
// and about blurb; a bonus for query bigrams ("landing page") that appear
// intact in a skill's text; and deterministic synonym expansion to bridge the
// vocabulary gap between what the model writes ("design a landing page") and
// what a skill's author wrote ("frontend web UIs and hero sections"). A char
// trigram overlap breaks ties between partial words (auth / authentication),
// and a strict floor keeps the noise out: when nothing fits, the
// recommendation stays silent.

// SkillDoc is one installed skill, loaded far enough to be matched against a
// goal objective: the folder name, its about blurb, any trigger phrases its
// author listed in frontmatter, and the readable text of SKILL.md's opening.
type SkillDoc struct {
	Name  string
	About string
	Tags  []string
	Path  string
	Body  string
}

// skillFrontmatter is the optional YAML block at the top of a SKILL.md. about
// overrides the first-line fallback; triggers and tags are spellings of the
// same idea, so both are accepted.
type skillFrontmatter struct {
	About    string   `yaml:"about"`
	Triggers []string `yaml:"triggers"`
	Tags     []string `yaml:"tags"`
}

var (
	skillIndexMu    sync.Mutex
	skillIndexDir   string
	skillIndexStamp time.Time
	skillIndexDocs  []SkillDoc
)

// LoadSkillDocs returns every installed skill. The index is cached on the
// skills directory's mtime, so repeated loads inside one run touch no disk
// and a directory that gains or loses a skill reloads.
func LoadSkillDocs() []SkillDoc {
	dir := SkillsDir()
	var stamp time.Time
	if fi, err := os.Stat(dir); err == nil {
		stamp = fi.ModTime()
	}
	skillIndexMu.Lock()
	defer skillIndexMu.Unlock()
	if skillIndexDir == dir && skillIndexStamp.Equal(stamp) && skillIndexDocs != nil {
		return skillIndexDocs
	}
	docs := readSkillDocs(dir)
	skillIndexDir, skillIndexStamp, skillIndexDocs = dir, stamp, docs
	return docs
}

// readSkillDocs walks the skills directory. A skill is a folder holding a
// SKILL.md, same rule ListSkills uses; anything else is not a skill.
func readSkillDocs(dir string) []SkillDoc {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	docs := []SkillDoc{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name(), "SKILL.md"))
		if err != nil {
			continue
		}
		docs = append(docs, newSkillDoc(dir, entry.Name(), raw))
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].Name < docs[j].Name })
	return docs
}

// newSkillDoc splits a SKILL.md into its frontmatter and its body. A skill
// written without frontmatter still gets an about blurb: the same first
// meaningful line the UIs show.
func newSkillDoc(dir, name string, raw []byte) SkillDoc {
	doc := SkillDoc{Name: name, Path: filepath.Join(dir, name, "SKILL.md")}
	body := string(raw)
	if strings.HasPrefix(body, "---\n") {
		rest := body[4:]
		if end := strings.Index(rest, "\n---"); end >= 0 {
			var fm skillFrontmatter
			if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err == nil {
				doc.About = strings.TrimSpace(fm.About)
				doc.Tags = append(doc.Tags, fm.Tags...)
				doc.Tags = append(doc.Tags, fm.Triggers...)
			}
			body = rest[end+4:]
		}
	}
	if doc.About == "" {
		doc.About = firstSkillLine(raw)
	}
	doc.Body = skillBodyText(body)
	return doc
}

// skillBodyText keeps the readable part of a SKILL.md body for matching: the
// section headings and the opening paragraph. That is where a skill's own
// vocabulary lives; command listings further down would only dilute it.
func skillBodyText(body string) string {
	var headings, para []string
	paraOpen, paraDone := false, false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			headings = append(headings, strings.TrimSpace(strings.TrimLeft(trimmed, "#")))
			paraOpen = false
			continue
		}
		if trimmed == "" {
			if paraOpen {
				paraDone = true
			}
			continue
		}
		if !paraDone {
			paraOpen = true
			para = append(para, trimmed)
		}
	}
	text := strings.Join(headings, "\n")
	if len(para) > 0 {
		if text != "" {
			text += "\n"
		}
		text += strings.Join(para, "\n")
	}
	return text
}

// skillStopwords is the boilerplate a goal objective carries ("create a",
// "build me a", "set up") that says nothing about which skill fits.
var skillStopwords = map[string]bool{
	"a": true, "an": true, "add": true, "and": true, "be": true, "build": true,
	"create": true, "for": true, "get": true, "help": true, "i": true,
	"in": true, "is": true, "it": true, "make": true, "me": true, "my": true,
	"need": true, "new": true, "of": true, "on": true, "or": true, "please": true,
	"set": true, "should": true, "that": true, "the": true, "this": true,
	"to": true, "up": true, "use": true, "using": true, "want": true, "with": true,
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

// skillSynonymClusters are small curated equivalence sets bridging the words
// a goal uses to the words a skill's blurb uses. Exact tokens count full
// weight; siblings a query token pulls in count at 0.6.
var skillSynonymClusters = [][]string{
	{"landing", "homepage", "hero", "storefront", "webpage", "web", "frontend", "site", "page", "website"},
	{"deploy", "release", "docker", "cloudflare", "ci", "pipeline", "ship", "rollout"},
	{"auth", "oauth", "login", "jwt", "session", "signin", "credential"},
	{"test", "testing", "spec", "unit", "coverage", "assert"},
	{"api", "client", "endpoint", "rest", "graphql", "http"},
	{"database", "db", "sql", "schema", "migration", "migrate"},
	{"bot", "telegram", "whatsapp", "chat", "messaging"},
	{"mail", "email", "smtp", "imap", "inbox"},
	{"scrape", "crawl", "spider", "fetch", "download"},
	{"pdf", "document", "doc", "report"},
	{"deploy", "release", "build", "package"},
	{"scrape", "inspect", "search", "grep"},
}

// skillSynonymSiblings maps each cluster term to its siblings, flattened once.
var skillSynonymSiblings = buildSynonymSiblings()

func buildSynonymSiblings() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, cluster := range skillSynonymClusters {
		// Cluster terms are stored folded, the same way query tokens end up,
		// so "landing" in a cluster meets a query's "landing" after both fold
		// to the same stem.
		folded := map[string]bool{}
		for _, term := range cluster {
			folded[foldSuffix(strings.ToLower(term))] = true
		}
		for term := range folded {
			siblings, ok := out[term]
			if !ok {
				siblings = map[string]bool{}
				out[term] = siblings
			}
			for other := range folded {
				if other != term {
					siblings[other] = true
				}
			}
		}
	}
	return out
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

// tokenizeSkillText lowercases, splits on punctuation and camelCase
// boundaries, drops the boilerplate words and folds the suffixes. It is the
// one tokenizer both the query and the skills go through, so they meet in the
// same normalized space.
func tokenizeSkillText(s string) []string {
	words := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	tokens := []string{}
	for _, word := range words {
		for _, part := range splitCamel(word) {
			tok := strings.ToLower(part)
			if skillStopwords[tok] {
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

// Field weights. The name and the author's own trigger phrases are the
// highest-precision signal about what a skill is for; the about blurb is the
// prose that usually names the intent; the SKILL.md opening is the long tail.
const (
	skillFieldWeightName  = 2.75
	skillFieldWeightAbout = 1.5
	skillFieldWeightBody  = 1.0

	// Short-text BM25: a slightly lower length normalization than the default
	// so a two-word about blurb is not penalized against a paragraph.
	skillBM25K1 = 1.2
	skillBM25B  = 0.4

	// A query bigram ("landing page") found intact in a field multiplies that
	// field's score: two adjacent words are intent, one shared word is noise.
	skillBigramBoost = 1.5

	// Char trigram overlap breaks ties between compound and partial words
	// (auth vs authentication) at a weight too small to rank on its own.
	skillTrigramWeight = 0.08

	// Siblings pulled in through the synonym clusters count at this fraction
	// of an exact match.
	skillSynonymWeight = 0.6

	// minSkillMatchScore is the confidence floor. Below it the match is a
	// coincidence of boilerplate, and silence beats a wrong recommendation.
	minSkillMatchScore = 0.35
)

// matchEvidence is what a document matched with, kept beside the score
// because the floor alone cannot separate signal from coincidence: the score
// of one shared mid-frequency word scales with corpus size (idf grows with
// N), so a recommendation always has to carry more than that.
//
// A match passes when it shows any of:
//   - a query bigram found intact somewhere in the skill ("landing page"),
//   - a hit in the name or trigger field, the highest-precision signal (a
//     skill literally named what the goal asks for),
//   - two or more distinct terms matched anywhere.
type matchEvidence struct {
	terms  map[string]bool
	bigram bool
	inName bool
}

// SkillMatch is one scored candidate.
type SkillMatch struct {
	Skill SkillDoc
	Score float64
}

// MatchSkills scores the objective against the installed skills and returns
// the best fits, highest first, capped at two and cut at the confidence
// floor. An empty result means nothing fit well enough to recommend.
func MatchSkills(objective string) []SkillMatch {
	return ScoreSkills(objective, LoadSkillDocs())
}

// ScoreSkills is MatchSkills against an explicit corpus, so tests can pin the
// ranking without a skills directory on disk.
func ScoreSkills(objective string, docs []SkillDoc) []SkillMatch {
	query := tokenizeSkillText(objective)
	if len(query) == 0 || len(docs) == 0 {
		return nil
	}

	// The query vocabulary: exact tokens at full weight, plus the siblings the
	// synonym clusters pull in at the reduced weight. A token already in the
	// query keeps its full weight even if a sibling could have reached it.
	weights := map[string]float64{}
	for _, tok := range query {
		weights[tok] = 1.0
	}
	for _, tok := range query {
		for sibling := range skillSynonymSiblings[tok] {
			if _, ok := weights[sibling]; !ok {
				weights[sibling] = skillSynonymWeight
			}
		}
	}

	// Bigrams of the query, in order: adjacent tokens after boilerplate is
	// dropped, so "landing page" survives "design a landing page".
	bigrams := map[[2]string]bool{}
	for i := 0; i+1 < len(query); i++ {
		bigrams[[2]string{query[i], query[i+1]}] = true
	}

	newField := func(weight float64, pick func(SkillDoc) []string) *skillFieldIndex {
		f := &skillFieldIndex{weight: weight, df: map[string]int{}}
		for _, doc := range docs {
			toks := pick(doc)
			f.tokens = append(f.tokens, toks)
			f.lengths = append(f.lengths, float64(len(toks)))
			f.avgLen += float64(len(toks))
			seen := map[string]bool{}
			for _, tok := range toks {
				if !seen[tok] {
					seen[tok] = true
					f.df[tok]++
				}
			}
		}
		f.avgLen /= float64(len(docs))
		return f
	}
	nameField := newField(skillFieldWeightName, func(d SkillDoc) []string {
		return tokenizeSkillText(d.Name + " " + strings.Join(d.Tags, " "))
	})
	nameField.isName = true
	aboutField := newField(skillFieldWeightAbout, func(d SkillDoc) []string {
		return tokenizeSkillText(d.About)
	})
	bodyField := newField(skillFieldWeightBody, func(d SkillDoc) []string {
		return tokenizeSkillText(d.Body)
	})

	bm25 := func(f *skillFieldIndex, docIdx int, ev *matchEvidence) float64 {
		tf := map[string]int{}
		for _, tok := range f.tokens[docIdx] {
			tf[tok]++
		}
		if len(tf) == 0 {
			return 0
		}
		for tok := range tf {
			if _, wanted := weights[tok]; wanted {
				ev.terms[tok] = true
				if f.isName {
					ev.inName = true
				}
			}
		}
		length := f.lengths[docIdx]
		denorm := f.k1Denom(length, f.avgLen)
		score := 0.0
		for term, qw := range weights {
			count := tf[term]
			if count == 0 {
				continue
			}
			df := f.df[term]
			if df == 0 {
				continue
			}
			idf := math.Log(1 + (float64(len(docs))-float64(df)+0.5)/(float64(df)+0.5))
			score += qw * idf * float64(count) * (skillBM25K1 + 1) / (float64(count) + denorm)
		}
		// A query bigram found intact in this field is high-precision intent.
		for pair := range bigrams {
			for i := 0; i+1 < len(f.tokens[docIdx]); i++ {
				if f.tokens[docIdx][i] == pair[0] && f.tokens[docIdx][i+1] == pair[1] {
					score *= skillBigramBoost
					ev.bigram = true
					break
				}
			}
		}
		return score
	}

	matches := []SkillMatch{}
	for i, doc := range docs {
		ev := matchEvidence{terms: map[string]bool{}}
		score := nameField.weight*bm25(nameField, i, &ev) +
			aboutField.weight*bm25(aboutField, i, &ev) +
			bodyField.weight*bm25(bodyField, i, &ev)
		if score <= 0 {
			continue
		}
		score += skillTrigramWeight * trigramOverlap(query, doc)
		if score >= minSkillMatchScore && (ev.bigram || ev.inName || len(ev.terms) >= 2) {
			matches = append(matches, SkillMatch{Skill: doc, Score: score})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Skill.Name < matches[j].Skill.Name
	})
	if len(matches) > 2 {
		matches = matches[:2]
	}
	return matches
}

// skillFieldIndex is one scored field of the corpus, pre-tokenized per doc
// with its document frequencies, so a run's repeated matches do no rework.
type skillFieldIndex struct {
	weight  float64
	isName  bool
	tokens  [][]string // per doc
	lengths []float64
	avgLen  float64
	df      map[string]int
}

// k1Denom is BM25's length-normalization denominator term.
func (f *skillFieldIndex) k1Denom(length, avgLen float64) float64 {
	return skillBM25K1 * (1 - skillBM25B + skillBM25B*length/avgLen)
}

// trigramOverlap is the share of the query's char trigrams that also appear
// in the skill's text, over name, about and body.
func trigramOverlap(query []string, doc SkillDoc) float64 {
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
	for _, text := range []string{doc.Name, doc.About, doc.Body} {
		for _, tok := range tokenizeSkillText(text) {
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
