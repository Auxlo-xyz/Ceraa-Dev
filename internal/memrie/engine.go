package memrie

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/logger"
)

// The facade the coordinator talks to. One shared client per
// process; the binary is resolved by the provision package and
// handed in, so this package never downloads anything itself.

var (
	sharedMu     sync.Mutex
	sharedClient *Client
	claimWrites  atomic.Int64
)

// Shared returns the process client for bin, creating it on first
// use. A later call with a different binary (provisioning healed
// mid-flight) replaces a client that never connected.
func Shared(bin string) *Client {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedClient == nil || (bin != "" && sharedClient.bin != bin && !sharedClient.Status().Running) {
		if sharedClient != nil {
			sharedClient.Close()
		}
		sharedClient = NewClient(bin, DBPath())
		// A client now exists: mirrors queued before connect flush.
		go FlushDualWrites()
	}
	return sharedClient
}

// NoteClaimWrites feeds the per-turn instrumentation: how many
// claims the harvest path wrote since the last turn record.
func NoteClaimWrites(n int) { claimWrites.Add(int64(n)) }

func takeClaimWrites() int64 { return claimWrites.Swap(0) }

// TurnRecord is one line of forgetting instrumentation: what the
// old matcher injected, what the engine would have, where they
// disagreed, how stale the bond snapshot is, and how many claims
// were written. Shadow mode exists to collect these before
// cutover; cutover keeps collecting so a regression is visible.
type TurnRecord struct {
	At   time.Time `json:"at"`
	Mode Mode      `json:"mode"`
	// Channel names the dual-run seam: related, hot_delta, or
	// bond. Empty on records written before classification.
	Channel     string   `json:"channel,omitempty"`
	Scope       string   `json:"scope"`
	Session     string   `json:"session,omitempty"`
	OldChars    int      `json:"old_chars"`
	NewChars    int      `json:"new_chars"`
	OldHits     int      `json:"old_hits"`
	NewHits     int      `json:"new_hits"`
	OnlyOld     []string `json:"only_old,omitempty"`
	OnlyNew     []string `json:"only_new,omitempty"`
	BondAgeSec  int64    `json:"bond_age_sec"`
	BondHash    string   `json:"bond_hash,omitempty"`
	ClaimWrites int64    `json:"claim_writes"`
	Degraded    string   `json:"degraded,omitempty"`
	// Classification is the shadow verdict (see shadow.go):
	// clean, expected, or blocker, with the hard failures and
	// expected-diff tallies that produced it.
	Classification Classification `json:"classification,omitempty"`
	Blockers       []Blocker      `json:"blockers,omitempty"`
	Expected       ExpectedCounts `json:"expected"`
	BudgetChars    int            `json:"budget_chars,omitempty"`
	ItemCap        int            `json:"item_cap,omitempty"`
	LatencyMs      int64          `json:"latency_ms,omitempty"`
	DegradeKind    string         `json:"degrade_kind,omitempty"`
}

// DiffIDs compares hit id sets. Old ids come from the injected
// block's claim lines; new ids from the engine hits.
func DiffIDs(oldIDs, newIDs []string) (onlyOld, onlyNew []string) {
	oldSet := map[string]bool{}
	for _, id := range oldIDs {
		oldSet[id] = true
	}
	newSet := map[string]bool{}
	for _, id := range newIDs {
		newSet[id] = true
	}
	for id := range oldSet {
		if !newSet[id] {
			onlyOld = append(onlyOld, id)
		}
	}
	for id := range newSet {
		if !oldSet[id] {
			onlyNew = append(onlyNew, id)
		}
	}
	sort.Strings(onlyOld)
	sort.Strings(onlyNew)
	return onlyOld, onlyNew
}

