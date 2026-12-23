// Package metrics is sourced numbers plus the proactive rhythm built
// on them. A metric record is never a bare number: it carries value,
// unit, period, a source reference (file, url, tool, session, or audit
// id), who or what computed it, a confidence, and freshness inputs.
// Records without a source are refused on write and flagged, never
// silently used, when a hand-edited file contains one. Report
// templates cite the source beside every number and flag expected
// metrics that have no record instead of estimating them.
//
// The rhythm is opt-in only: morning plan, evening review, and a
// weekly mistake review, previewed before anything is scheduled,
// idempotent to re-apply, bounded by quiet hours and a daily cap,
// and draft-only. A rhythm draft is generated deterministically from
// audit, health, scheduler jobs, and metric records, so every number
// in it cites its source; it is delivered to the owner and nowhere
// else. Nothing here sends to a third party.
package metrics

import (
	"ceraa/internal/envs"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/redact"
	"ceraa/harness/scheduler"
	"ceraa/internal/atomicfile"
	"ceraa/internal/auditlog"
	"ceraa/internal/config"
	"ceraa/internal/health"
	"ceraa/internal/paths"
)

var (
	ErrNotOwner = errors.New("only the owner can change numbers and rhythm")
	ErrNotFound = errors.New("I do not know that number")
	ErrInvalid  = errors.New("that number does not look right")
	ErrConfirm  = errors.New("that rhythm change needs you to confirm first")
)

// Source kinds. A metric must name one of these plus a reference a
// reader can follow back: a file path, a URL, a tool name (with its
// call detail in Ref), a session id, or an audit seq/hash.
const (
	SourceFile    = "file"
	SourceURL     = "url"
	SourceTool    = "tool"
	SourceSession = "session"
	SourceAudit   = "audit"
)

var sourceKinds = map[string]bool{
	SourceFile: true, SourceURL: true, SourceTool: true,
	SourceSession: true, SourceAudit: true,
}

// Confidence levels, coarse on purpose: a precise-looking probability
// nobody measured would itself be an unsourced number.
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"
)

// Freshness verdicts derived from ObservedAt and MaxAgeHours.
const (
	Fresh   = "fresh"
	Stale   = "stale"
	Unknown = "unknown"
)

// Source is the reference a number came from.
type Source struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// Period is the window a value describes. Label is the human form
// ("2026-W51", "last 7 days"); Start and End pin it when known.
type Period struct {
	Label string    `json:"label"`
	Start time.Time `json:"start,omitempty"`
	End   time.Time `json:"end,omitempty"`
}

// Record is one sourced metric observation.
type Record struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Value       float64   `json:"value"`
	Unit        string    `json:"unit"`
	Period      Period    `json:"period"`
	Source      Source    `json:"source"`
	ComputedBy  string    `json:"computed_by"`
	Confidence  string    `json:"confidence"`
	Scope       string    `json:"scope"`
	ObservedAt  time.Time `json:"observed_at"`
	MaxAgeHours int       `json:"max_age_hours,omitempty"`
	RecordedAt  time.Time `json:"recorded_at"`
	RecordedBy  string    `json:"recorded_by,omitempty"`
	// Issues and Freshness are derived on read, never trusted from disk.
	Issues    []string `json:"issues,omitempty"`
	Freshness string   `json:"freshness,omitempty"`
}

// Input is a create request. ID may be empty; one is derived.
type Input struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Value       float64   `json:"value"`
	Unit        string    `json:"unit"`
	Period      Period    `json:"period"`
	Source      Source    `json:"source"`
	ComputedBy  string    `json:"computed_by"`
	Confidence  string    `json:"confidence"`
	Scope       string    `json:"scope"`
	ObservedAt  time.Time `json:"observed_at"`
	MaxAgeHours int       `json:"max_age_hours"`
}

// DefaultPath is where records and rhythm state live:
// CERAA_METRICS_FILE overrides, else <data dir>/metrics.json.
func DefaultPath() string {
	if p := strings.TrimSpace(envs.Raw("CERAA_METRICS_FILE")); p != "" {
		return p
	}
	return filepath.Join(paths.DataDir(), "metrics.json")
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)

// Service owns metric records and rhythm state in one JSON document.
// OwnerID 0 means no Telegram owner is configured and only the local
// operator (actor 0) may write, the same rule context packs use.
// SchedulerFile is where rhythm jobs are planted; empty disables
// applying a rhythm (preview and drafts still work).
type Service struct {
	Path          string
	OwnerID       int64
	SchedulerFile string
	Now           func() time.Time

	mu sync.Mutex
}

type document struct {
	Version    int          `json:"version"`
	Records    []Record     `json:"records,omitempty"`
	Rhythm     RhythmConfig `json:"rhythm"`
	Deliveries []delivery   `json:"deliveries,omitempty"`
}

type delivery struct {
	Kind string    `json:"kind"`
	Date string    `json:"date"` // local date in the rhythm timezone
	At   time.Time `json:"at"`
}

