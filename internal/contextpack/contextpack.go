// Package contextpack is structured business context: company, clients,
// products, tone, and operations as typed sections in one JSON file per
// pack under <data dir>/context-packs/. A pack is never a standing file
// in context. Only sections matching the current turn load, under a
// hard character cap, through the same privacy scopes as memory
// (owner, shared, telegram-group:<id>). Placeholder (TODO) content is
// excluded from injection entirely; it is reported as missing to the
// owner surfaces instead of being guessed around.
//
// Onboarding seeds land here: applying a workflow template writes a
// pack whose sections carry TODO placeholders, and the owner fills
// them through the CLI or Mini App. Every mutation is owner-only,
// keeps provenance and a bounded history in the pack, and records an
// audit event.
package contextpack

import (
	"ceraa/internal/envs"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/redact"
	"ceraa/internal/atomicfile"
	"ceraa/internal/auditlog"
	"ceraa/internal/config"
	"ceraa/internal/paths"
)

var (
	ErrNotOwner = errors.New("only the owner can change business details")
	ErrNotFound = errors.New("I do not know those business details")
	ErrExists   = errors.New("those business details already exist")
	ErrInvalid  = errors.New("those business details do not look right")
)

// Section kinds. The first four are the business core every template
// seeds; operations carries rules, cadences, and sources; custom is
// the escape hatch, still matched and capped like the rest.
const (
	KindCompany    = "company"
	KindClients    = "clients"
	KindProducts   = "products"
	KindTone       = "tone"
	KindOperations = "operations"
	KindCustom     = "custom"
)

var sectionKinds = map[string]bool{
	KindCompany: true, KindClients: true, KindProducts: true,
	KindTone: true, KindOperations: true, KindCustom: true,
}

const (
	maxSections     = 24
	maxSectionChars = 4000
	maxHistory      = 50
	// DefaultMatchCap is the injection budget for one turn's matched
	// sections. It sits beside the 1,800-char related-memory budget:
	// business context is denser than memory pointers, so it gets
	// less, and only what matched.
	DefaultMatchCap = 1200
)

// Section is one typed slice of business context. Keywords and
// Entities steer matching; Body is what loads when it matches.
type Section struct {
	Kind     string   `json:"kind"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Keywords []string `json:"keywords,omitempty"`
	Entities []string `json:"entities,omitempty"`
}

// HistoryEntry is one provenance record inside the pack.
type HistoryEntry struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
}

// Pack is one business context pack.
type Pack struct {
	Version       int       `json:"version"`
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Scope         string    `json:"scope"`
	TemplateID    string    `json:"template_id,omitempty"`
	BusinessType  string    `json:"business_type,omitempty"`
	Problem       string    `json:"problem,omitempty"`
	Sections      []Section `json:"sections"`
	DataSources   []string  `json:"data_sources,omitempty"`
	ApprovalGates []string  `json:"approval_gates,omitempty"`
	// Provenance: who created it, from what, and every later change.
	CreatedBy string         `json:"created_by,omitempty"`
	Source    string         `json:"source,omitempty"`
	History   []HistoryEntry `json:"history,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// Input is a create or replace request. ID is set on create only.
type Input struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Scope         string    `json:"scope"`
	TemplateID    string    `json:"template_id,omitempty"`
	BusinessType  string    `json:"business_type,omitempty"`
	Problem       string    `json:"problem,omitempty"`
	Sections      []Section `json:"sections"`
	DataSources   []string  `json:"data_sources,omitempty"`
	ApprovalGates []string  `json:"approval_gates,omitempty"`
}

