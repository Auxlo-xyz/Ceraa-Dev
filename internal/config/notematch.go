package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// NoteDoc is one saved Markdown note indexed for per-message <related-memory>
// retrieval alongside compacted session archives.
type NoteDoc struct {
	Slug      string
	Path      string
	About     string
	WorkDir   string
	Tags      []string
	UpdatedAt time.Time
	// Privacy is the note's privacy scope from frontmatter. Empty is
	// legacy and reads as owner-private.
	Privacy string
	Body    string
}

// NoteMatch is one scored note candidate returned by MatchNotes or ScoreNotes.
type NoteMatch struct {
	Note  NoteDoc
	Score float64
	Topic string
	// Terms are the query's own terms that occur in the note, heaviest
	// first: the reason it matched, short enough for the block line.
	Terms []string
}

const (
	maxNoteMatches      = 2
	noteFieldWeightMeta = 1.75
	noteFieldWeightBody = 1.25
	noteBodyMaxBytes    = 8192
)

type noteFileStamp struct {
	modTime time.Time
	size    int64
}

type cachedNoteDoc struct {
	stamp noteFileStamp
	doc   NoteDoc
}

type noteCacheEntry struct {
	dirStamp time.Time
	stamps   map[string]noteFileStamp
	docs     map[string]cachedNoteDoc
	paths    []string
	index    *NoteIndex
}

var (
	noteCacheMu sync.Mutex
	noteCache   = map[string]noteCacheEntry{}
)

// LoadNoteDocsFrom loads all Markdown notes under dir, caching unchanged files
// by modification time and size so repeated calls touch only stat metadata.
func LoadNoteDocsFrom(dir string) []NoteDoc {
	idx, docs := loadNoteCacheEntry(dir)
	_ = idx
	out := make([]NoteDoc, len(docs))
	copy(out, docs)
	return out
}

// MatchNotes scores the query against every Markdown note in dir.
func MatchNotes(dir string, q MemoryQuery) []NoteMatch {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	idx, _ := loadNoteCacheEntry(dir)
	if idx == nil {
		return nil
	}
	return idx.Match(q)
}

func loadNoteCacheEntry(dir string) (*NoteIndex, []NoteDoc) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, nil
	}
	info, statErr := os.Stat(dir)
	if statErr != nil {
		return nil, nil
	}
	dirStamp := info.ModTime()
	noteCacheMu.Lock()
	cached, ok := noteCache[dir]
	noteCacheMu.Unlock()
	var stamps map[string]noteFileStamp
	var paths []string
	if ok && !cached.dirStamp.IsZero() && cached.dirStamp.Equal(dirStamp) && len(cached.paths) > 0 {
		// The directory stamp only moves when the file set does, so an
		// unchanged one skips the walk; the files are still stated because
		// an in-place edit changes a file without touching its directory.
		stamps, paths = statNotePaths(dir, cached.paths)
	} else {
		stamps, paths = scanNoteStamps(dir)
	}
	if len(paths) == 0 {
		noteCacheMu.Lock()
		delete(noteCache, dir)
		noteCacheMu.Unlock()
		return nil, nil
	}

	if ok && sameNoteStamps(cached.stamps, stamps) {
		docs := make([]NoteDoc, 0, len(paths))
		for _, rel := range paths {
			if c, exists := cached.docs[rel]; exists {
				docs = append(docs, c.doc)
			}
		}
		return cached.index, docs
	}

	nextDocsMap := make(map[string]cachedNoteDoc, len(paths))
	docs := make([]NoteDoc, 0, len(paths))
	for _, rel := range paths {
		stamp := stamps[rel]
		if ok {
			if prev, exists := cached.docs[rel]; exists && prev.stamp == stamp && !stamp.modTime.IsZero() {
				nextDocsMap[rel] = prev
				docs = append(docs, prev.doc)
				continue
			}
		}
		fullPath := filepath.Join(dir, filepath.FromSlash(rel))
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		doc := newNoteDoc(dir, rel, raw, stamp.modTime)
		nextDocsMap[rel] = cachedNoteDoc{stamp: stamp, doc: doc}
		docs = append(docs, doc)
	}

	var index *NoteIndex
	if len(docs) > 0 {
		index = BuildNoteIndex(docs)
	}
	noteCacheMu.Lock()
	noteCache[dir] = noteCacheEntry{
		dirStamp: dirStamp,
		stamps:   stamps,
		docs:     nextDocsMap,
		paths:    paths,
		index:    index,
	}
	noteCacheMu.Unlock()
	return index, docs
}

