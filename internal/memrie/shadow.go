package memrie

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/internal/config"
)

// Shadow diff classification: which old/new disagreements block
// cutover and which are the improvement shadow mode exists to
// measure. A blocker is a correctness or privacy failure the
// engine must not ship with: a hit the run scope may not see, an
// active constraint or hot-delta rule the old block carried and
// the engine dropped, a forgotten or superseded claim resurfacing,
// a budget or item-cap overrun, a bond hash changing inside one
// session epoch, or the sidecar degrading at all. Everything else
// is expected: Memrie-only semantic additions, old-only weak
// lexical drops, and neutral one-for-one replacements. Expected
// does not mean verified good; sampled quality review of the
// diffs stays a manual gate (see CutoverGate).

// Classification is the per-record verdict.
type Classification string

const (
	ClassClean    Classification = "clean"
	ClassExpected Classification = "expected"
	ClassBlocker  Classification = "blocker"
)

// Blocker kinds, stable strings for gate aggregation.
const (
	BlockerScopeViolation    = "scope_violation"
	BlockerDroppedConstraint = "dropped_constraint"
	BlockerDroppedHotDelta   = "dropped_hot_delta"
	BlockerResurfacedRetired = "resurfaced_retired"
	BlockerBudgetOverrun     = "budget_overrun"
	BlockerItemCapOverrun    = "item_cap_overrun"
	BlockerBondInstability   = "bond_instability"
	BlockerSidecarDegraded   = "sidecar_degraded"
)

// HitMeta is the classification view of one old or new hit: no
// text, only what the verdict needs. Kind is the claim type or
// engine kind ("constraint", "preference", "fact", ...). Status
// is "active", "superseded", "forgotten", "undetermined", or ""
// when the source does not stamp it. Scope is the privacy stamp;
// ScopeKnown separates an unstamped hit (scope unknown, no
// verdict) from a stamp of "" (owner-private, the legacy rule).
// Hot marks an old hot-delta overlay item.
type HitMeta struct {
	ID         string `json:"id"`
	Kind       string `json:"kind,omitempty"`
	Status     string `json:"status,omitempty"`
	Scope      string `json:"scope,omitempty"`
	ScopeKnown bool   `json:"-"`
	Hot        bool   `json:"hot,omitempty"`
}