// DefaultDir is where packs live: CERAA_CONTEXT_PACKS_DIR overrides,
// else <data dir>/context-packs, the directory onboarding seeds into.
func DefaultDir() string {
	if dir := strings.TrimSpace(envs.Raw("CERAA_CONTEXT_PACKS_DIR")); dir != "" {
		return dir
	}
	return filepath.Join(paths.DataDir(), "context-packs")
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ValidID reports whether id is a safe pack file name.
func ValidID(id string) bool { return idRe.MatchString(id) }

// Service owns pack CRUD. OwnerID 0 means no Telegram owner is
// configured and only the local operator (actor 0) may write, the same
// rule named agents use.
type Service struct {
	Dir     string // packs directory; empty reads DefaultDir
	OwnerID int64
	Now     func() time.Time

	mu sync.Mutex
}

func (s *Service) dir() string {
	if s.Dir != "" {
		return s.Dir
	}
	return DefaultDir()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) checkOwner(actorID int64) error {
	if s.OwnerID > 0 {
		if actorID != s.OwnerID {
			return ErrNotOwner
		}
		return nil
	}
	if actorID != 0 {
		return ErrNotOwner
	}
	return nil
}

func (s *Service) path(id string) string {
	return filepath.Join(s.dir(), id+".json")
}

func validateScope(scope string) (string, error) {
	scope = strings.TrimSpace(scope)
	switch {
	case scope == "" || scope == config.PrivacyOwner:
		return config.PrivacyOwner, nil
	case scope == config.PrivacyShared:
		return config.PrivacyShared, nil
	case strings.HasPrefix(scope, "telegram-group:"):
		if _, err := strconv.ParseInt(strings.TrimPrefix(scope, "telegram-group:"), 10, 64); err == nil {
			return scope, nil
		}
	}
	return "", fmt.Errorf("%w: scope must be owner, shared, or telegram-group:<id>", ErrInvalid)
}

func cleanSections(in []Section) ([]Section, error) {
	if len(in) > maxSections {
		return nil, fmt.Errorf("%w: at most %d sections", ErrInvalid, maxSections)
	}
	out := make([]Section, 0, len(in))
	for _, sec := range in {
		kind := strings.ToLower(strings.TrimSpace(sec.Kind))
		if kind == "" {
			kind = KindCustom
		}
		if !sectionKinds[kind] {
			return nil, fmt.Errorf("%w: I do not know the section kind %q. Use company, clients, products, tone, operations, or custom.", ErrInvalid, sec.Kind)
		}
		body := redact.SecretsInText(strings.TrimSpace(sec.Body))
		if len([]rune(body)) > maxSectionChars {
			return nil, fmt.Errorf("%w: section %q is over %d characters. Shorten it and try again.", ErrInvalid, sec.Title, maxSectionChars)
		}
		title := strings.TrimSpace(sec.Title)
		if title == "" {
			title = kind
		}
		out = append(out, Section{
			Kind: kind, Title: clip(title, 120), Body: body,
			Keywords: cleanList(sec.Keywords, 16), Entities: cleanList(sec.Entities, 16),
		})
	}
	return out, nil
}

func cleanList(in []string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		seen[strings.ToLower(v)] = true
		out = append(out, clip(v, 120))
		if len(out) == max {
			break
		}
	}
	return out
}

func clip(v string, max int) string {
	if r := []rune(v); len(r) > max {
		return strings.TrimSpace(string(r[:max]))
	}
	return v
}

func (s *Service) load(id string) (Pack, error) {
	if !ValidID(id) {
		return Pack{}, ErrNotFound
	}
	var pack Pack
	if err := atomicfile.LoadJSON(s.path(id), &pack); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Pack{}, ErrNotFound
		}
		return Pack{}, err
	}
	if pack.ID == "" {
		pack.ID = id
	}
	if pack.Scope == "" {
		pack.Scope = config.PrivacyOwner
	}
	if pack.CreatedAt.IsZero() {
		// Seeds are byte-deterministic (zero timestamps) so onboarding
		// idempotence can compare them; display time is the file's.
		if info, err := os.Stat(s.path(id)); err == nil {
			pack.CreatedAt = info.ModTime().UTC()
			if pack.UpdatedAt.IsZero() {
				pack.UpdatedAt = pack.CreatedAt
			}
		}
	}
	return pack, nil
}