// statNotePaths re-reads the stamps of a known file set without walking the
// directory again.
func statNotePaths(dir string, paths []string) (map[string]noteFileStamp, []string) {
	stamps := make(map[string]noteFileStamp, len(paths))
	kept := make([]string, 0, len(paths))
	for _, rel := range paths {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		stamps[rel] = noteFileStamp{modTime: info.ModTime(), size: info.Size()}
		kept = append(kept, rel)
	}
	return stamps, kept
}

func scanNoteStamps(dir string) (map[string]noteFileStamp, []string) {
	if _, err := os.Stat(dir); err != nil {
		return nil, nil
	}
	stamps := map[string]noteFileStamp{}
	var paths []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if path != dir && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		// bond.md is the standing memory file: rendered core plus the
		// detail index below it. Matching it would duplicate the core
		// and could surface group page titles from the index outside
		// their scope. A legacy MEMORY.md awaiting migration is excluded
		// for the same reason.
		if strings.EqualFold(name, "bond.md") || samePath(path, BondFile()) {
			return nil
		}
		if name == "MEMORY.md" && filepath.Dir(path) == dir {
			return nil
		}
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".md") {
			return nil
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		stamps[rel] = noteFileStamp{modTime: info.ModTime(), size: info.Size()}
		paths = append(paths, rel)
		return nil
	})
	sort.Strings(paths)
	return stamps, paths
}

func sameNoteStamps(a, b map[string]noteFileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func newNoteDoc(dir, rel string, raw []byte, modTime time.Time) NoteDoc {
	slug := strings.TrimSuffix(rel, filepath.Ext(rel))
	fullPath := filepath.Join(dir, filepath.FromSlash(rel))
	fm, body, hasFM := splitNoteFrontmatter(string(raw))
	if !hasFM {
		body = string(raw)
	}
	about := strings.TrimSpace(fm.About)
	if about == "" {
		about = firstSkillLine([]byte(body))
	}
	updatedAt := parseNoteTime(fm.UpdatedAt)
	if updatedAt.IsZero() {
		updatedAt = modTime
	}
	trimmedBody := strings.TrimSpace(body)
	if len(trimmedBody) > noteBodyMaxBytes {
		trimmedBody = trimmedBody[:noteBodyMaxBytes]
	}
	return NoteDoc{
		Slug:      slug,
		Path:      fullPath,
		About:     about,
		WorkDir:   strings.TrimSpace(fm.WorkDir),
		Tags:      append([]string(nil), fm.Tags...),
		UpdatedAt: updatedAt,
		Privacy:   strings.TrimSpace(fm.Privacy),
		Body:      trimmedBody,
	}
}

func parseNoteTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts
		}
	}
	return time.Time{}
}

// NoteIndex holds the inverted BM25 indexes over note metadata and bodies.
type NoteIndex struct {
	docs     []NoteDoc
	meta     *bm25Index
	body     *bm25Index
	entities entityIndex
}

// BuildNoteIndex constructs a NoteIndex over docs once for fast repeated queries.
func BuildNoteIndex(docs []NoteDoc) *NoteIndex {
	meta := make([]string, len(docs))
	body := make([]string, len(docs))
	texts := make([][]string, len(docs))
	for i, doc := range docs {
		meta[i] = strings.TrimSpace(doc.Slug + " " + doc.WorkDir + " " + strings.Join(doc.Tags, " ") + " " + doc.About)
		body[i] = doc.Body
		texts[i] = []string{meta[i], doc.Body}
	}
	return &NoteIndex{
		docs:     docs,
		meta:     newBM25Index(meta),
		body:     newBM25Index(body),
		entities: buildEntityIndex(texts),
	}
}

// ScoreNotes scores q against an explicit slice of NoteDocs without touching disk.
func ScoreNotes(q MemoryQuery, docs []NoteDoc) []NoteMatch {
	if len(docs) == 0 {
		return nil
	}
	return BuildNoteIndex(docs).Match(q)
}

type scoredNote struct {
	docIdx int
	score  float64
}

