package memrie

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/logger"
)

// Migration moves the old stores into the engine once, and export
// moves them back. The old files are never deleted: they are the
// rollback, and CERAA_MEMORY_ENGINE=off reads them exactly as
// before. Import is idempotent by claim id, so a re-run after a
// partial failure converges instead of duplicating.

// Layout names every old-store location migration reads.
type Layout struct {
	ClaimsFile string
	BondFile   string
	NotesDir   string
	// SessionsDir holds *.memory.json compaction archives.
	SessionsDir string
}

func DefaultLayout(sessionsDir string) Layout {
	return Layout{
		ClaimsFile:  config.ClaimsFile(),
		BondFile:    config.BondFile(),
		NotesDir:    config.NotesDir(),
		SessionsDir: sessionsDir,
	}
}

type MigrateReport struct {
	Claims   int  `json:"claims"`
	Notes    int  `json:"notes"`
	Episodes int  `json:"episodes"`
	Bond     bool `json:"bond"`
	Skipped  int  `json:"skipped"`
}

// kindFor maps a Ceraa claim type onto an engine claim kind. The
// engine kinds are the hot-delta vocabulary (rule, correction,
// decision, constraint, preference, fact); profile, goal and
// person claims are facts with provenance, not hard claims.
func kindFor(t config.ClaimType) string {
	switch t {
	case config.ClaimPreference:
		return "preference"
	case config.ClaimConstraint:
		return "constraint"
	case config.ClaimDecision:
		return "decision"
	default:
		return "fact"
	}
}

func confidenceFor(s string) float64 {
	if strings.EqualFold(s, "high") {
		return 0.9
	}
	return 0.7
}

// trustRank maps ClaimTrust onto the engine's integer trust scale,
// preserving its order and its equalities: remember-high 8,
// goal-close-high 7, remember-medium 6, legacy-empty-high 5,
// compaction-high and goal-close-medium 4, legacy-empty-medium 3,
// compaction-medium and extractor-high 2, extractor-medium 1. The
// engine harvest stamps rank 4 (compaction-high), so a harvested
// correction and a migrated claim compare on one scale. Sending no
// trust (the old behaviour) left every migrated claim at 0, where
// key supersession could never retire anything and equal-trust
// versions piled up active.
func trustRank(c config.Claim) int {
	switch t := config.ClaimTrust(c); {
	case t >= 0.95:
		return 8
	case t >= 0.875:
		return 7
	case t >= 0.825:
		return 6
	case t >= 0.775:
		return 5
	case t >= 0.70:
		return 4
	case t >= 0.625:
		return 3
	case t >= 0.525:
		return 2
	default:
		return 1
	}
}

// claimParams translates one stored claim. Scope becomes the
// privacy scope (who may see it), which is the engine's scope;
// the topic scope rides in source so nothing is silently dropped.
//
// Status, trust, the supersedes link, and the author ride along:
// the engine inserts a superseded or forgotten claim already
// retired, so migration cannot resurrect it in any import order
// or on re-migration, and key supersession sees the same trust
// ordering the old store resolved conflicts with. valid_from is
// deliberately not sent: the old store leaves equal-trust
// versions undetermined, and dating them by creation time would
// silently settle conflicts the owner never settled.
func claimParams(c config.Claim) map[string]any {
	source := c.Source
	if source == "" {
		source = "migration"
	}
	if c.Scope != "" && c.Scope != "global" {
		source += " topic:" + c.Scope
	}
	privacy := config.NormalizePrivacy(c.Privacy)
	p := map[string]any{
		"id": c.ID, "kind": kindFor(c.Type), "text": c.Text,
		"scope": privacy, "source": source,
		"session": c.SessionID, "confidence": confidenceFor(c.Confidence),
		"recorded_at": c.CreatedAt.UnixMilli(),
		"trust":       trustRank(c),
	}
	switch c.Status {
	case config.ClaimSuperseded, config.ClaimForgotten:
		p["status"] = string(c.Status)
	default:
		p["status"] = string(config.ClaimActive)
	}
	if c.Key != "" {
		key := c.Key
		if c.Scope != "" && c.Scope != "global" {
			// The old conflict group is key + topic scope +
			// privacy; the engine groups by key + privacy scope.
			// Namespace the key by topic so same-key claims from
			// different topics cannot retire or undetermine each
			// other in the engine.
			key = c.Scope + "|" + key
		}
		p["key"] = key
	}
	if c.Supersedes != "" {
		p["supersedes"] = c.Supersedes
	}
	if author := config.ClaimAuthor(privacy, c.AuthorID); author != "" {
		p["author_id"] = author
	}
	return p
}