func (s *Service) path() string {
	if s.Path != "" {
		return s.Path
	}
	return DefaultPath()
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

func (s *Service) load() (document, error) {
	var doc document
	if err := atomicfile.LoadJSON(s.path(), &doc); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return document{Version: 1, Rhythm: DefaultRhythm()}, nil
		}
		return doc, err
	}
	if doc.Version == 0 {
		doc.Version = 1
	}
	doc.Rhythm = doc.Rhythm.withDefaults()
	return doc, nil
}

func (s *Service) save(doc document) error {
	if err := os.MkdirAll(filepath.Dir(s.path()), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteJSON(s.path(), doc, 0o600)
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

// VisibleTo reports whether a record may appear in a report for
// runScope. Shared records are visible everywhere; owner records only
// in owner scope; a group's records only in that group. A report for
// one scope never carries another scope's numbers.
func (r Record) VisibleTo(runScope string) bool {
	scope := r.Scope
	if scope == "" {
		scope = config.PrivacyOwner
	}
	if scope == config.PrivacyShared {
		return true
	}
	if runScope == "" {
		runScope = config.PrivacyOwner
	}
	return scope == runScope
}

// Validate returns every problem with a record, in reading order. An
// empty result means the record may be stored and cited.
func Validate(r Record) []string {
	var issues []string
	if strings.TrimSpace(r.Name) == "" {
		issues = append(issues, "name is required")
	}
	if math.IsNaN(r.Value) || math.IsInf(r.Value, 0) {
		issues = append(issues, "value must be a finite number")
	}
	if strings.TrimSpace(r.Unit) == "" {
		issues = append(issues, "unit is required")
	}
	if strings.TrimSpace(r.Period.Label) == "" {
		issues = append(issues, "period label is required")
	}
	if !r.Period.Start.IsZero() && !r.Period.End.IsZero() && r.Period.End.Before(r.Period.Start) {
		issues = append(issues, "period end is before period start")
	}
	kind := strings.ToLower(strings.TrimSpace(r.Source.Kind))
	ref := strings.TrimSpace(r.Source.Ref)
	switch {
	case kind == "" || ref == "":
		issues = append(issues, "source is required: kind (file, url, tool, session, audit) and a reference")
	case !sourceKinds[kind]:
		issues = append(issues, fmt.Sprintf("unknown source kind %q (file, url, tool, session, audit)", r.Source.Kind))
	case kind == SourceURL:
		if u, err := url.Parse(ref); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			issues = append(issues, "url source must be an http(s) URL")
		}
	}
	if strings.TrimSpace(r.ComputedBy) == "" {
		issues = append(issues, "computed_by is required")
	}
	switch strings.ToLower(strings.TrimSpace(r.Confidence)) {
	case ConfidenceHigh, ConfidenceMedium, ConfidenceLow:
	default:
		issues = append(issues, "confidence must be high, medium, or low")
	}
	if _, err := validateScope(r.Scope); err != nil {
		issues = append(issues, "scope must be owner, shared, or telegram-group:<id>")
	}
	if r.MaxAgeHours < 0 || r.MaxAgeHours > 24*366 {
		issues = append(issues, "max_age_hours out of range")
	}
	return issues
}

// FreshnessAt derives fresh, stale, or unknown. No observation time
// or no max age means unknown, never assumed fresh.
func (r Record) FreshnessAt(now time.Time) string {
	if r.ObservedAt.IsZero() || r.MaxAgeHours <= 0 {
		return Unknown
	}
	if now.Sub(r.ObservedAt) > time.Duration(r.MaxAgeHours)*time.Hour {
		return Stale
	}
	return Fresh
}

func (s *Service) decorate(r Record) Record {
	r.Issues = Validate(r)
	r.Freshness = r.FreshnessAt(s.now())
	if r.Scope == "" {
		r.Scope = config.PrivacyOwner
	}
	return r
}

func slug(name string) string {
	var b strings.Builder
	lastDash := false
	for _, c := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			b.WriteRune(c)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = strings.Trim(out[:48], "-")
	}
	if out == "" {
		out = "metric"
	}
	return out
}

func clip(v string, max int) string {
	v = redact.SecretsInText(strings.TrimSpace(v))
	if r := []rune(v); len(r) > max {
		return strings.TrimSpace(string(r[:max]))
	}
	return v
}

