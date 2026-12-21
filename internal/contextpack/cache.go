package contextpack

import (
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Pack cache. Match runs per message and used to re-read, re-parse
// every pack file and re-tokenize every section on each call, through
// a fresh Service each time, so the cache is package-level keyed by
// directory. An entry is trusted only while every pack file's name,
// size and mtime match the stamp it was built under, the same rule
// the note and claims caches use. Writes through this package
// invalidate their directory outright, so an owner edit is visible on
// the next match even inside one mtime tick.
type packCacheEntry struct {
	stamp    string
	packs    []Pack
	prepared []preparedPack
}

type preparedPack struct {
	missing  []string
	sections []preparedSection
}

type preparedSection struct {
	body       string
	phrases    []string
	headTokens map[string]bool
	bodyTokens map[string]bool
}

var (
	packCacheMu sync.Mutex
	packCache   = map[string]*packCacheEntry{}
)

func invalidatePackCache(dir string) {
	packCacheMu.Lock()
	delete(packCache, dir)
	packCacheMu.Unlock()
}

// packDirStamp identifies the pack file set in dir. The boolean is
// false when the directory does not exist.
func packDirStamp(dir string) (string, []os.DirEntry, bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	var b strings.Builder
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		b.WriteString(name)
		b.WriteByte(0)
		b.WriteString(strconv.FormatInt(info.Size(), 10))
		b.WriteByte(0)
		b.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))
		b.WriteByte(0)
	}
	return b.String(), entries, true, nil
}

// cachedPacks returns the packs in the service directory with their
// prepared match data, rebuilding only when the stamp moved. Callers
// hold s.mu, as listLocked always required; the package cache has its
// own lock because Services are constructed per call.
func (s *Service) cachedPacks() (*packCacheEntry, error) {
	dir := s.dir()
	stamp, entries, exists, err := packDirStamp(dir)
	if err != nil {
		return nil, err
	}
	if !exists {
		invalidatePackCache(dir)
		return &packCacheEntry{}, nil
	}
	packCacheMu.Lock()
	if entry, ok := packCache[dir]; ok && entry.stamp == stamp {
		packCacheMu.Unlock()
		return entry, nil
	}
	packCacheMu.Unlock()

	var packs []Pack
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		pack, err := s.load(id)
		if err != nil {
			continue // one torn pack must not hide the rest
		}
		packs = append(packs, pack)
	}
	sort.Slice(packs, func(i, j int) bool { return packs[i].ID < packs[j].ID })
	entry := &packCacheEntry{stamp: stamp, packs: packs}
	for _, pack := range packs {
		entry.prepared = append(entry.prepared, preparePack(pack))
	}
	packCacheMu.Lock()
	if len(packCache) > 8 {
		packCache = map[string]*packCacheEntry{}
	}
	packCache[dir] = entry
	packCacheMu.Unlock()
	return entry, nil
}

func preparePack(pack Pack) preparedPack {
	prepared := preparedPack{missing: pack.Missing()}
	for _, sec := range pack.Sections {
		body := CleanBody(sec.Body)
		ps := preparedSection{
			body:       body,
			headTokens: matchTokens(sec.Title + " " + sec.Kind + " " + strings.Join(sec.Keywords, " ")),
			bodyTokens: matchTokens(body),
		}
		for _, e := range append([]string{sec.Title}, sec.Entities...) {
			e = strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(e))), " ")
			if len(e) >= 3 {
				ps.phrases = append(ps.phrases, e)
			}
		}
		prepared.sections = append(prepared.sections, ps)
	}
	return prepared
}

// scorePrepared is sectionScore over precomputed section data: the
// same weights, without re-tokenizing the section per query.
func scorePrepared(lowQuery string, qTokens map[string]bool, ps preparedSection) float64 {
	score := 0.0
	for _, phrase := range ps.phrases {
		if strings.Contains(lowQuery, " "+phrase+" ") {
			score += 3
		}
	}
	for tok := range ps.headTokens {
		if qTokens[tok] {
			score += 2
		}
	}
	for tok := range ps.bodyTokens {
		if qTokens[tok] {
			score += 0.5
		}
	}
	return score
}

func clonePacks(packs []Pack) []Pack {
	if packs == nil {
		return nil
	}
	out := make([]Pack, len(packs))
	for i, pack := range packs {
		pack.Sections = append([]Section(nil), pack.Sections...)
		for j := range pack.Sections {
			pack.Sections[j].Keywords = append([]string(nil), pack.Sections[j].Keywords...)
			pack.Sections[j].Entities = append([]string(nil), pack.Sections[j].Entities...)
		}
		pack.DataSources = append([]string(nil), pack.DataSources...)
		pack.ApprovalGates = append([]string(nil), pack.ApprovalGates...)
		pack.History = append([]HistoryEntry(nil), pack.History...)
		out[i] = pack
	}
	return out
}