// Migrate imports claims (all statuses, so forgotten stays
// forgotten), bond manual prose, notes, and compaction archives
// as episodes. Per-item failures count as skipped, never abort:
// a half-migrated engine in shadow mode is measurable, a wedged
// startup is not.
func (c *Client) Migrate(ctx context.Context, layout Layout) (MigrateReport, error) {
	var rep MigrateReport
	claims, err := config.LoadClaims(layout.ClaimsFile)
	if err != nil {
		return rep, fmt.Errorf("load claims: %w", err)
	}
	// Chronological order for a readable import; correctness does
	// not depend on it. The engine inserts retired claims retired
	// and reconciles each key group as a whole, so any order, and
	// any re-run, converges on the same settled set.
	sort.SliceStable(claims, func(i, j int) bool {
		if !claims[i].CreatedAt.Equal(claims[j].CreatedAt) {
			return claims[i].CreatedAt.Before(claims[j].CreatedAt)
		}
		return claims[i].ID < claims[j].ID
	})
	for _, cl := range claims {
		var out map[string]any
		if err := c.CallLong(ctx, 30*time.Second, "claim", claimParams(cl), &out); err != nil {
			rep.Skipped++
			continue
		}
		rep.Claims++
	}
	if manual := bondManual(layout.BondFile); manual != "" {
		var out map[string]any
		if err := c.CallLong(ctx, 30*time.Second, "bond_manual", map[string]any{
			"scope": config.PrivacyOwner, "text": manual,
		}, &out); err == nil {
			rep.Bond = true
		} else {
			rep.Skipped++
		}
	}
	notes, skipped := c.migrateNotes(ctx, layout.NotesDir)
	rep.Notes, rep.Skipped = notes, rep.Skipped+skipped
	episodes, skipped := c.migrateArchives(ctx, layout.SessionsDir)
	rep.Episodes, rep.Skipped = episodes, rep.Skipped+skipped
	logger.Get().Info(fmt.Sprintf("memrie: migration claims=%d notes=%d episodes=%d bond=%v skipped=%d",
		rep.Claims, rep.Notes, rep.Episodes, rep.Bond, rep.Skipped))
	return rep, nil
}