// Add validates and stores one record. A record without a source is
// refused here, so the store cannot accumulate uncitable numbers
// through any surface.
func (s *Service) Add(actorID int64, in Input) (Record, error) {
	if err := s.checkOwner(actorID); err != nil {
		return Record{}, err
	}
	now := s.now().UTC()
	scope, err := validateScope(in.Scope)
	if err != nil {
		return Record{}, err
	}
	rec := Record{
		ID:          strings.ToLower(strings.TrimSpace(in.ID)),
		Name:        clip(in.Name, 120),
		Value:       in.Value,
		Unit:        clip(in.Unit, 40),
		Period:      Period{Label: clip(in.Period.Label, 80), Start: in.Period.Start, End: in.Period.End},
		Source:      Source{Kind: strings.ToLower(strings.TrimSpace(in.Source.Kind)), Ref: clip(in.Source.Ref, 500)},
		ComputedBy:  clip(in.ComputedBy, 120),
		Confidence:  strings.ToLower(strings.TrimSpace(in.Confidence)),
		Scope:       scope,
		ObservedAt:  in.ObservedAt,
		MaxAgeHours: in.MaxAgeHours,
		RecordedAt:  now,
		RecordedBy:  strconv.FormatInt(actorID, 10),
	}
	if rec.ObservedAt.IsZero() {
		rec.ObservedAt = now
	}
	if rec.Confidence == "" {
		rec.Confidence = ConfidenceMedium
	}
	if issues := Validate(rec); len(issues) > 0 {
		return Record{}, fmt.Errorf("%w: %s", ErrInvalid, strings.Join(issues, "; "))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return Record{}, err
	}
	if rec.ID == "" {
		rec.ID = slug(rec.Name) + "-" + now.Format("20060102-150405")
	}
	if !idRe.MatchString(rec.ID) {
		return Record{}, fmt.Errorf("%w: id must be lowercase letters, digits, dashes", ErrInvalid)
	}
	base := rec.ID
	for i := 2; ; i++ {
		taken := false
		for _, existing := range doc.Records {
			if existing.ID == rec.ID {
				taken = true
				break
			}
		}
		if !taken {
			break
		}
		rec.ID = fmt.Sprintf("%s-%d", base, i)
	}
	doc.Records = append(doc.Records, rec)
	if err := s.save(doc); err != nil {
		return Record{}, err
	}
	s.audit(actorID, "metric.recorded", rec)
	return s.decorate(rec), nil
}

// List returns records visible to runScope, newest observation first.
// Owner-only: the list itself is an owner surface even for shared
// records, and runScope only narrows it further.
func (s *Service) List(actorID int64, runScope string) ([]Record, error) {
	if err := s.checkOwner(actorID); err != nil {
		return nil, err
	}
	if _, err := validateScope(runScope); err != nil && runScope != "" {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, rec := range doc.Records {
		if rec.VisibleTo(runScope) {
			out = append(out, s.decorate(rec))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].ObservedAt.After(out[j].ObservedAt)
	})
	if out == nil {
		out = []Record{}
	}
	return out, nil
}

// Delete removes one record by id, owner-only.
func (s *Service) Delete(actorID int64, id string) error {
	if err := s.checkOwner(actorID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return err
	}
	for i, rec := range doc.Records {
		if rec.ID == id {
			doc.Records = append(doc.Records[:i], doc.Records[i+1:]...)
			if err := s.save(doc); err != nil {
				return err
			}
			s.audit(actorID, "metric.deleted", rec)
			return nil
		}
	}
	return ErrNotFound
}

func (s *Service) audit(actorID int64, eventType string, rec Record) {
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    eventType,
		Actor:   auditlog.Actor{ID: strconv.FormatInt(actorID, 10), Role: "owner", Source: "metrics"},
		Scope:   rec.Scope,
		Outcome: "ok",
		Summary: "Metric " + strings.TrimPrefix(eventType, "metric.") + ": " + rec.Name,
		Detail: map[string]string{
			"metric_id": rec.ID, "unit": rec.Unit,
			"source_kind": rec.Source.Kind, "confidence": rec.Confidence,
		},
	})
}