// RecordTurn appends the record beside the database and logs the
// one-line summary. Best effort: instrumentation never fails a turn.
func RecordTurn(rec TurnRecord) {
	if rec.At.IsZero() {
		rec.At = time.Now().UTC()
	}
	if rec.Classification == "" {
		v := classifyRecord(rec)
		rec.Classification, rec.Blockers, rec.Expected = v.Classification, v.Blockers, v.Expected
		if rec.DegradeKind == "" {
			rec.DegradeKind = v.DegradeKind
		}
	}
	// Claim writes are per-turn harvest accounting; only the
	// related record drains the counter, or a bond refresh or
	// hot-delta record earlier in the turn would steal the count.
	if rec.Channel == "" || rec.Channel == "related" {
		rec.ClaimWrites = takeClaimWrites()
	}
	logger.Get().Info(fmt.Sprintf(
		"memrie turn mode=%s channel=%s scope=%s class=%s blockers=%d expected=+%d/-%d/~%d old=%dch/%d new=%dch/%d only_old=%d only_new=%d bond_age=%ds claim_writes=%d latency_ms=%d degraded=%q",
		rec.Mode, rec.Channel, rec.Scope, rec.Classification, len(rec.Blockers),
		rec.Expected.SemanticAdditions, rec.Expected.WeakLexicalDrops, rec.Expected.NeutralReplacements,
		rec.OldChars, rec.OldHits, rec.NewChars, rec.NewHits,
		len(rec.OnlyOld), len(rec.OnlyNew), rec.BondAgeSec, rec.ClaimWrites, rec.LatencyMs, rec.Degraded))
	path := ShadowLogPath()
	if raw, err := json.Marshal(rec); err == nil {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.Write(append(raw, '\n'))
			_ = f.Close()
		}
	}
}

// RenderRelated renders engine hits as the <related-memory>
// block, same plain shape and aggregate cap as the old matcher so
// the model sees one format whichever engine served the turn: a
// sentence per hit, no kind or id labels. The ids still ride the
// shadow classification out of band (ConsultTurn), where they
// belong.
func RenderRelated(hits []Hit, budgetChars int) string {
	if len(hits) == 0 {
		return ""
	}
	lines := make([]string, 0, len(hits))
	for _, h := range hits {
		line := "- " + config.PlainSentence(h.Text) + renderMediaRef(h)
		if h.Status == "undetermined" {
			line = "- This is not settled yet, so do not treat it as settled: " + config.PlainSentence(h.Text) + renderMediaRef(h)
		}
		lines = append(lines, line)
	}
	if budgetChars <= 0 {
		budgetChars = 1800
	}
	for len(lines) > 1 && len(config.RelatedMemoryHeader)+len(strings.Join(lines, "\n")) > budgetChars {
		lines = lines[:len(lines)-1]
	}
	return "<related-memory>\n" + config.RelatedMemoryHeader + "\n" + strings.Join(lines, "\n") + "\n</related-memory>"
}

// RenderBond wraps engine bond text in the same <bond> envelope
// the Markdown render uses, capped to the tier budget.
func RenderBond(text string, budgetChars int) string {
	body := strings.TrimSpace(text)
	if body == "" {
		return ""
	}
	body = strings.ReplaceAll(body, "</bond>", "< /bond>")
	head := "<bond>\n" + config.BondHeader + "\n"
	const tail = "\n</bond>"
	if budgetChars <= 0 {
		budgetChars = 2600
	}
	room := budgetChars - len(head) - len(tail)
	if room <= 0 {
		return ""
	}
	if len(body) > room {
		body = body[:room]
		if i := strings.LastIndex(body, "\n"); i > 0 {
			body = body[:i]
		}
	}
	// Same cleaning as the Markdown render: markers, the "# bond"
	// heading, and claim citations never reach the model, whichever
	// engine wrote the bond text.
	body = config.CleanBondBodyForRender(body)
	if body == "" {
		return ""
	}
	return head + body + tail
}

// RenderHotDelta wraps engine hot-delta text in the <hot-delta>
// envelope the old overlay uses, under the same header sentence:
// precedence must not disappear when the engine serves the turn.
// The engine's pre-rendered body is normalised to plain bullets
// here (its "## Recent hard claims" heading and "- [kind]" labels
// are record shape, not background), because the engine body
// itself is not auditable from this repo.
func RenderHotDelta(text string) string {
	body := plainHotDeltaBody(text)
	if body == "" {
		return ""
	}
	return "<hot-delta>\n" + config.HotDeltaHeader + "\n" + body + "\n</hot-delta>"
}

// plainHotDeltaBody strips the engine's heading and kind labels
// from a pre-rendered hot-delta body, leaving plain bullets.
func plainHotDeltaBody(text string) string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed == "## Recent hard claims" {
			continue
		}
		if rest, ok := strings.CutPrefix(trimmed, "- ["); ok {
			if _, after, found := strings.Cut(rest, "] "); found {
				trimmed = "- " + config.PlainSentence(after)
			}
		} else if rest, ok := strings.CutPrefix(trimmed, "- "); ok {
			trimmed = "- " + config.PlainSentence(rest)
		}
		lines = append(lines, trimmed)
	}
	return strings.Join(lines, "\n")
}