// bondManual is bond.md minus the generated sections: the
// operator's own prose, which the engine must preserve verbatim.
func bondManual(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	body := string(raw)
	for _, pair := range [][2]string{
		{"<!-- ceraa:generated-bond -->", "<!-- /ceraa:generated-bond -->"},
		{"<!-- ceraa:generated-memory -->", "<!-- /ceraa:generated-memory -->"},
		{"<!-- memrie:generated:start -->", "<!-- memrie:generated:end -->"},
	} {
		for {
			start := strings.Index(body, pair[0])
			if start < 0 {
				break
			}
			end := strings.Index(body[start:], pair[1])
			if end < 0 {
				body = body[:start]
				break
			}
			body = body[:start] + body[start+end+len(pair[1]):]
		}
	}
	// Drop frontmatter and the detail index headings the generated
	// core owns; keep the prose lines.
	var kept []string
	inFront := false
	for i, line := range strings.Split(body, "\n") {
		if i == 0 && strings.TrimSpace(line) == "---" {
			inFront = true
			continue
		}
		if inFront {
			if strings.TrimSpace(line) == "---" {
				inFront = false
			}
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func (c *Client) migrateNotes(ctx context.Context, notesDir string) (int, int) {
	if notesDir == "" {
		return 0, 0
	}
	imported, skipped := 0, 0
	_ = filepath.WalkDir(notesDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			skipped++
			return nil
		}
		rel, _ := filepath.Rel(notesDir, path)
		kind := "topic"
		switch strings.Split(rel, string(filepath.Separator))[0] {
		case "people":
			kind = "person"
		case "groups":
			kind = "group"
		}
		name := strings.TrimSuffix(d.Name(), filepath.Ext(d.Name()))
		var out map[string]any
		if err := c.CallLong(ctx, 30*time.Second, "note", map[string]any{
			"kind": kind, "name": name, "scope": config.NotePrivacy(path), "body": string(raw),
		}, &out); err != nil {
			skipped++
			return nil
		}
		imported++
		return nil
	})
	return imported, skipped
}

type archiveEntry struct {
	At      time.Time `json:"at"`
	Privacy string    `json:"privacy"`
	Memory  string    `json:"memory"`
	Summary string    `json:"summary"`
}

type archiveFile struct {
	SessionID string         `json:"session_id"`
	Entries   []archiveEntry `json:"entries"`
}

func (c *Client) migrateArchives(ctx context.Context, sessionsDir string) (int, int) {
	if sessionsDir == "" {
		return 0, 0
	}
	files, err := filepath.Glob(filepath.Join(sessionsDir, "*.memory.json"))
	if err != nil {
		return 0, 0
	}
	imported, skipped := 0, 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			skipped++
			continue
		}
		var af archiveFile
		if err := json.Unmarshal(raw, &af); err != nil {
			skipped++
			continue
		}
		session := af.SessionID
		if session == "" {
			session = strings.TrimSuffix(filepath.Base(file), ".memory.json")
		}
		for _, e := range af.Entries {
			summary := e.Memory
			if summary == "" {
				summary = e.Summary
			}
			if strings.TrimSpace(summary) == "" {
				continue
			}
			var out map[string]any
			params := map[string]any{
				"summary": summary, "scope": config.NormalizePrivacy(e.Privacy),
				"session": session, "importance": 0.5,
			}
			if !e.At.IsZero() {
				params["recorded_at"] = e.At.UnixMilli()
			}
			if err := c.CallLong(ctx, 30*time.Second, "episode", params, &out); err != nil {
				skipped++
				continue
			}
			imported++
		}
	}
	return imported, skipped
}

// ExportBack writes the engine state back to a directory in the
// old layout (claims.jsonl, bond.md, notes/...), the rollback
// artefact if cutover is ever reversed after engine-only writes.
func (c *Client) ExportBack(ctx context.Context, dir, scope string) (map[string]any, error) {
	if scope == "" {
		scope = config.PrivacyOwner
	}
	var out map[string]any
	err := c.CallLong(ctx, 60*time.Second, "export", map[string]any{
		"path": dir, "scope": scope,
	}, &out)
	return out, err
}

// markerPath records a completed migration beside the database.
func (c *Client) markerPath() string { return c.db + ".migrated" }

// EnsureMigrated runs Migrate once per database. The marker is
// written only after a clean run with nothing skipped, so a crash
// mid-migration and a partial import both retry on the next start;
// claim ids make the retry converge. Writing the marker after a
// run with skipped items once stranded those items forever.
func (c *Client) EnsureMigrated(ctx context.Context, layout Layout) (MigrateReport, bool, error) {
	if _, err := os.Stat(c.markerPath()); err == nil {
		return MigrateReport{}, false, nil
	}
	rep, err := c.Migrate(ctx, layout)
	if err != nil {
		return rep, true, err
	}
	if rep.Skipped > 0 {
		return rep, true, fmt.Errorf("migration incomplete: %d item(s) skipped; will retry on next start", rep.Skipped)
	}
	raw, _ := json.Marshal(rep)
	if err := os.WriteFile(c.markerPath(), raw, 0o644); err != nil {
		return rep, true, err
	}
	return rep, true, nil
}