// FormatValue renders a value without trailing-zero noise.
func FormatValue(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Citation is the bracket every reported number carries.
func (r Record) Citation(now time.Time) string {
	fresh := r.FreshnessAt(now)
	observed := "observed time unknown"
	if !r.ObservedAt.IsZero() {
		observed = "observed " + r.ObservedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return fmt.Sprintf("[source: %s:%s; computed by %s; confidence %s; %s; %s]",
		r.Source.Kind, r.Source.Ref, r.ComputedBy, r.Confidence, fresh, observed)
}

// Report is a rendered template plus the gaps it flagged.
type Report struct {
	Title   string   `json:"title"`
	Scope   string   `json:"scope"`
	Text    string   `json:"text"`
	Missing []string `json:"missing,omitempty"`
	Stale   []string `json:"stale,omitempty"`
	Flagged []string `json:"flagged,omitempty"`
}

// RenderReport builds the cited report for one scope. Only the latest
// valid record per metric name is reported; expected names with no
// valid record are flagged as missing, and invalid records (a
// hand-edited file, a missing source) are flagged and excluded.
// Nothing is estimated to fill a gap.
func RenderReport(records []Record, scope, title string, expected []string, now time.Time) Report {
	if title == "" {
		title = "Metrics report"
	}
	if scope == "" {
		scope = config.PrivacyOwner
	}
	latest := map[string]Record{}
	var flagged []string
	for _, rec := range records {
		if !rec.VisibleTo(scope) {
			continue
		}
		if issues := Validate(rec); len(issues) > 0 {
			flagged = append(flagged, fmt.Sprintf("%s (%s): %s", rec.Name, rec.ID, strings.Join(issues, "; ")))
			continue
		}
		key := strings.ToLower(strings.TrimSpace(rec.Name))
		if prev, ok := latest[key]; !ok || rec.ObservedAt.After(prev.ObservedAt) {
			latest[key] = rec
		}
	}
	names := make([]string, 0, len(latest))
	for _, rec := range latest {
		names = append(names, rec.Name)
	}
	sort.Strings(names)

	var b strings.Builder
	fmt.Fprintf(&b, "%s (scope %s, generated %s)\n", title, scope, now.UTC().Format("2006-01-02 15:04 UTC"))
	var stale []string
	if len(names) == 0 {
		b.WriteString("\nNo sourced metrics recorded for this scope yet.\n")
	}
	for _, name := range names {
		rec := latest[strings.ToLower(name)]
		mark := ""
		if rec.FreshnessAt(now) == Stale {
			mark = " STALE"
			stale = append(stale, rec.Name)
		}
		fmt.Fprintf(&b, "\n- %s: %s %s (%s)%s %s",
			rec.Name, FormatValue(rec.Value), rec.Unit, rec.Period.Label, mark, rec.Citation(now))
	}
	var missing []string
	for _, want := range expected {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		if _, ok := latest[strings.ToLower(want)]; !ok {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		b.WriteString("\n\nMissing sources (flagged, not estimated):")
		for _, name := range missing {
			fmt.Fprintf(&b, "\n- %s: no sourced record; add one before reporting a number", name)
		}
	}
	if len(flagged) > 0 {
		sort.Strings(flagged)
		b.WriteString("\n\nFlagged records (excluded until fixed):")
		for _, line := range flagged {
			b.WriteString("\n- " + line)
		}
	}
	return Report{Title: title, Scope: scope, Text: b.String(), Missing: missing, Stale: stale, Flagged: flagged}
}

// ReportFor renders the stored records for one scope, owner-only.
func (s *Service) ReportFor(actorID int64, scope, title string, expected []string) (Report, error) {
	records, err := s.List(actorID, scope)
	if err != nil {
		return Report{}, err
	}
	// List already narrowed to the scope; render over the full set so
	// flagged detection sees the same records the owner would.
	return RenderReport(records, scope, title, expected, s.now()), nil
}

// MarshalJSON keeps document writes stable; records keep derived
// fields out of the stored form.
func (r Record) MarshalJSON() ([]byte, error) {
	type stored Record
	copyRec := stored(r)
	copyRec.Issues = nil
	copyRec.Freshness = ""
	return json.Marshal(copyRec)
}

// --- Rhythm -----------------------------------------------------------

// Rhythm kinds.
const (
	RhythmMorning = "morning"
	RhythmEvening = "evening"
	RhythmMistake = "mistake"
)

var rhythmKinds = []string{RhythmMorning, RhythmEvening, RhythmMistake}

// JobID is the deterministic scheduler id for a rhythm kind. Fixed
// ids are what make re-applying idempotent: the same kind always
// updates the same job instead of planting a second one.
func JobID(kind string) string { return "rhythm-" + kind }

// KindFromJobID reverses JobID; ok is false for non-rhythm jobs.
func KindFromJobID(id string) (string, bool) {
	for _, kind := range rhythmKinds {
		if id == JobID(kind) {
			return kind, true
		}
	}
	return "", false
}

// RhythmConfig is the owner's opt-in. Nothing is enabled until the
// owner previews and confirms; defaults only fill the preview.
type RhythmConfig struct {
	Enabled    map[string]bool   `json:"enabled,omitempty"`
	Times      map[string]string `json:"times,omitempty"` // kind -> "HH:MM" local
	Timezone   string            `json:"timezone,omitempty"`
	QuietStart string            `json:"quiet_start,omitempty"` // "HH:MM" local
	QuietEnd   string            `json:"quiet_end,omitempty"`
	DailyCap   int               `json:"daily_cap,omitempty"`
	UpdatedAt  time.Time         `json:"updated_at,omitempty"`
}

// DefaultRhythm is the preview starting point: all off, quiet
// 22:00-07:00, at most three drafts a day.
func DefaultRhythm() RhythmConfig {
	return RhythmConfig{
		Enabled:    map[string]bool{},
		Times:      map[string]string{RhythmMorning: "08:00", RhythmEvening: "20:00", RhythmMistake: "18:00"},
		Timezone:   "UTC",
		QuietStart: "22:00",
		QuietEnd:   "07:00",
		DailyCap:   3,
	}
}

func (c RhythmConfig) withDefaults() RhythmConfig {
	d := DefaultRhythm()
	if c.Enabled == nil {
		c.Enabled = d.Enabled
	}
	if c.Times == nil {
		c.Times = map[string]string{}
	}
	for kind, t := range d.Times {
		if strings.TrimSpace(c.Times[kind]) == "" {
			c.Times[kind] = t
		}
	}
	if strings.TrimSpace(c.Timezone) == "" {
		c.Timezone = d.Timezone
	}
	if strings.TrimSpace(c.QuietStart) == "" {
		c.QuietStart = d.QuietStart
	}
	if strings.TrimSpace(c.QuietEnd) == "" {
		c.QuietEnd = d.QuietEnd
	}
	if c.DailyCap <= 0 {
		c.DailyCap = d.DailyCap
	}
	return c
}

// AnyEnabled reports whether the owner opted into anything.
func (c RhythmConfig) AnyEnabled() bool {
	for _, kind := range rhythmKinds {
		if c.Enabled[kind] {
			return true
		}
	}
	return false
}

func parseClock(v string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(v), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("time %q must be HH:MM", v)
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("time %q must be HH:MM", v)
	}
	return h, m, nil
}

func clockMinutes(v string) int {
	h, m, err := parseClock(v)
	if err != nil {
		return -1
	}
	return h*60 + m
}

// InQuietHours reports whether local time t falls in the quiet
// window, which may wrap midnight (22:00-07:00). Equal start and end
// means no quiet window.
func (c RhythmConfig) InQuietHours(t time.Time) bool {
	start, end := clockMinutes(c.QuietStart), clockMinutes(c.QuietEnd)
	if start < 0 || end < 0 || start == end {
		return false
	}
	at := t.Hour()*60 + t.Minute()
	if start < end {
		return at >= start && at < end
	}
	return at >= start || at < end
}

// ValidateRhythm checks a proposed config before preview or apply.
func ValidateRhythm(c RhythmConfig) error {
	c = c.withDefaults()
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return fmt.Errorf("%w: I do not know the timezone %q. Use a name like Africa/Lagos, Europe/London, or Asia/Tokyo.", ErrInvalid, c.Timezone)
	}
	for _, kind := range rhythmKinds {
		if _, _, err := parseClock(c.Times[kind]); err != nil {
			return fmt.Errorf("%w: %s %v", ErrInvalid, kind, err)
		}
	}
	for _, v := range []string{c.QuietStart, c.QuietEnd} {
		if _, _, err := parseClock(v); err != nil {
			return fmt.Errorf("%w: quiet hours %v", ErrInvalid, err)
		}
	}
	if c.DailyCap < 1 || c.DailyCap > len(rhythmKinds) {
		return fmt.Errorf("%w: the daily limit must be between 1 and %d. Pick a number in that range.", ErrInvalid, len(rhythmKinds))
	}
	for kind := range c.Enabled {
		if _, ok := KindFromJobID(JobID(kind)); !ok || !contains(rhythmKinds, kind) {
			return fmt.Errorf("%w: I do not know the rhythm kind %q. Pick one from the list.", ErrInvalid, kind)
		}
	}
	// A draft scheduled inside quiet hours would be skipped every
	// day; refuse the contradiction at setup instead.
	for _, kind := range rhythmKinds {
		if !c.Enabled[kind] {
			continue
		}
		h, m, _ := parseClock(c.Times[kind])
		probe := time.Date(2026, 1, 5, h, m, 0, 0, time.UTC)
		if c.InQuietHours(probe) {
			return fmt.Errorf("%w: %s at %s falls in quiet hours %s-%s; move one of them",
				ErrInvalid, kind, c.Times[kind], c.QuietStart, c.QuietEnd)
		}
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// cronFor renders the scheduler cron for a kind. Mistake review is
// weekly on Sunday; the others are daily.
func cronFor(kind, clock string) string {
	h, m, _ := parseClock(clock)
	if kind == RhythmMistake {
		return fmt.Sprintf("%d %d * * 0", m, h)
	}
	return fmt.Sprintf("%d %d * * *", m, h)
}

// followThroughHeading names the follow-through block for one rhythm
// kind: what needs the owner today, what moved or still waits, and
// what the loop itself got wrong.
func followThroughHeading(kind string) string {
	switch kind {
	case RhythmEvening:
		return "Follow-through today:"
	case RhythmMistake:
		return "Follow-through mistakes:"
	}
	return "Follow-through for today:"
}

func rhythmLabel(kind string) string {
	switch kind {
	case RhythmMorning:
		return "Morning plan"
	case RhythmEvening:
		return "Evening review"
	case RhythmMistake:
		return "Mistake review"
	}
	return kind
}

// RhythmPlan is one previewed or applied rhythm: the config, the jobs
// it implies, and the guardrails restated so confirmation is informed.
type RhythmPlan struct {
	Config  RhythmConfig    `json:"config"`
	Jobs    []scheduler.Job `json:"jobs,omitempty"`
	Applied bool            `json:"applied"`
	Notes   []string        `json:"notes,omitempty"`
}

// Preview validates a proposed config and shows exactly what Apply
// would plant. It writes nothing.
func (s *Service) Preview(actorID int64, proposed RhythmConfig) (RhythmPlan, error) {
	if err := s.checkOwner(actorID); err != nil {
		return RhythmPlan{}, err
	}
	cfg := proposed.withDefaults()
	if err := ValidateRhythm(cfg); err != nil {
		return RhythmPlan{}, err
	}
	plan := RhythmPlan{Config: cfg, Notes: []string{
		"Draft only: each run prepares a cited draft for you and sends nothing to anyone else.",
		fmt.Sprintf("Quiet hours %s-%s %s; at most %d draft(s) a day.", cfg.QuietStart, cfg.QuietEnd, cfg.Timezone, cfg.DailyCap),
	}}
	for _, kind := range rhythmKinds {
		if !cfg.Enabled[kind] {
			continue
		}
		job := s.rhythmJob(kind, cfg)
		if next, err := scheduler.NextRun(job, s.now()); err == nil {
			job.NextRunAt = next
		}
		plan.Jobs = append(plan.Jobs, job)
	}
	if len(plan.Jobs) == 0 {
		plan.Notes = append(plan.Notes, "Nothing enabled: applying this turns the rhythm off.")
	}
	return plan, nil
}

func (s *Service) rhythmJob(kind string, cfg RhythmConfig) scheduler.Job {
	return scheduler.Job{
		ID:          JobID(kind),
		Name:        rhythmLabel(kind) + " (draft)",
		Prompt:      "Rhythm draft: " + kind + ". Generated from audit, health, jobs, and sourced metrics; draft only, no external sends.",
		ChatID:      s.OwnerID,
		CreatorID:   s.OwnerID,
		CreatorRole: "owner",
		Scope:       config.PrivacyOwner,
		Cron:        cronFor(kind, cfg.Times[kind]),
		Timezone:    cfg.Timezone,
	}
}

// Apply plants or updates the rhythm jobs and stores the config.
// Confirm must be true: preview alone never schedules anything.
// Re-applying the same config updates the same fixed job ids, so it
// is idempotent; disabling a kind removes its job.
func (s *Service) Apply(actorID int64, proposed RhythmConfig, confirm bool) (RhythmPlan, error) {
	if err := s.checkOwner(actorID); err != nil {
		return RhythmPlan{}, err
	}
	if !confirm {
		return RhythmPlan{}, ErrConfirm
	}
	plan, err := s.Preview(actorID, proposed)
	if err != nil {
		return RhythmPlan{}, err
	}
	cfg := plan.Config
	if cfg.AnyEnabled() {
		if s.OwnerID <= 0 {
			return RhythmPlan{}, fmt.Errorf("%w: rhythm drafts deliver to the owner chat, so an owner id must be configured first", ErrInvalid)
		}
		if strings.TrimSpace(s.SchedulerFile) == "" {
			return RhythmPlan{}, fmt.Errorf("%w: no scheduler file configured", ErrInvalid)
		}
	}
	if strings.TrimSpace(s.SchedulerFile) != "" {
		store, err := scheduler.New(s.SchedulerFile)
		if err != nil {
			return RhythmPlan{}, err
		}
		for _, kind := range rhythmKinds {
			id := JobID(kind)
			if !cfg.Enabled[kind] {
				if _, err := store.Remove(id); err != nil {
					return RhythmPlan{}, err
				}
				continue
			}
			job := s.rhythmJob(kind, cfg)
			if next, err := scheduler.NextRun(job, s.now()); err == nil {
				job.NextRunAt = next
			}
			if existing, err := store.Get(id); err == nil {
				job.CreatedAt = existing.CreatedAt
				job.RunCount = existing.RunCount
				job.LastRunAt = existing.LastRunAt
				job.LastStatus = existing.LastStatus
				if err := store.Update(id, func(j *scheduler.Job) error {
					*j = job
					return nil
				}); err != nil {
					return RhythmPlan{}, err
				}
			} else if err := store.Add(job); err != nil {
				return RhythmPlan{}, err
			}
		}
	}
	s.mu.Lock()
	doc, err := s.load()
	if err == nil {
		cfg.UpdatedAt = s.now().UTC()
		doc.Rhythm = cfg
		err = s.save(doc)
	}
	s.mu.Unlock()
	if err != nil {
		return RhythmPlan{}, err
	}
	plan.Config = cfg
	plan.Applied = true
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    "rhythm.applied",
		Actor:   auditlog.Actor{ID: strconv.FormatInt(actorID, 10), Role: "owner", Source: "metrics"},
		Scope:   config.PrivacyOwner,
		Outcome: "ok",
		Summary: "Rhythm applied: " + enabledKinds(cfg),
		Detail: map[string]string{
			"timezone": cfg.Timezone, "quiet": cfg.QuietStart + "-" + cfg.QuietEnd,
			"daily_cap": strconv.Itoa(cfg.DailyCap),
		},
	})
	return plan, nil
}

func enabledKinds(cfg RhythmConfig) string {
	var on []string
	for _, kind := range rhythmKinds {
		if cfg.Enabled[kind] {
			on = append(on, kind)
		}
	}
	if len(on) == 0 {
		return "off"
	}
	return strings.Join(on, ",")
}

// Rhythm returns the stored config, owner-only.
func (s *Service) Rhythm(actorID int64) (RhythmConfig, error) {
	if err := s.checkOwner(actorID); err != nil {
		return RhythmConfig{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return RhythmConfig{}, err
	}
	return doc.Rhythm, nil
}

// Decision is the fire-time verdict for one rhythm kind.
type Decision struct {
	Allow  bool   `json:"allow"`
	Reason string `json:"reason"`
}

// Decide checks enabled, quiet hours, the daily cap, and the
// once-per-kind-per-day rule without recording anything.
func (s *Service) Decide(kind string, now time.Time) Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return Decision{Reason: "I cannot see your rhythm settings right now. Try again in a moment."}
	}
	return decide(doc, kind, now)
}