// ConsultInput is one related-memory dual-run. Old carries the
// metadata of the hits the old block injected (kind and status
// at least) so the shadow verdict can tell a dropped constraint
// from a weak lexical drop; ItemCap is the tier item ceiling
// the new block must fit, zero when unknown.
type ConsultInput struct {
	Bin         string
	Query       string
	Scope       string
	Tier        string
	Session     string
	OldBlock    string
	Old         []HitMeta
	BudgetChars int
	ItemCap     int
	BondAge     time.Duration
	// Hint is the session entity hint for this turn, from
	// AdvanceEntityTurn. The top kept hit's entity is recorded
	// back into the carry on success.
	Hint EntityHint
}

// Consult is the per-turn dual-run: match on the engine, diff
// against the old block, record instrumentation, and return the
// block to inject (old in shadow, engine in cutover, old on any
// degradation). oldIDs are the claim ids the old block carries;
// callers that know the old hits' kinds use ConsultTurn so the
// classification can see dropped constraints.
func Consult(ctx context.Context, bin, query, scope, tier, session, oldBlock string, oldIDs []string, budgetChars int, bondAge time.Duration) string {
	old := make([]HitMeta, 0, len(oldIDs))
	for _, id := range oldIDs {
		old = append(old, HitMeta{ID: id})
	}
	return ConsultTurn(ctx, ConsultInput{
		Bin: bin, Query: query, Scope: scope, Tier: tier, Session: session,
		OldBlock: oldBlock, Old: old, BudgetChars: budgetChars, BondAge: bondAge,
	})
}

// ConsultTurn is Consult with old-hit metadata and the item cap.
func ConsultTurn(ctx context.Context, in ConsultInput) string {
	mode := ModeFromEnv()
	if mode == ModeOff {
		return in.OldBlock
	}
	client := Shared(in.Bin)
	start := time.Now()
	res, err := client.MatchHint(ctx, in.Query, in.Scope, in.Tier, in.Session, nil, in.Hint)
	rec := TurnRecord{
		Mode: mode, Channel: "related", Scope: in.Scope, Session: in.Session,
		OldChars: len(in.OldBlock), OldHits: len(in.Old),
		BondAgeSec:  int64(in.BondAge.Seconds()),
		BudgetChars: in.BudgetChars, ItemCap: in.ItemCap,
		LatencyMs: time.Since(start).Milliseconds(),
	}
	if err != nil {
		rec.Degraded = err.Error()
		v := ClassifyDiff(ClassifyInput{RunScope: in.Scope, Old: in.Old, Degraded: rec.Degraded})
		rec.Classification, rec.Blockers, rec.Expected, rec.DegradeKind = v.Classification, v.Blockers, v.Expected, v.DegradeKind
		RecordTurn(rec)
		return in.OldBlock
	}
	// Boundary filter before injection: scope and status re-checked
	// on this side, whatever the engine returned.
	keptHits, _ := FilterInjectable(res.Hits, in.Scope)
	RecordTopEntity(in.Session, in.Scope, TopEntity(keptHits))
	newBlock := RenderRelated(StripMediaForScope(keptHits, in.Scope), in.BudgetChars)
	newMeta := make([]HitMeta, 0, len(res.Hits))
	for _, h := range res.Hits {
		newMeta = append(newMeta, HitMeta{ID: h.ID, Kind: h.Kind, Status: h.Status, Scope: h.Scope, ScopeKnown: true})
	}
	rec.NewChars, rec.NewHits = len(newBlock), len(res.Hits)
	rec.OnlyOld, rec.OnlyNew = DiffIDs(metaIDs(in.Old), metaIDs(newMeta))
	v := ClassifyDiff(ClassifyInput{
		RunScope: in.Scope, Old: in.Old, New: newMeta,
		OldChars: rec.OldChars, NewChars: rec.NewChars,
		BudgetChars: in.BudgetChars, ItemCap: in.ItemCap,
	})
	rec.Classification, rec.Blockers, rec.Expected = v.Classification, v.Blockers, v.Expected
	RecordTurn(rec)
	// A blocker verdict gates, not just logs: the old block serves.
	if mode == ModeEngine && !gated(v) {
		return newBlock
	}
	return in.OldBlock
}

func metaIDs(hits []HitMeta) []string {
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	return ids
}