// Match scores q against the indexed notes, applying the same BM25, bigram,
// evidence, same-workdir, and recency rules used by MemoryIndex.
func (ix *NoteIndex) Match(q MemoryQuery) []NoteMatch {
	if ix == nil || len(ix.docs) == 0 {
		return nil
	}
	mq, ok := prepareMatchQuery(q)
	if !ok {
		return nil
	}
	candidates := collectCandidates(len(ix.docs), ix.meta, ix.body, noteFieldWeightMeta, noteFieldWeightBody, mq, ix.entities, q.Primary)
	if len(candidates) == 0 {
		return nil
	}

	primaryTopicWeights, secondaryTopicWeights := mq.topicWeights(ix.meta, ix.body)
	primaryGrams := newQueryTrigrams(mq.primary)
	now := time.Now()
	var scored []scoredNote
	for i := range candidates {
		c := &candidates[i]
		rawScore := c.primaryScore + c.secondaryScore
		if rawScore <= 0 || rawScore+textTrigramWeight < textMinMatchScore {
			continue
		}
		// A single full-weight match on slug/workdir/tags/about passes the gate
		// even when the notes directory only has a few files (too small for
		// corpus-wide rare-term IDF to reach textRareTermIDF): that is the
		// high-field gate.
		primaryOK, secondaryCarry := c.gates(mq, ix.meta, ix.body, true)
		if !primaryOK && !secondaryCarry {
			continue
		}
		docIdx := int(c.doc)
		doc := ix.docs[docIdx]
		if !PrivacyVisible(q.PrivacyScope, doc.Privacy) {
			continue
		}
		metaText := doc.Slug + " " + doc.WorkDir + " " + doc.About
		score := rawScore + textTrigramWeight*trigramOverlapPrepared(primaryGrams, metaText, doc.Body)
		if score < textMinMatchScore {
			continue
		}
		adjusted := score
		if q.WorkDir != "" && ((doc.WorkDir != "" && strings.EqualFold(doc.WorkDir, q.WorkDir)) || strings.EqualFold(doc.Slug, q.WorkDir)) {
			adjusted *= memorySameWorkDirBoost
		}
		if !doc.UpdatedAt.IsZero() {
			adjusted *= memoryRecencyWeight(now.Sub(doc.UpdatedAt))
		}
		// Same feedback as memories, before the sort and the cap.
		adjusted *= noteUsageWeight(q.Usage, doc)
		scored = append(scored, scoredNote{docIdx: docIdx, score: adjusted})
	}
	if len(scored) == 0 {
		return nil
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		di, dj := ix.docs[scored[i].docIdx], ix.docs[scored[j].docIdx]
		if !di.UpdatedAt.Equal(dj.UpdatedAt) {
			return di.UpdatedAt.After(dj.UpdatedAt)
		}
		return di.Slug < dj.Slug
	})

	capMatches := maxNoteMatches
	if q.MaxMatches > 0 {
		capMatches = q.MaxMatches
	}
	kept := make([]NoteMatch, 0, capMatches)
	for _, s := range scored {
		doc := ix.docs[s.docIdx]
		topic := noteTopic(doc, primaryTopicWeights, secondaryTopicWeights)
		kept = append(kept, NoteMatch{
			Note:  doc,
			Score: s.score,
			Topic: topic,
			Terms: matchTerms(doc.Slug+" "+doc.WorkDir+" "+doc.About+" "+doc.Body, mq.primaryWeights, memoryTermsMax),
		})
		if len(kept) == capMatches {
			break
		}
	}
	return kept
}

func noteTopic(doc NoteDoc, primaryWeights, secondaryWeights map[string]float64) string {
	clean := func(line string) string {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*"))
		return trimMemoryTopic(line)
	}
	pseudo := MemoryDoc{Memory: doc.Body}
	if best := bestScoringLine(pseudo, primaryWeights); best != "" {
		return clean(best)
	}
	if len(secondaryWeights) > 0 {
		if best := bestScoringLine(pseudo, secondaryWeights); best != "" {
			return clean(best)
		}
	}
	if doc.About != "" {
		return clean(doc.About)
	}
	return clean(firstNonHeading(doc.Body))
}

// invalidateNoteCache drops the cached corpus for dir so a cascade
// delete is visible to the next match even when the rewrite kept the
// same size and mtime granularity.
func invalidateNoteCache(dir string) {
	noteCacheMu.Lock()
	delete(noteCache, dir)
	noteCacheMu.Unlock()
}