func decide(doc document, kind string, now time.Time) Decision {
	cfg := doc.Rhythm.withDefaults()
	if !contains(rhythmKinds, kind) {
		return Decision{Reason: "I do not know that rhythm kind"}
	}
	if !cfg.Enabled[kind] {
		return Decision{Reason: kind + " rhythm is off"}
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		loc = time.UTC
	}
	local := now.In(loc)
	if cfg.InQuietHours(local) {
		return Decision{Reason: fmt.Sprintf("quiet hours %s-%s %s", cfg.QuietStart, cfg.QuietEnd, cfg.Timezone)}
	}
	today := local.Format("2006-01-02")
	count := 0
	for _, d := range doc.Deliveries {
		if d.Date != today {
			continue
		}
		count++
		if d.Kind == kind {
			return Decision{Reason: kind + " draft already delivered today"}
		}
	}
	if count >= cfg.DailyCap {
		return Decision{Reason: fmt.Sprintf("today's limit of %d drafts is reached", cfg.DailyCap)}
	}
	return Decision{Allow: true, Reason: "ok"}
}

// ClaimDelivery atomically decides and, when allowed, records the
// delivery so a duplicate fire the same day is refused. The caller
// delivers the draft only after a successful claim.
func (s *Service) ClaimDelivery(kind string, now time.Time) Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.load()
	if err != nil {
		return Decision{Reason: "I cannot see your rhythm settings right now. Try again in a moment."}
	}
	decision := decide(doc, kind, now)
	if !decision.Allow {
		return decision
	}
	loc, err := time.LoadLocation(doc.Rhythm.withDefaults().Timezone)
	if err != nil {
		loc = time.UTC
	}
	doc.Deliveries = append(doc.Deliveries, delivery{
		Kind: kind, Date: now.In(loc).Format("2006-01-02"), At: now.UTC(),
	})
	// Keep a fortnight of delivery history; the cap only reads today.
	cutoff := now.AddDate(0, 0, -14)
	kept := doc.Deliveries[:0]
	for _, d := range doc.Deliveries {
		if d.At.After(cutoff) {
			kept = append(kept, d)
		}
	}
	doc.Deliveries = kept
	if err := s.save(doc); err != nil {
		return Decision{Reason: "record delivery: " + err.Error()}
	}
	return decision
}

