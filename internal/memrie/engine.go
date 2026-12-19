package memrie

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	At          time.Time `json:"at"`
	Mode        Mode      `json:"mode"`
	Scope       string    `json:"scope"`
	Session     string    `json:"session,omitempty"`
	OldChars    int       `json:"old_chars"`
	NewChars    int       `json:"new_chars"`
	OldHits     int       `json:"old_hits"`
	NewHits     int       `json:"new_hits"`
	OnlyOld     []string  `json:"only_old,omitempty"`
	OnlyNew     []string  `json:"only_new,omitempty"`
	BondAgeSec  int64     `json:"bond_age_sec"`
	ClaimWrites int64     `json:"claim_writes"`
	Degraded    string    `json:"degraded,omitempty"`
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
	rec.ClaimWrites = takeClaimWrites()
	logger.Get().Info(fmt.Sprintf(
		"memrie turn mode=%s scope=%s old=%dch/%d new=%dch/%d only_old=%d only_new=%d bond_age=%ds claim_writes=%d degraded=%q",
		rec.Mode, rec.Scope, rec.OldChars, rec.OldHits, rec.NewChars, rec.NewHits,
		len(rec.OnlyOld), len(rec.OnlyNew), rec.BondAgeSec, rec.ClaimWrites, rec.Degraded))
	path := filepath.Join(filepath.Dir(DBPath()), "memrie-shadow.jsonl")
	if raw, err := json.Marshal(rec); err == nil {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.Write(append(raw, '\n'))
			_ = f.Close()
		}
	}
}

// RenderRelated renders engine hits as the <related-memory>
// block, same shape and aggregate cap as the old matcher so the
// model sees one format whichever engine served the turn.
func RenderRelated(hits []Hit, budgetChars int) string {
	if len(hits) == 0 {
		return ""
	}
	lines := make([]string, 0, len(hits))
	for _, h := range hits {
		line := "- " + h.Kind + " " + h.ID + ": " + h.Text
		if h.Status == "undetermined" {
			line = "- " + h.Kind + " " + h.ID + " UNDETERMINED, conflicting versions, do not treat as settled: " + h.Text
		}
		lines = append(lines, line)
	}
	header := fmt.Sprintf("Relevant memory selected for this message (%d):", len(lines))
	if budgetChars <= 0 {
		budgetChars = 1800
	}
	for len(lines) > 1 && len(header)+len(strings.Join(lines, "\n")) > budgetChars {
		lines = lines[:len(lines)-1]
	}
	return "<related-memory>\n" + header + "\n" + strings.Join(lines, "\n") + "\n</related-memory>"
}

// RenderBond wraps engine bond text in the same <bond> envelope
// the Markdown render uses, capped to the tier budget.
func RenderBond(text string, budgetChars int) string {
	body := strings.TrimSpace(text)
	if body == "" {
		return ""
	}
	body = strings.ReplaceAll(body, "</bond>", "< /bond>")
	const head = "<bond>\nStanding core about the user. Already selected; use it directly.\n"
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
	return head + body + tail
}

// RenderHotDelta wraps engine hot-delta text in the <hot-delta>
// envelope the old overlay uses.
func RenderHotDelta(text string) string {
	body := strings.TrimSpace(text)
	if body == "" {
		return ""
	}
	return "<hot-delta>\n" + body + "\n</hot-delta>"
}

// Consult is the per-turn dual-run: match on the engine, diff
// against the old block, record instrumentation, and return the
// block to inject (old in shadow, engine in cutover, old on any
// degradation). oldIDs are the claim ids the old block carries.
func Consult(ctx context.Context, bin, query, scope, tier, session, oldBlock string, oldIDs []string, budgetChars int, bondAge time.Duration) string {
	mode := ModeFromEnv()
	if mode == ModeOff {
		return oldBlock
	}
	client := Shared(bin)
	res, err := client.Match(ctx, query, scope, tier, session, nil)
	rec := TurnRecord{
		Mode: mode, Scope: scope, Session: session,
		OldChars: len(oldBlock), OldHits: len(oldIDs),
		BondAgeSec: int64(bondAge.Seconds()),
	}
	if err != nil {
		rec.Degraded = err.Error()
		RecordTurn(rec)
		return oldBlock
	}
	newBlock := RenderRelated(res.Hits, budgetChars)
	newIDs := make([]string, 0, len(res.Hits))
	for _, h := range res.Hits {
		newIDs = append(newIDs, h.ID)
	}
	rec.NewChars, rec.NewHits = len(newBlock), len(res.Hits)
	rec.OnlyOld, rec.OnlyNew = DiffIDs(oldIDs, newIDs)
	RecordTurn(rec)
	if mode == ModeEngine {
		return newBlock
	}
	return oldBlock
}

// BondBlock is the bond dual-run: engine bond in cutover, old
// render in shadow or on degradation. The cached snapshot the
// caller holds is the fallback, so a dead engine never empties
// the standing core.
func BondBlock(ctx context.Context, bin, scope, tier, oldBlock string, budgetChars int) string {
	mode := ModeFromEnv()
	if mode == ModeOff || scope != "owner" {
		return oldBlock
	}
	res, err := Shared(bin).Bond(ctx, scope, tier)
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie bond degraded, cached bond serves: %v", err))
		return oldBlock
	}
	newBlock := RenderBond(res.Text, budgetChars)
	if mode == ModeShadow {
		logger.Get().Info(fmt.Sprintf("memrie bond shadow old=%dch new=%dch hash=%s", len(oldBlock), len(newBlock), res.Hash))
		return oldBlock
	}
	if newBlock == "" {
		return oldBlock
	}
	return newBlock
}

// HotDeltaBlock is the hot-delta dual-run, same contract.
func HotDeltaBlock(ctx context.Context, bin, scope, tier string, since time.Time, shown []string, oldBlock string) (string, []string) {
	mode := ModeFromEnv()
	if mode == ModeOff {
		return oldBlock, nil
	}
	res, err := Shared(bin).HotDelta(ctx, scope, tier, since.UnixMilli(), shown)
	if err != nil {
		return oldBlock, nil
	}
	newBlock := RenderHotDelta(res.Text)
	if mode == ModeShadow {
		logger.Get().Info(fmt.Sprintf("memrie hot-delta shadow old=%dch new=%dch", len(oldBlock), len(newBlock)))
		return oldBlock, nil
	}
	ids := make([]string, 0, len(res.Claims))
	for _, cl := range res.Claims {
		ids = append(ids, cl.ID)
	}
	return newBlock, ids
}

// DualHarvest mirrors a compaction harvest into the engine in the
// background and counts the claim writes for instrumentation.
// Shadow and cutover both dual-write, so the engine never falls
// behind the old store while it is being measured. No-op when off
// or when no client has connected yet; migration covers the gap.
func DualHarvest(session, scope, summary string, written int) {
	NoteClaimWrites(written)
	if ModeFromEnv() == ModeOff {
		return
	}
	sharedMu.Lock()
	client := sharedClient
	sharedMu.Unlock()
	if client == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = client.Harvest(ctx, session, scope, summary)
	}()
}

// DualForget mirrors a forget into the engine, same contract.
func DualForget(scope, idOrText string) {
	if ModeFromEnv() == ModeOff {
		return
	}
	sharedMu.Lock()
	client := sharedClient
	sharedMu.Unlock()
	if client == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = client.Forget(ctx, scope, idOrText)
	}()
}