// BondBlock is the bond dual-run: engine bond in cutover, old
// render in shadow or on degradation. The cached snapshot the
// caller holds is the fallback, so a dead engine never empties
// the standing core. Each refresh records a bond-channel turn
// record (budget, degrade, hash). Mid-epoch instability is not
// observable here: the caller pins the snapshot per session
// epoch and only calls on refresh, so a hash change between
// calls is a legitimate consolidation until proven otherwise;
// ClassifyDiff still verdicts it when a caller passes the
// previous hash and epoch state.
func BondBlock(ctx context.Context, bin, scope, tier, oldBlock string, budgetChars int) string {
	mode := ModeFromEnv()
	if mode == ModeOff || scope != "owner" {
		return oldBlock
	}
	start := time.Now()
	res, err := Shared(bin).Bond(ctx, scope, tier)
	rec := TurnRecord{
		Mode: mode, Channel: "bond", Scope: scope,
		OldChars: len(oldBlock), BudgetChars: budgetChars,
		LatencyMs: time.Since(start).Milliseconds(),
	}
	if err != nil {
		rec.Degraded = err.Error()
		v := ClassifyDiff(ClassifyInput{RunScope: scope, Degraded: rec.Degraded})
		rec.Classification, rec.Blockers, rec.DegradeKind = v.Classification, v.Blockers, v.DegradeKind
		RecordTurn(rec)
		logger.Get().Info(fmt.Sprintf("memrie bond degraded, cached bond serves: %v", err))
		return oldBlock
	}
	newBlock := RenderBond(res.Text, budgetChars)
	rec.NewChars, rec.BondHash = len(newBlock), res.Hash
	v := ClassifyDiff(ClassifyInput{
		RunScope: scope, OldChars: rec.OldChars, NewChars: rec.NewChars,
		BudgetChars: budgetChars, BondHash: res.Hash,
	})
	rec.Classification, rec.Blockers, rec.Expected = v.Classification, v.Blockers, v.Expected
	RecordTurn(rec)
	if mode == ModeShadow {
		logger.Get().Info(fmt.Sprintf("memrie bond shadow old=%dch new=%dch hash=%s", len(oldBlock), len(newBlock), res.Hash))
		return oldBlock
	}
	if newBlock == "" || gated(v) {
		return oldBlock
	}
	return newBlock
}

// HotDeltaInput is one hot-delta dual-run. Old carries the
// overlay items the old block injected, marked Hot, so a rule
// the engine drops verdicts as a blocker instead of a lexical
// drop. BudgetChars and ItemCap are the tier overlay caps.
type HotDeltaInput struct {
	Bin         string
	Scope       string
	Tier        string
	Session     string
	Since       time.Time
	Shown       []string
	OldBlock    string
	Old         []HitMeta
	BudgetChars int
	ItemCap     int
}

// HotDeltaBlock is the hot-delta dual-run, same contract.
// Reconciliation ownership: the delta is keyed to the pinned
// bond snapshot watermark, whichever engine rendered that
// snapshot. Shadow and degradation return the old block with nil
// ids, so the caller records the old ids as shown; cutover
// returns the engine block with its ids (empty but non-nil when
// the engine has nothing new, which still replaces the old
// block: the engine is authoritative, not merely additive).
// Consolidation never moves the watermark in either mode, so a
// delta claim is absorbed exactly once, at the next snapshot
// epoch, by the same side that owns the bond then.
func HotDeltaBlock(ctx context.Context, bin, scope, tier string, since time.Time, shown []string, oldBlock string) (string, []string) {
	return HotDeltaTurn(ctx, HotDeltaInput{
		Bin: bin, Scope: scope, Tier: tier, Since: since, Shown: shown, OldBlock: oldBlock,
	})
}

