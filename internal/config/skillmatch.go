package config

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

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
	{"bot", "telegram", "chat", "messaging"},
	{"mail", "email", "smtp", "imap", "inbox"},
	{"scrape", "crawl", "spider", "fetch", "download"},
	{"pdf", "document", "doc", "report"},
	{"deploy", "release", "build", "package"},
	{"scrape", "inspect", "search", "grep"},
}

// skillSynonymSiblings maps each cluster term to its siblings, flattened once.
var skillSynonymSiblings = buildSynonymSiblings(skillSynonymClusters)

func buildSynonymSiblings(clusters [][]string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, cluster := range clusters {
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

// Field weights. The name and the author's own trigger phrases are the
// highest-precision signal about what a skill is for; the about blurb is the
// prose that usually names the intent; the SKILL.md opening is the long tail.
const (
	skillFieldWeightName  = 2.75
	skillFieldWeightAbout = 1.5
	skillFieldWeightBody  = 1.0
)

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
	query := tokenizeText(objective)
	if len(query) == 0 || len(docs) == 0 {
		return nil
	}
	weights := queryWeights(query, skillSynonymSiblings)
	bigrams := bigramsOf(query)
	q := newBM25Query(weights, bigrams)
	newField := func(weight float64, isName bool, pick func(SkillDoc) string) *skillFieldIndex {
		texts := make([]string, len(docs))
		for i, doc := range docs {
			texts[i] = pick(doc)
		}
		return &skillFieldIndex{weight: weight, isName: isName, bm25Index: newBM25Index(texts)}
	}
	nameField := newField(skillFieldWeightName, true, func(d SkillDoc) string {
		return d.Name + " " + strings.Join(d.Tags, " ")
	})
	aboutField := newField(skillFieldWeightAbout, false, func(d SkillDoc) string {
		return d.About
	})
	bodyField := newField(skillFieldWeightBody, false, func(d SkillDoc) string {
		return d.Body
	})
	type skillCand struct {
		doc        uint32
		score      float64
		termMask   uint64
		extraTerms []int
		bigram     bool
		inName     bool
	}
	pos := make([]int32, len(docs))
	var cands []skillCand
	foldField := func(f *skillFieldIndex) {
		for _, h := range f.scoreQuery(q) {
			idx := pos[h.doc] - 1
			if idx < 0 {
				idx = int32(len(cands))
				pos[h.doc] = idx + 1
				cands = append(cands, skillCand{doc: h.doc})
			}
			c := &cands[idx]
			c.score += f.weight * h.score
			mergeTermEvidence(&c.termMask, &c.extraTerms, h.termMask, h.extraTerms)
			if h.bigram {
				c.bigram = true
			}
			if f.isName && (h.termMask != 0 || len(h.extraTerms) > 0) {
				c.inName = true
			}
		}
	}
	foldField(nameField)
	foldField(aboutField)
	foldField(bodyField)
	qGrams := newQueryTrigrams(query)
	matches := []SkillMatch{}
	for _, c := range cands {
		if c.score <= 0 || c.score+textTrigramWeight < textMinMatchScore {
			continue
		}
		if !c.bigram && !c.inName && evidenceTermCount(c.termMask, c.extraTerms) < 2 {
			continue
		}
		doc := docs[c.doc]
		score := c.score + textTrigramWeight*trigramOverlapPrepared(qGrams, doc.Name, doc.About, doc.Body)
		if score >= textMinMatchScore {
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

// skillFieldIndex is one scored field of the corpus (name, about or body),
// pre-tokenized per doc with its document frequencies, so a run's repeated
// matches do no rework. The scoring itself is the shared bm25Index.
type skillFieldIndex struct {
	weight float64
	isName bool
	*bm25Index
}