// DraftInputs is everything a rhythm draft may cite. Callers gather
// the live pieces; the builder itself is pure and deterministic.
type DraftInputs struct {
	Kind    string
	Now     time.Time
	Metrics []Record
	Audit   []auditlog.Event
	Health  *health.Report
	Jobs    []scheduler.Job
	// FollowThrough is the pre-rendered follow-through digest block,
	// section titles included, computed by the caller from the
	// registry. Lines, not registry types: this package must not
	// import the follow-through store. Empty renders nothing.
	FollowThrough []string
}

// BuildDraft renders one rhythm draft. Every number cites its
// source: metric lines carry their record citation, audit counts
// name the seq range, health names its generation time, jobs name
// their ids. Suggestions follow from the cited evidence only.
func BuildDraft(in DraftInputs) string {
	kind := in.Kind
	if !contains(rhythmKinds, kind) {
		kind = RhythmMorning
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s draft (%s)\n", rhythmLabel(kind), in.Now.UTC().Format("2006-01-02 15:04 UTC"))

	// Metrics, cited, with stale and missing flagged.
	report := RenderReport(in.Metrics, config.PrivacyOwner, "Sourced metrics", nil, in.Now)
	b.WriteString("\n" + report.Text + "\n")

	// Audit window summary.
	failures := 0
	var firstSeq, lastSeq int64
	for _, e := range in.Audit {
		if firstSeq == 0 || e.Seq < firstSeq {
			firstSeq = e.Seq
		}
		if e.Seq > lastSeq {
			lastSeq = e.Seq
		}
		if isFailure(e) {
			failures++
		}
	}
	if len(in.Audit) > 0 {
		fmt.Fprintf(&b, "\nAudit: %d event(s), %d failure(s) [source: audit seq %d-%d]\n",
			len(in.Audit), failures, firstSeq, lastSeq)
	} else {
		b.WriteString("\nAudit: no events in window [source: audit log]\n")
	}
	if kind == RhythmMistake && failures > 0 {
		b.WriteString("Failures to review:\n")
		shown := 0
		for _, e := range in.Audit {
			if !isFailure(e) || shown >= 10 {
				continue
			}
			fmt.Fprintf(&b, "- %s %s outcome=%s [source: audit seq %d]\n",
				e.Time.UTC().Format("2006-01-02"), e.Type, e.Outcome, e.Seq)
			shown++
		}
	}

	// Health.
	if in.Health != nil {
		fmt.Fprintf(&b, "\nHealth: %s (%d healthy, %d degraded, %d unhealthy, %d unknown) [source: health report generated %s, version %s]\n",
			in.Health.Status, in.Health.Counts.Healthy, in.Health.Counts.Degraded,
			in.Health.Counts.Unhealthy, in.Health.Counts.Unknown,
			in.Health.GeneratedAt.UTC().Format("2006-01-02 15:04 UTC"), in.Health.Version)
		for _, check := range in.Health.Problems() {
			fmt.Fprintf(&b, "- %s: %s [source: health check %s]\n", check.Name, check.Summary, check.ID)
		}
	} else {
		b.WriteString("\nHealth: not collected for this draft; no status claimed.\n")
	}

	// Jobs.
	var failedJobs, upcoming []scheduler.Job
	for _, job := range in.Jobs {
		if job.LastStatus == scheduler.StatusError {
			failedJobs = append(failedJobs, job)
		}
		if !job.NextRunAt.IsZero() && job.NextRunAt.After(in.Now) && job.NextRunAt.Before(in.Now.Add(24*time.Hour)) {
			upcoming = append(upcoming, job)
		}
	}
	sort.Slice(upcoming, func(i, j int) bool { return upcoming[i].NextRunAt.Before(upcoming[j].NextRunAt) })
	if kind == RhythmMorning && len(upcoming) > 0 {
		b.WriteString("\nScheduled in the next day:\n")
		for _, job := range upcoming {
			fmt.Fprintf(&b, "- %s at %s [source: scheduler job %s]\n",
				job.Name, job.NextRunAt.UTC().Format("2006-01-02 15:04 UTC"), job.ID)
		}
	}
	for _, job := range failedJobs {
		fmt.Fprintf(&b, "\nJob needing attention: %s last failed (%s) [source: scheduler job %s]\n",
			job.Name, clip(job.LastError, 160), job.ID)
	}

	// Follow-through: open commitments the loop is watching, ready, or
	// holding for a decision. The caller computed and deduped the
	// lines; an empty block is silence, not a heading over nothing.
	if len(in.FollowThrough) > 0 {
		b.WriteString("\n" + followThroughHeading(kind) + "\n")
		for _, line := range in.FollowThrough {
			b.WriteString(line + "\n")
		}
	}

	// Improvement suggestions, each tied to evidence above.
	var suggestions []string
	for _, name := range report.Stale {
		suggestions = append(suggestions, "Refresh "+name+": its source observation is stale.")
	}
	if len(report.Flagged) > 0 {
		suggestions = append(suggestions, "Fix or delete flagged metric records so reports stop excluding them.")
	}
	if len(in.Metrics) == 0 {
		suggestions = append(suggestions, "Record one sourced metric (ceraa metrics add) so this draft can cite a real number.")
	}
	if failures > 0 && kind != RhythmMistake {
		suggestions = append(suggestions, "Review the audit failures above before they repeat; the mistake review lists them by seq.")
	}
	if in.Health != nil && len(in.Health.Problems()) > 0 {
		suggestions = append(suggestions, "Clear the health problems above; they are the cheapest reliability win available.")
	}
	if len(failedJobs) > 0 {
		suggestions = append(suggestions, "Fix or remove the failed scheduled job(s) above so the schedule stays trustworthy.")
	}
	if len(suggestions) > 0 {
		b.WriteString("\nSuggested improvements:\n")
		for _, s := range suggestions {
			b.WriteString("- " + s + "\n")
		}
	}
	b.WriteString("\nDraft only. Nothing was sent anywhere else; review before acting on it.")
	return b.String()
}

func isFailure(e auditlog.Event) bool {
	switch strings.ToLower(strings.TrimSpace(e.Outcome)) {
	case "error", "failed", "failure", "denied", "blocked":
		return true
	}
	return strings.HasSuffix(e.Type, ".failed") || strings.HasSuffix(e.Type, ".error")
}

// GatherInputs reads the live sources for a draft: owner-scope
// metrics, owner audit events in the window (today for morning and
// evening, seven days for mistake review), and scheduler jobs. The
// health report is supplied by the caller, which owns the live
// collector; nil is honest and renders as not collected.
func (s *Service) GatherInputs(kind string, healthReport *health.Report) (DraftInputs, error) {
	now := s.now()
	records, err := s.List(s.OwnerID, config.PrivacyOwner)
	if err != nil {
		// Local operator with no configured owner: actor 0.
		records, err = s.List(0, config.PrivacyOwner)
		if err != nil {
			return DraftInputs{}, err
		}
	}
	since := now.AddDate(0, 0, -1)
	if kind == RhythmMistake {
		since = now.AddDate(0, 0, -7)
	}
	events, err := auditlog.Read(auditlog.Filter{Since: since, Limit: 500})
	if err != nil {
		events = nil
	}
	var ownerEvents []auditlog.Event
	for _, e := range events {
		// Group-scoped audit never enters an owner draft.
		if e.Scope == "" || e.Scope == config.PrivacyOwner || e.Scope == config.PrivacyShared {
			ownerEvents = append(ownerEvents, e)
		}
	}
	var jobs []scheduler.Job
	if strings.TrimSpace(s.SchedulerFile) != "" {
		jobs, _ = scheduler.ListFile(s.SchedulerFile)
	}
	return DraftInputs{
		Kind: kind, Now: now, Metrics: records,
		Audit: ownerEvents, Health: healthReport, Jobs: jobs,
	}, nil
}