// HotDeltaTurn is HotDeltaBlock with old-overlay metadata and
// caps, and records a hot_delta-channel turn record per call:
// the overlay is where a dropped rule hurts most, so its diff
// belongs in the same gate as the related block.
func HotDeltaTurn(ctx context.Context, in HotDeltaInput) (string, []string) {
	mode := ModeFromEnv()
	if mode == ModeOff {
		return in.OldBlock, nil
	}
	start := time.Now()
	res, err := Shared(in.Bin).HotDelta(ctx, in.Scope, in.Tier, in.Since.UnixMilli(), in.Shown)
	rec := TurnRecord{
		Mode: mode, Channel: "hot_delta", Scope: in.Scope, Session: in.Session,
		OldChars: len(in.OldBlock), OldHits: len(in.Old),
		BudgetChars: in.BudgetChars, ItemCap: in.ItemCap,
		LatencyMs: time.Since(start).Milliseconds(),
	}
	if err != nil {
		rec.Degraded = err.Error()
		v := ClassifyDiff(ClassifyInput{RunScope: in.Scope, Old: in.Old, Degraded: rec.Degraded})
		rec.Classification, rec.Blockers, rec.Expected, rec.DegradeKind = v.Classification, v.Blockers, v.Expected, v.DegradeKind
		RecordTurn(rec)
		return in.OldBlock, nil
	}
	// Boundary filter before injection. The engine text is
	// pre-rendered, so a dropped claim means re-rendering from the
	// kept claims; a claim with no text to re-render from gates the
	// whole overlay to the old block rather than leaking through
	// the pre-rendered text.
	keptClaims := make([]struct {
		ID, Kind, Text, Status, Scope string
	}, 0, len(res.Claims))
	droppedClaims := 0
	unrenderable := false
	for _, cl := range res.Claims {
		h := Hit{ID: cl.ID, Kind: cl.Kind, Text: cl.Text, Status: cl.Status, Scope: cl.Scope}
		if _, dropped := FilterInjectable([]Hit{h}, in.Scope); dropped > 0 {
			droppedClaims++
			continue
		}
		if cl.Text == "" {
			unrenderable = true
		}
		keptClaims = append(keptClaims, struct {
			ID, Kind, Text, Status, Scope string
		}{cl.ID, cl.Kind, cl.Text, cl.Status, cl.Scope})
	}
	newText := res.Text
	if droppedClaims > 0 || unrenderable {
		lines := make([]string, 0, len(keptClaims))
		for _, cl := range keptClaims {
			if cl.Text == "" {
				continue
			}
			if cl.Status == "undetermined" {
				lines = append(lines, "- This is not settled yet, so do not treat it as settled: "+config.PlainSentence(cl.Text))
			} else {
				lines = append(lines, "- "+config.PlainSentence(cl.Text))
			}
		}
		newText = strings.Join(lines, "\n")
	}
	newBlock := RenderHotDelta(newText)
	newMeta := make([]HitMeta, 0, len(res.Claims))
	for _, cl := range res.Claims {
		newMeta = append(newMeta, HitMeta{ID: cl.ID, Kind: cl.Kind, Status: cl.Status, Scope: cl.Scope, ScopeKnown: cl.Scope != "", Hot: true})
	}
	keptIDs := make([]string, 0, len(keptClaims))
	for _, cl := range keptClaims {
		keptIDs = append(keptIDs, cl.ID)
	}
	rec.NewChars, rec.NewHits = len(newBlock), len(res.Claims)
	rec.OnlyOld, rec.OnlyNew = DiffIDs(metaIDs(in.Old), metaIDs(newMeta))
	v := ClassifyDiff(ClassifyInput{
		RunScope: in.Scope, Old: in.Old, New: newMeta,
		OldChars: rec.OldChars, NewChars: rec.NewChars,
		BudgetChars: in.BudgetChars, ItemCap: in.ItemCap,
	})
	rec.Classification, rec.Blockers, rec.Expected = v.Classification, v.Blockers, v.Expected
	// An empty overlay on both sides carries no signal and
	// would double the log volume; degraded and non-empty
	// diffs always record.
	if rec.Classification != ClassClean || rec.OldHits > 0 || rec.NewHits > 0 {
		RecordTurn(rec)
	}
	if mode == ModeShadow {
		logger.Get().Info(fmt.Sprintf("memrie hot-delta shadow old=%dch new=%dch class=%s blockers=%d", len(in.OldBlock), len(newBlock), rec.Classification, len(rec.Blockers)))
		return in.OldBlock, nil
	}
	if gated(v) {
		return in.OldBlock, nil
	}
	return newBlock, keptIDs
}

// DualHarvest mirrors a compaction harvest into the engine through
// the durable outbox (dualwrite.go) and counts the claim writes for
// instrumentation. Shadow and cutover both dual-write, so the engine
// never falls behind the old store while it is being measured. The
// op queues even before a client connects and flushes on connect.
func DualHarvest(session, scope, summary string, written int, authorID string) {
	NoteClaimWrites(written)
	queueDual(dualOp{Kind: "harvest", Session: session, Scope: scope, Summary: summary, AuthorID: authorID})
}

// DualForget mirrors a forget into the engine, same contract. The
// queued op is what stops a dropped mirror resurrecting the claim.
func DualForget(scope, idOrText string) {
	queueDual(dualOp{Kind: "forget", Scope: scope, IDOrText: idOrText})
}
