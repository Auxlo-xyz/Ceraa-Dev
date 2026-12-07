package config

import (
	"regexp"
	"strings"
)

// The generic entity index. A bare proper noun in a short follow-up ("Minara",
// a project name, a hostname) is the query lexical scoring handles worst: one
// shared token against a one-word query, subject to the evidence gate's
// rarity bars, which a small corpus cannot clear. This index names the rare,
// identifier-like tokens of every document up front, so a query that carries
// one of those names surfaces the document through the index rather than
// through token overlap. Nothing here is project-specific: candidates come
// from shape (capitalized, camelCase, acronym, digit- or separator-bearing,
// backticked) filtered by corpus rarity, so any user's names index the same
// way and no name list lives in code.

// entityHitScore is the primary score an entity hit contributes on its own,
// above the confidence floor and below what a decisive lexical hit earns, so
// an entity match surfaces without outranking real multi-term evidence.
const entityHitScore = 0.75

// entityIndex maps a normalized entity key to the documents containing it,
// in document order.
type entityIndex map[string][]int

var (
	entityBacktickRe = regexp.MustCompile("`([^`]+)`")
	entityRawWordRe  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9]*(?:[._/-][A-Za-z0-9]+)*`)
)

// entityStopwords are capitalized words that are structure, not names: the
// memory template's own headings and the goal-lock boilerplate. They would
// otherwise index on rarity in a small corpus. The shared textStopwords
// table covers ordinary English starters on top of this list.
var entityStopwords = map[string]bool{
	"objective": true, "progress": true, "inflight": true, "blocked": true,
	"errors": true, "fixes": true, "consistent": true, "remarks": true,
	"relevant": true, "decisions": true, "next": true, "steps": true,
	"handoff": true, "design": true, "lessons": true, "learnt": true,
	"findings": true, "summary": true, "goal": true, "lock": true,
	"carry": true, "verbatim": true, "completed": true, "active": true,
	"paused": true,
}

// buildEntityIndex indexes the identifier-like tokens of docTexts, keeping
// only keys rare enough across the corpus to name a document: a key in more
// than roughly one document in twelve is vocabulary, not a name.
func buildEntityIndex(docTexts [][]string) entityIndex {
	df := map[string]int{}
	perDoc := make([]map[string]bool, len(docTexts))
	for i, texts := range docTexts {
		keys := docEntities(texts)
		perDoc[i] = keys
		for k := range keys {
			df[k]++
		}
	}
	maxDF := len(docTexts) / 12
	if maxDF < 2 {
		maxDF = 2
	}
	out := entityIndex{}
	for i, keys := range perDoc {
		for k := range keys {
			if df[k] <= maxDF {
				out[k] = append(out[k], i)
			}
		}
	}
	return out
}

// docEntities collects the entity keys of one document across its fields.
func docEntities(texts []string) map[string]bool {
	keys := map[string]bool{}
	add := func(key string) {
		key = strings.TrimSpace(strings.ToLower(key))
		if len(key) < 2 || entityStopwords[key] || textStopwords[key] {
			return
		}
		keys[key] = true
	}
	addWord := func(raw string) {
		if !isEntityWord(raw) {
			return
		}
		add(raw)
		for _, part := range splitCamel(raw) {
			if len(part) >= 3 {
				add(part)
			}
		}
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == '.' || r == '_' || r == '/' || r == '-'
		}) {
			if len(part) >= 3 {
				add(part)
			}
		}
	}
	for _, text := range texts {
		for _, span := range entityBacktickRe.FindAllStringSubmatch(text, -1) {
			add(span[1])
			for _, tok := range tokenizeText(span[1]) {
				add(tok)
			}
		}
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			for _, raw := range entityRawWordRe.FindAllString(line, -1) {
				addWord(raw)
			}
		}
	}
	return keys
}

// isEntityWord reports whether a raw word is identifier-like: capitalized,
// camelCase, an acronym, or carrying a digit or separator.
func isEntityWord(raw string) bool {
	if len(raw) < 2 {
		return false
	}
	hasLower, hasDigit, hasSep := false, false, false
	for i := 0; i < len(raw); i++ {
		switch {
		case raw[i] >= 'A' && raw[i] <= 'Z':
			if i > 0 && hasLower {
				return true
			}
		case raw[i] >= 'a' && raw[i] <= 'z':
			hasLower = true
		case raw[i] >= '0' && raw[i] <= '9':
			hasDigit = true
		case raw[i] == '.' || raw[i] == '_' || raw[i] == '/' || raw[i] == '-':
			hasSep = true
		}
	}
	firstUpper := raw[0] >= 'A' && raw[0] <= 'Z'
	return firstUpper || hasDigit || hasSep
}

// queryEntityKeys returns the entity keys a query carries, in first-seen
// order. Lookup in the index decides which ones are names; the query side
// stays permissive because a miss here costs one map probe.
func queryEntityKeys(primary string) []string {
	seen := map[string]bool{}
	var keys []string
	add := func(key string) {
		key = strings.TrimSpace(strings.ToLower(key))
		if len(key) < 2 || seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}
	for _, span := range entityBacktickRe.FindAllStringSubmatch(primary, -1) {
		add(span[1])
	}
	for _, raw := range entityRawWordRe.FindAllString(primary, -1) {
		if !isEntityWord(raw) {
			continue
		}
		add(raw)
		for _, part := range splitCamel(raw) {
			if len(part) >= 3 {
				add(part)
			}
		}
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == '.' || r == '_' || r == '/' || r == '-'
		}) {
			if len(part) >= 3 {
				add(part)
			}
		}
	}
	for _, tok := range tokenizeText(primary) {
		add(tok)
	}
	return keys
}