func (s *Service) save(pack Pack) error {
	if err := os.MkdirAll(s.dir(), 0o700); err != nil {
		return err
	}
	if err := atomicfile.WriteJSON(s.path(pack.ID), pack, 0o600); err != nil {
		return err
	}
	invalidatePackCache(s.dir())
	return nil
}

func (s *Service) audit(actorID int64, action string, pack Pack) {
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    "contextpack." + action,
		Actor:   auditlog.Actor{ID: strconv.FormatInt(actorID, 10), Role: "owner", Source: "contextpack"},
		Scope:   pack.Scope,
		Outcome: "ok",
		Summary: "Context pack " + action + ": " + pack.ID,
		Detail:  map[string]string{"pack_id": pack.ID, "scope": pack.Scope},
	})
}

func (s *Service) stamp(pack *Pack, actorID int64, action, detail string) {
	now := s.now().UTC()
	pack.UpdatedAt = now
	pack.History = append(pack.History, HistoryEntry{
		At: now, Actor: strconv.FormatInt(actorID, 10), Action: action, Detail: detail,
	})
	if len(pack.History) > maxHistory {
		pack.History = pack.History[len(pack.History)-maxHistory:]
	}
}

// List returns every pack, owner-only: pack bodies are business data,
// and listing is an owner surface even for shared packs.
func (s *Service) List(actorID int64) ([]Pack, error) {
	if err := s.checkOwner(actorID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *Service) listLocked() ([]Pack, error) {
	entry, err := s.cachedPacks()
	if err != nil {
		return nil, err
	}
	return clonePacks(entry.packs), nil
}

// Get returns one pack, owner-only.
func (s *Service) Get(actorID int64, id string) (Pack, error) {
	if err := s.checkOwner(actorID); err != nil {
		return Pack{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(id)
}

func (s *Service) build(actorID int64, in Input, source string) (Pack, error) {
	if !ValidID(in.ID) {
		return Pack{}, fmt.Errorf("%w: id must be lowercase letters, digits, dashes", ErrInvalid)
	}
	scope, err := validateScope(in.Scope)
	if err != nil {
		return Pack{}, err
	}
	sections, err := cleanSections(in.Sections)
	if err != nil {
		return Pack{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = in.ID
	}
	now := s.now().UTC()
	return Pack{
		Version: 1, ID: in.ID, Name: clip(name, 120), Scope: scope,
		TemplateID: in.TemplateID, BusinessType: clip(in.BusinessType, 80),
		Problem: clip(in.Problem, 500), Sections: sections,
		DataSources: cleanList(in.DataSources, 16), ApprovalGates: cleanList(in.ApprovalGates, 16),
		CreatedBy: strconv.FormatInt(actorID, 10), Source: source,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

// Create writes a new pack. An existing id is refused, never merged.
func (s *Service) Create(actorID int64, in Input) (Pack, error) {
	if err := s.checkOwner(actorID); err != nil {
		return Pack{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.load(in.ID); err == nil {
		return Pack{}, ErrExists
	}
	pack, err := s.build(actorID, in, "owner")
	if err != nil {
		return Pack{}, err
	}
	s.stamp(&pack, actorID, "created", pack.Name)
	if err := s.save(pack); err != nil {
		return Pack{}, err
	}
	s.audit(actorID, "created", pack)
	return pack, nil
}

// Update replaces a pack's content, keeping identity, provenance, and
// history. Scope may change only through this owner surface.
func (s *Service) Update(actorID int64, id string, in Input) (Pack, error) {
	if err := s.checkOwner(actorID); err != nil {
		return Pack{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, err := s.load(id)
	if err != nil {
		return Pack{}, err
	}
	in.ID = id
	pack, err := s.build(actorID, in, old.Source)
	if err != nil {
		return Pack{}, err
	}
	pack.CreatedBy, pack.CreatedAt, pack.History = old.CreatedBy, old.CreatedAt, old.History
	if pack.TemplateID == "" {
		pack.TemplateID = old.TemplateID
	}
	s.stamp(&pack, actorID, "updated", pack.Name)
	if err := s.save(pack); err != nil {
		return Pack{}, err
	}
	s.audit(actorID, "updated", pack)
	return pack, nil
}

// SetSection upserts one section by kind+title, the fill-in-the-TODO
// path onboarding seeds need. Other sections stay byte-identical.
func (s *Service) SetSection(actorID int64, id string, sec Section) (Pack, error) {
	if err := s.checkOwner(actorID); err != nil {
		return Pack{}, err
	}
	cleaned, err := cleanSections([]Section{sec})
	if err != nil {
		return Pack{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pack, err := s.load(id)
	if err != nil {
		return Pack{}, err
	}
	sec = cleaned[0]
	replaced := false
	for i, existing := range pack.Sections {
		if existing.Kind == sec.Kind && strings.EqualFold(existing.Title, sec.Title) {
			pack.Sections[i] = sec
			replaced = true
			break
		}
	}
	if !replaced {
		if len(pack.Sections) >= maxSections {
			return Pack{}, fmt.Errorf("%w: at most %d sections", ErrInvalid, maxSections)
		}
		pack.Sections = append(pack.Sections, sec)
	}
	s.stamp(&pack, actorID, "section_set", sec.Kind+"/"+sec.Title)
	if err := s.save(pack); err != nil {
		return Pack{}, err
	}
	s.audit(actorID, "section_set", pack)
	return pack, nil
}

// Delete removes a pack. Confirmation is the caller's gate; the audit
// event and history note are recorded before the file goes.
func (s *Service) Delete(actorID int64, id string) error {
	if err := s.checkOwner(actorID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pack, err := s.load(id)
	if err != nil {
		return err
	}
	s.audit(actorID, "deleted", pack)
	if err := os.Remove(s.path(id)); err != nil {
		return err
	}
	invalidatePackCache(s.dir())
	return nil
}

// Placeholder reports whether a body line is unfilled seed content.
func isPlaceholderLine(line string) bool {
	low := strings.ToLower(strings.TrimSpace(line))
	return strings.HasPrefix(low, "todo:") || strings.HasPrefix(low, "todo ") || low == "todo"
}

// CleanBody drops placeholder lines. What remains is injectable; an
// all-placeholder section cleans to empty and never loads.
func CleanBody(body string) string {
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		if isPlaceholderLine(line) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// Missing lists the placeholder sections still to fill, by pack and
// section title, for owner surfaces and job missing-data reports.
func (p Pack) Missing() []string {
	var out []string
	for _, sec := range p.Sections {
		if CleanBody(sec.Body) == "" && strings.TrimSpace(sec.Body) != "" {
			out = append(out, p.ID+"/"+sec.Kind+"/"+sec.Title)
		}
	}
	return out
}

// MatchedSection is one section that loaded for a turn.
type MatchedSection struct {
	PackID string  `json:"pack_id"`
	Scope  string  `json:"scope"`
	Kind   string  `json:"kind"`
	Title  string  `json:"title"`
	Body   string  `json:"body"`
	Score  float64 `json:"score"`
}

// MatchResult is the matched loading outcome: the block to inject
// (already capped), the sections in it, and the placeholders omitted.
type MatchResult struct {
	Block    string           `json:"block"`
	Sections []MatchedSection `json:"sections"`
	Missing  []string         `json:"missing,omitempty"`
}

var matchStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "this": true,
	"that": true, "what": true, "when": true, "how": true, "our": true,
	"your": true, "please": true, "about": true, "from": true, "into": true,
}

func matchTokens(text string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(tok) >= 3 && !matchStopwords[tok] {
			out[tok] = true
		}
	}
	return out
}

// Match loads only the sections relevant to query, visible from
// runScope, under capChars. It is a read path, not owner-gated: scope
// visibility is the gate, exactly like memory matching. An unresolved
// scope (PrivacyNone) sees shared packs only.
func (s *Service) Match(query, runScope string, capChars int) MatchResult {
	if capChars <= 0 {
		capChars = DefaultMatchCap
	}
	s.mu.Lock()
	entry, err := s.cachedPacks()
	s.mu.Unlock()
	if err != nil || len(entry.packs) == 0 {
		return MatchResult{}
	}
	qTokens := matchTokens(query)
	lowQuery := " " + strings.Join(strings.Fields(strings.ToLower(query)), " ") + " "
	var matched []MatchedSection
	var missing []string
	var relevantBlanks []string
	for pi, pack := range entry.packs {
		if !config.PrivacyVisible(runScope, pack.Scope) {
			continue
		}
		missing = append(missing, entry.prepared[pi].missing...)
		for si, sec := range pack.Sections {
			prepared := entry.prepared[pi].sections[si]
			body := prepared.body
			score := scorePrepared(lowQuery, qTokens, prepared)
			if body == "" {
				// A blank section only earns a note in the block
				// when this message actually asks about it. The
				// full missing list still rides MatchResult for
				// owner surfaces.
				if strings.TrimSpace(sec.Body) != "" && score >= 1 {
					relevantBlanks = append(relevantBlanks, sec.Title)
				}
				continue
			}
			// Evidence gate: one shared body word is coincidence,
			// not relevance. A title, kind, keyword, or entity hit,
			// or two body words, is the minimum to spend context.
			if score < 1 {
				continue
			}
			// Scope exactness orders, never widens: the asking
			// scope's own pack beats an equally matching shared one.
			if pack.Scope != config.PrivacyShared && pack.Scope == strings.TrimSpace(runScope) {
				score *= 1.1
			}
			matched = append(matched, MatchedSection{
				PackID: pack.ID, Scope: pack.Scope, Kind: sec.Kind,
				Title: sec.Title, Body: body, Score: score,
			})
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Score != matched[j].Score {
			return matched[i].Score > matched[j].Score
		}
		if matched[i].PackID != matched[j].PackID {
			return matched[i].PackID < matched[j].PackID
		}
		return matched[i].Title < matched[j].Title
	})
	if len(matched) == 0 {
		return MatchResult{Missing: missing}
	}
	// Render under the cap: whole sections first, the last one
	// shortened with an ellipsis to fit, the rest dropped. Plain
	// title lines, no pack or kind labels: those are filing, and
	// the section metadata rides MatchResult.Sections out of band.
	header := "<context-pack>\nBackground about the business that fits this message. Use it for business details and do not invent details it does not cover. What the person says now wins."
	footer := "</context-pack>"
	if note := blankSectionNote(relevantBlanks); note != "" {
		footer = note + "\n</context-pack>"
	}
	budget := capChars - len(header) - len(footer) - 2
	var lines []string
	var kept []MatchedSection
	for _, sec := range matched {
		line := renderPackSection(sec)
		if len(line) > budget {
			if budget < 80 {
				break
			}
			line = config.EllipsisLine(line, budget)
			if line == "" {
				break
			}
			lines = append(lines, line)
			sec.Body = line
			kept = append(kept, sec)
			break
		}
		lines = append(lines, line)
		kept = append(kept, sec)
		budget -= len(line) + 1
		if budget <= 0 {
			break
		}
	}
	if len(kept) == 0 {
		return MatchResult{Missing: missing}
	}
	return MatchResult{
		Block:    header + "\n" + strings.Join(lines, "\n") + "\n" + footer,
		Sections: kept, Missing: missing,
	}
}

// blankSectionNote names the relevant sections that are still
// blank, in plain words, so the model says the detail is missing
// instead of inventing it. Irrelevant blanks stay out of the block.
func blankSectionNote(titles []string) string {
	seen := map[string]bool{}
	var names []string
	for _, title := range titles {
		title = strings.TrimSpace(title)
		if title == "" || seen[strings.ToLower(title)] {
			continue
		}
		seen[strings.ToLower(title)] = true
		names = append(names, title)
	}
	if len(names) == 0 {
		return ""
	}
	if len(names) == 1 {
		return "The " + names[0] + " section is still blank, so do not invent what belongs there."
	}
	shown := names
	suffix := ""
	if len(shown) > 3 {
		shown = shown[:3]
		suffix = ", and others"
	}
	return "These sections are still blank: " + strings.Join(shown, ", ") + suffix + ". Do not invent what belongs there."
}

// renderPackSection renders one section as a plain title line with
// its body lines kept in shape, instead of flattening the body into
// one wall of text. A body that repeats its own title loses the
// repetition.
func renderPackSection(sec MatchedSection) string {
	body := strings.TrimSpace(sec.Body)
	if prefix := sec.Title + ":"; len(body) > len(prefix) && strings.EqualFold(body[:len(prefix)], prefix) {
		body = strings.TrimSpace(body[len(prefix):])
	}
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return "- " + sec.Title
	}
	out := "- " + sec.Title + ": " + lines[0]
	for _, line := range lines[1:] {
		out += "\n  " + line
	}
	return out
}

// SeedJSON renders an onboarding seed in pack format. Field keys map
// to section kinds so a filled seed matches like any other pack.
func SeedJSON(id, name, templateID, businessType, problem string, fields []SeedField, dataSources, gates []string) []byte {
	sections := make([]Section, 0, len(fields))
	for _, f := range fields {
		sections = append(sections, Section{
			Kind: KindForField(f.Key), Title: f.Label, Body: f.Placeholder,
			Keywords: []string{f.Key},
		})
	}
	pack := Pack{
		Version: 1, ID: id, Name: name, Scope: config.PrivacyOwner,
		TemplateID: templateID, BusinessType: businessType, Problem: problem,
		Sections: sections, DataSources: dataSources, ApprovalGates: gates,
		Source: "onboarding",
		// Zero timestamps keep the seed byte-deterministic, which is
		// what onboarding's create/exists/kept classification compares.
		// Load stamps display times from the file mtime.
		History: []HistoryEntry{{Actor: "owner", Action: "seeded", Detail: templateID}},
	}
	data, _ := json.MarshalIndent(pack, "", "  ")
	return append(data, '\n')
}

// SeedField is one onboarding template field.
type SeedField struct {
	Key, Label, Placeholder string
}

// KindForField maps an onboarding field key to a section kind.
func KindForField(key string) string {
	switch key {
	case "business_name":
		return KindCompany
	case "clients":
		return KindClients
	case "products", "offer":
		return KindProducts
	case "tone", "reply_tone":
		return KindTone
	default:
		return KindOperations
	}
}

// UnmarshalJSON accepts the current pack shape and the legacy
// onboarding seed shape (a flat fields map), so seeds written before
// structured packs load, match, and fill in place.
func (p *Pack) UnmarshalJSON(data []byte) error {
	type alias Pack
	var raw struct {
		alias
		Fields map[string]string `json:"fields"`
		Note   string            `json:"note"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = Pack(raw.alias)
	if len(p.Sections) == 0 && len(raw.Fields) > 0 {
		keys := make([]string, 0, len(raw.Fields))
		for k := range raw.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p.Sections = append(p.Sections, Section{
				Kind: KindForField(k), Title: k, Body: raw.Fields[k],
				Keywords: []string{k},
			})
		}
		if p.Source == "" {
			p.Source = "onboarding"
		}
	}
	return nil
}