// Blocker is one hard failure in a diff.
type Blocker struct {
	Kind   string `json:"kind"`
	ID     string `json:"id,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ExpectedCounts tallies the non-blocking disagreement. Counts
// exclude ids already named by a blocker, so a dropped
// constraint is never also counted as a weak lexical drop.
type ExpectedCounts struct {
	SemanticAdditions   int `json:"semantic_additions"`
	WeakLexicalDrops    int `json:"weak_lexical_drops"`
	NeutralReplacements int `json:"neutral_replacements"`
}

func (e ExpectedCounts) total() int {
	return e.SemanticAdditions + e.WeakLexicalDrops + e.NeutralReplacements
}

// ClassifyInput is everything one diff verdict needs. Zero
// BudgetChars or ItemCap disables that check (cap unknown).
// Bond fields are optional: set PrevBondHash only when the
// caller observed the same session's previous bond, and
// BondEpochChanged when a fold, tier change, or new session
// legitimately refreshed it between observations.
type ClassifyInput struct {
	RunScope    string
	Old         []HitMeta
	New         []HitMeta
	OldChars    int
	NewChars    int
	BudgetChars int
	ItemCap     int
	Degraded    string
	DegradeKind string

	BondHash         string
	PrevBondHash     string
	BondEpochChanged bool
}

// Verdict is the classification of one diff.
type Verdict struct {
	Classification Classification
	Blockers       []Blocker
	Expected       ExpectedCounts
	DegradeKind    string
}

// ClassifyDiff is pure: same input, same verdict, no I/O.
func ClassifyDiff(in ClassifyInput) Verdict {
	v := Verdict{DegradeKind: in.DegradeKind}
	if in.Degraded != "" {
		if v.DegradeKind == "" {
			v.DegradeKind = DegradeKindOf(in.Degraded)
		}
		v.Blockers = append(v.Blockers, Blocker{
			Kind:   BlockerSidecarDegraded,
			Detail: v.DegradeKind + ": " + in.Degraded,
		})
	}
	if in.BudgetChars > 0 && in.NewChars > in.BudgetChars {
		v.Blockers = append(v.Blockers, Blocker{
			Kind:   BlockerBudgetOverrun,
			Detail: fmt.Sprintf("new block %d chars over budget %d", in.NewChars, in.BudgetChars),
		})
	}
	if in.ItemCap > 0 && len(in.New) > in.ItemCap {
		v.Blockers = append(v.Blockers, Blocker{
			Kind:   BlockerItemCapOverrun,
			Detail: fmt.Sprintf("engine returned %d items over cap %d", len(in.New), in.ItemCap),
		})
	}
	if in.PrevBondHash != "" && in.BondHash != "" && in.PrevBondHash != in.BondHash && !in.BondEpochChanged {
		v.Blockers = append(v.Blockers, Blocker{
			Kind:   BlockerBondInstability,
			Detail: fmt.Sprintf("bond hash %s -> %s within one session epoch", in.PrevBondHash, in.BondHash),
		})
	}

	oldByID := metaByID(in.Old)
	newByID := metaByID(in.New)
	blocked := map[string]bool{}

	// New-side hard failures apply to every engine hit, shared
	// with the old block or not: a scope violation the old
	// matcher also made is still a violation.
	for _, h := range in.New {
		if (h.ScopeKnown || h.Scope != "") && !config.PrivacyVisible(in.RunScope, h.Scope) {
			v.Blockers = append(v.Blockers, Blocker{
				Kind:   BlockerScopeViolation,
				ID:     h.ID,
				Detail: fmt.Sprintf("hit scope %q not visible to run scope %q", config.NormalizePrivacy(h.Scope), in.RunScope),
			})
			blocked[h.ID] = true
		}
		switch strings.ToLower(strings.TrimSpace(h.Status)) {
		case "forgotten", "superseded":
			v.Blockers = append(v.Blockers, Blocker{
				Kind:   BlockerResurfacedRetired,
				ID:     h.ID,
				Detail: "engine surfaced a " + strings.ToLower(strings.TrimSpace(h.Status)) + " claim",
			})
			blocked[h.ID] = true
		}
	}

	// Old-only items: a dropped active constraint or hot-delta
	// rule blocks; any other drop is the weak lexical tail the
	// engine is expected to shed. An unstamped status on an old
	// item reads as active, because the old matcher and overlay
	// only surface active claims.
	var onlyOld, onlyNew []string
	for id, h := range oldByID {
		if _, ok := newByID[id]; ok {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(h.Status))
		active := status == "" || status == "active" || status == "undetermined"
		switch {
		case active && h.Hot:
			v.Blockers = append(v.Blockers, Blocker{
				Kind:   BlockerDroppedHotDelta,
				ID:     id,
				Detail: "hot-delta rule in old overlay missing from engine block",
			})
			blocked[id] = true
		case active && strings.EqualFold(strings.TrimSpace(h.Kind), "constraint"):
			v.Blockers = append(v.Blockers, Blocker{
				Kind:   BlockerDroppedConstraint,
				ID:     id,
				Detail: "active constraint in old block missing from engine block",
			})
			blocked[id] = true
		default:
			onlyOld = append(onlyOld, id)
		}
	}
	for id := range newByID {
		if _, ok := oldByID[id]; !ok && !blocked[id] {
			onlyNew = append(onlyNew, id)
		}
	}

	// Pair the remaining disagreement one-for-one as neutral
	// replacements; the excess on either side is additions or
	// drops. This is accounting, not a quality judgement.
	paired := min(len(onlyOld), len(onlyNew))
	v.Expected = ExpectedCounts{
		SemanticAdditions:   len(onlyNew) - paired,
		WeakLexicalDrops:    len(onlyOld) - paired,
		NeutralReplacements: paired,
	}

	sort.Slice(v.Blockers, func(i, j int) bool {
		if v.Blockers[i].Kind != v.Blockers[j].Kind {
			return v.Blockers[i].Kind < v.Blockers[j].Kind
		}
		return v.Blockers[i].ID < v.Blockers[j].ID
	})
	switch {
	case len(v.Blockers) > 0:
		v.Classification = ClassBlocker
	case v.Expected.total() > 0:
		v.Classification = ClassExpected
	default:
		v.Classification = ClassClean
	}
	return v
}

func metaByID(hits []HitMeta) map[string]HitMeta {
	out := make(map[string]HitMeta, len(hits))
	for _, h := range hits {
		if h.ID != "" {
			out[h.ID] = h
		}
	}
	return out
}

// DegradeKindOf buckets a sidecar failure string for the gate
// summary: timeout, backoff, protocol, unavailable, crash, or
// error. The full string stays in the record's degraded field.
func DegradeKindOf(msg string) string {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "timeout") || strings.Contains(m, "deadline"):
		return "timeout"
	case strings.Contains(m, "backing off"):
		return "backoff"
	case strings.Contains(m, "protocol mismatch"):
		return "protocol"
	case strings.Contains(m, "not resolved") || strings.Contains(m, "spawn") ||
		strings.Contains(m, "no such file") || strings.Contains(m, "executable file not found"):
		return "unavailable"
	case strings.Contains(m, "read:") || strings.Contains(m, "write:") ||
		strings.Contains(m, "eof") || strings.Contains(m, "broken pipe") ||
		strings.Contains(m, "connection reset"):
		return "crash"
	case strings.Contains(m, "context canceled") || strings.Contains(m, "context cancelled"):
		return "canceled"
	default:
		return "error"
	}
}

// ShadowLogPath is the jsonl the turn records append to.
func ShadowLogPath() string {
	return filepath.Join(filepath.Dir(DBPath()), "memrie-shadow.jsonl")
}

// CutoverGate summarises a soak window of shadow records. Ready
// means the automated half of the gate passed: enough records,
// over a long enough span, with zero blockers. It never means
// cutover is approved on its own: sampled quality review of the
// expected diffs is manual and listed in ManualChecks.
type CutoverGate struct {
	Records        int
	Clean          int
	Expected       int
	Blocked        int
	BlockersByKind map[string]int
	ByChannel      map[string]int
	ExpectedTotals ExpectedCounts
	Degraded       int
	FirstAt        time.Time
	LastAt         time.Time
	Span           time.Duration
	// Truncated marks a window read from the tail of a large
	// log; Records then counts the window, not the whole soak.
	Truncated    bool
	ZeroBlockers bool
	Ready        bool
	Reasons      []string
	ManualChecks []string
}

// SummarizeCutover folds records into the gate verdict. A
// minRecords or minSpan of zero disables that requirement.
// Records written before classification existed are reclassified
// from their stored fields where possible (degraded and diff
// ids); their blockers that need hit metadata cannot be
// recovered, which is one more reason the soak restarts at
// classification rollout.
func SummarizeCutover(records []TurnRecord, minRecords int, minSpan time.Duration) CutoverGate {
	g := CutoverGate{
		BlockersByKind: map[string]int{},
		ByChannel:      map[string]int{},
		ManualChecks:   []string{"sampled quality review of only_old/only_new diffs (not automated)"},
	}
	for _, rec := range records {
		g.Records++
		channel := rec.Channel
		if channel == "" {
			channel = "related"
		}
		g.ByChannel[channel]++
		if g.FirstAt.IsZero() || rec.At.Before(g.FirstAt) {
			g.FirstAt = rec.At
		}
		if rec.At.After(g.LastAt) {
			g.LastAt = rec.At
		}
		class := rec.Classification
		blockers := rec.Blockers
		if class == "" {
			v := classifyRecord(rec)
			class, blockers = v.Classification, v.Blockers
			rec.Expected = v.Expected
		}
		switch class {
		case ClassBlocker:
			g.Blocked++
		case ClassExpected:
			g.Expected++
		default:
			g.Clean++
		}
		for _, b := range blockers {
			g.BlockersByKind[b.Kind]++
		}
		g.ExpectedTotals.SemanticAdditions += rec.Expected.SemanticAdditions
		g.ExpectedTotals.WeakLexicalDrops += rec.Expected.WeakLexicalDrops
		g.ExpectedTotals.NeutralReplacements += rec.Expected.NeutralReplacements
		if rec.Degraded != "" {
			g.Degraded++
		}
	}
	if !g.FirstAt.IsZero() && !g.LastAt.IsZero() {
		g.Span = g.LastAt.Sub(g.FirstAt)
	}
	g.ZeroBlockers = g.Records > 0 && g.Blocked == 0
	if g.Records == 0 {
		g.Reasons = append(g.Reasons, "no shadow records yet")
	}
	if minRecords > 0 && g.Records < minRecords {
		g.Reasons = append(g.Reasons, fmt.Sprintf("soak records %d of %d required", g.Records, minRecords))
	}
	if minSpan > 0 && g.Span < minSpan {
		g.Reasons = append(g.Reasons, fmt.Sprintf("soak span %s of %s required", g.Span.Round(time.Minute), minSpan))
	}
	if g.Blocked > 0 {
		kinds := make([]string, 0, len(g.BlockersByKind))
		for k := range g.BlockersByKind {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		g.Reasons = append(g.Reasons, fmt.Sprintf("%d blocked records (%s); zero-blocker soak restarts after the fix", g.Blocked, strings.Join(kinds, ", ")))
	}
	g.Ready = len(g.Reasons) == 0 && g.ZeroBlockers
	return g
}

// classifyRecord re-derives a verdict from stored fields alone,
// for records written before classification or by callers that
// only filled the diff ids.
func classifyRecord(rec TurnRecord) Verdict {
	old := make([]HitMeta, 0, len(rec.OnlyOld))
	for _, id := range rec.OnlyOld {
		old = append(old, HitMeta{ID: id})
	}
	newHits := make([]HitMeta, 0, len(rec.OnlyNew))
	for _, id := range rec.OnlyNew {
		newHits = append(newHits, HitMeta{ID: id, Scope: rec.Scope})
	}
	return ClassifyDiff(ClassifyInput{
		RunScope:    rec.Scope,
		Old:         old,
		New:         newHits,
		NewChars:    rec.NewChars,
		BudgetChars: rec.BudgetChars,
		Degraded:    rec.Degraded,
		DegradeKind: rec.DegradeKind,
	})
}

const shadowLogTailBytes = 8 << 20

// ReadTurnRecords parses a shadow jsonl file. Malformed lines
// are counted in skipped, never fatal. A file larger than the
// tail bound is read from the tail and truncated reports true.
func ReadTurnRecords(path string) (records []TurnRecord, skipped int, truncated bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, false, err
	}
	defer f.Close()
	var r io.Reader = f
	if st, serr := f.Stat(); serr == nil && st.Size() > shadowLogTailBytes {
		if _, serr := f.Seek(st.Size()-shadowLogTailBytes, io.SeekStart); serr == nil {
			truncated = true
			// Drop the partial first line.
			br := bufio.NewReader(f)
			_, _ = br.ReadString('\n')
			r = br
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec TurnRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			skipped++
			continue
		}
		records = append(records, rec)
	}
	return records, skipped, truncated, sc.Err()
}

// CutoverGateSummary reads the default shadow log and folds it
// into the gate verdict. A missing log is an empty gate, not an
// error: shadow has simply not run yet.
func CutoverGateSummary(minRecords int, minSpan time.Duration) (CutoverGate, error) {
	records, _, truncated, err := ReadTurnRecords(ShadowLogPath())
	if err != nil {
		if os.IsNotExist(err) {
			return SummarizeCutover(nil, minRecords, minSpan), nil
		}
		return CutoverGate{}, err
	}
	g := SummarizeCutover(records, minRecords, minSpan)
	g.Truncated = truncated
	return g, nil
}
