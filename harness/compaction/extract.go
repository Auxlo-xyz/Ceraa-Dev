package compaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/envs"
)

// Cross-day extraction: learning must not wait for compaction. A session
// that goes idle or ends extracts typed claims from the delta since its
// watermark, through the same type, confidence, dedup, and cap gates the
// compaction extractor uses. The input is a condensed delta, never the raw
// transcript, so a 256k session costs what its new facts cost, not what
// its window costs. A deterministic prefilter keeps throwaway deltas at
// zero model calls, and token budgets pause learning without ever
// blocking work.

const (
	// Daily cap is a hard envelope, not a target: 60k estimated
	// tokens of background learning per day, with the last fifth
	// reserved for correction batches (see budget gate below).
	defaultExtractDailyTokens   = 60000
	defaultExtractSessionTokens = 15000
	defaultExtractMaxClaims     = 4
	extractDeltaMaxChars        = 12000
	// Volume gates, in condensed-delta tokens. Every extraction call
	// carries fixed prompt overhead, so extracting tiny deltas burns
	// multiples of the transcript in overhead. A normal batch waits
	// for significance at volume; an idle flush may run smaller
	// because the session has settled; a correction fast-batch runs
	// at half volume because freshness beats amortization there.
	defaultExtractMinDeltaTokens   = 2000
	defaultExtractFlushMinTokens   = 600
	defaultExtractTargetTokens     = 4000
	defaultExtractCooldownSeconds  = 90
	extractBudgetReserveFraction   = 0.2
	extractDegradeRaiseFraction    = 0.7
	extractCorrectionsOnlyFraction = 0.9
)

// ExtractSettings is the phase 3 extraction policy. Budgets are estimated
// tokens per day; zero or negative means the default. Enabled false is
// the kill switch: no extraction, no watermark movement, work continues.
type ExtractSettings struct {
	Enabled         bool
	DailyTokens     int
	SessionTokens   int
	MaxClaimsPerRun int
	ClaimsFile      string
	Now             func() time.Time
	// MinDeltaTokens gates normal batches by condensed volume and
	// significance. Zero disables volume gating (direct callers and
	// tests); ExtractSettingsFromEnv sets the production defaults.
	MinDeltaTokens int
	// FlushMinTokens is the smaller floor for idle or close flushes.
	FlushMinTokens int
	// Cooldown is the minimum spacing between extraction calls for
	// one session, waived for urgent correction batches.
	Cooldown time.Duration
	// Trigger names why extraction is being offered: "idle" and
	// "close" are flushes, anything else is a normal batch.
	Trigger string
}

// ExtractSettingsFromEnv reads the operator controls:
// CERAA_MEMORY_EXTRACT=off disables extraction entirely,
// CERAA_MEMORY_EXTRACT_DAILY_TOKENS and
// CERAA_MEMORY_EXTRACT_SESSION_TOKENS override the daily budgets.
func ExtractSettingsFromEnv() ExtractSettings {
	s := ExtractSettings{
		Enabled:         true,
		DailyTokens:     defaultExtractDailyTokens,
		SessionTokens:   defaultExtractSessionTokens,
		MaxClaimsPerRun: defaultExtractMaxClaims,
		ClaimsFile:      config.ClaimsFile(),
		MinDeltaTokens:  defaultExtractMinDeltaTokens,
		FlushMinTokens:  defaultExtractFlushMinTokens,
		Cooldown:        defaultExtractCooldownSeconds * time.Second,
		Trigger:         "idle",
	}
	if n, err := strconv.Atoi(strings.TrimSpace(envs.Get("MEMORY_EXTRACT_MIN_DELTA_TOKENS"))); err == nil && n >= 0 {
		s.MinDeltaTokens = n
	}
	switch strings.ToLower(strings.TrimSpace(envs.Get("MEMORY_EXTRACT"))) {
	case "off", "0", "false", "no":
		s.Enabled = false
	}
	if n, err := strconv.Atoi(strings.TrimSpace(envs.Get("MEMORY_EXTRACT_DAILY_TOKENS"))); err == nil && n > 0 {
		s.DailyTokens = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(envs.Get("MEMORY_EXTRACT_SESSION_TOKENS"))); err == nil && n > 0 {
		s.SessionTokens = n
	}
	return s
}

func (s ExtractSettings) withDefaults() ExtractSettings {
	if s.DailyTokens <= 0 {
		s.DailyTokens = defaultExtractDailyTokens
	}
	if s.SessionTokens <= 0 {
		s.SessionTokens = defaultExtractSessionTokens
	}
	if s.MaxClaimsPerRun <= 0 {
		s.MaxClaimsPerRun = defaultExtractMaxClaims
	}
	if s.ClaimsFile == "" {
		s.ClaimsFile = config.ClaimsFile()
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	return s
}

// ExtractedClaim is one extractor proposal before the gates. The gates
// decide what reaches the store; the extractor only proposes.
type ExtractedClaim struct {
	Type       string
	Text       string
	Confidence string
	Scope      string
	Triggers   []string
	Key        string
	Entities   []string
}

// ClaimExtractor turns a condensed delta into claim proposals. It returns
// the tokens the call used when the provider reported them, else zero and
// the estimate is charged. Implementations must use the cheapest
// configured model: extraction is background learning, not the main run.
type ClaimExtractor func(ctx context.Context, sessionID, delta string) ([]ExtractedClaim, int, error)

// ExtractResult reports one extraction pass. Skipped names why no model
// call happened: "disabled", "no-delta", "prefilter", or "budget".
type ExtractResult struct {
	Skipped         string
	ClaimsWritten   int
	TokensEstimated int
	TokensCharged   int
	Watermark       int
}

// extractWatermark is the durable per-session cursor: how many messages
// were processed and the fingerprint of the last one. The fingerprint is
// what survives compaction rewriting the transcript under the cursor.
type extractWatermark struct {
	Messages    int       `json:"messages"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func extractWatermarkPath(dir, sessionID string) string {
	hash := sha256.Sum256([]byte(sessionID))
	return filepath.Join(usageStateDir(dir), ".extract-watermark-"+hex.EncodeToString(hash[:8])+".json")
}

func loadExtractWatermark(dir, sessionID string) extractWatermark {
	var wm extractWatermark
	data, err := os.ReadFile(extractWatermarkPath(dir, sessionID))
	if err != nil {
		return wm
	}
	_ = json.Unmarshal(data, &wm)
	return wm
}

func saveExtractWatermark(dir, sessionID string, wm extractWatermark) error {
	data, err := json.Marshal(wm)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(usageStateDir(dir), 0o700); err != nil {
		return err
	}
	tmp := extractWatermarkPath(dir, sessionID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, extractWatermarkPath(dir, sessionID))
}

func messageFingerprint(m sessionstore.Message) string {
	h := sha256.New()
	h.Write([]byte(m.Role))
	h.Write([]byte{0})
	h.Write([]byte(m.Content))
	h.Write([]byte{0})
	h.Write([]byte(m.ToolName))
	for _, call := range m.AllToolCalls() {
		h.Write([]byte{0})
		h.Write([]byte(call.Name))
		h.Write([]byte(call.Args))
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// deltaMessages returns the messages after the watermark. When compaction
// rewrote the transcript and the cursor no longer lines up, the last
// message carrying the watermark fingerprint anchors the delta; when even
// that is gone the whole current transcript is the delta and claim dedup
// absorbs the overlap. Extracted ranges are never re-read in the normal
// append-only case.
func deltaMessages(sess *sessionstore.Session, wm extractWatermark) []sessionstore.Message {
	if sess == nil || len(sess.Messages) == 0 {
		return nil
	}
	if wm.Messages <= 0 {
		return sess.Messages
	}
	if wm.Messages <= len(sess.Messages) &&
		(wm.Fingerprint == "" || messageFingerprint(sess.Messages[wm.Messages-1]) == wm.Fingerprint) {
		return sess.Messages[wm.Messages:]
	}
	for i := len(sess.Messages) - 1; i >= 0; i-- {
		if messageFingerprint(sess.Messages[i]) == wm.Fingerprint {
			return sess.Messages[i+1:]
		}
	}
	return sess.Messages
}

// extractSignalWords are the deterministic prefilter: a delta with no
// decision, preference, correction, or completed-work signal never
// reaches a model. Precision here is what makes idle extraction cheap
// enough to run on every session.
var extractSignalWords = []string{
	"prefer", "preference", "always", "never", "remember", "decided",
	"decision", "instead", "actually", "correction", "don't", "do not",
	"goal", "deadline", "timezone", "my name", "i am", "i'm", "use ",
	"completed", "finished", "shipped", "fixed", "merged", "deployed",
	"constraint", "must", "avoid", "from now on",
}

var extractSignalTools = map[string]bool{
	"edit": true, "write": true, "create_file": true, "delete_file": true,
}

func deltaHasSignal(delta []sessionstore.Message) bool {
	for _, m := range delta {
		if m.Role == llm.RoleUser {
			text := strings.ToLower(StripRelatedMemory(m.Content))
			if strings.HasPrefix(strings.TrimSpace(text), "[system note]") {
				continue
			}
			for _, w := range extractSignalWords {
				if strings.Contains(text, w) {
					return true
				}
			}
		}
		for _, call := range m.AllToolCalls() {
			if extractSignalTools[call.Name] {
				return true
			}
		}
	}
	return false
}

// condenseDelta renders the extraction input: user turns in full-ish,
// assistant prose clipped, tool nouns only. Hard capped, so extraction
// input size is a constant, not a function of session length.
func condenseDelta(delta []sessionstore.Message) string {
	var b strings.Builder
	add := func(line string) {
		if b.Len() >= extractDeltaMaxChars {
			return
		}
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			return
		}
		if room := extractDeltaMaxChars - b.Len(); len(line) > room {
			line = strings.TrimSpace(line[:room])
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	for _, m := range delta {
		switch m.Role {
		case llm.RoleTool:
			// Tool output is the bulkiest, least durable part of a
			// delta. A stub keeps the noun, outcome, and size, and
			// drops the payload: file dumps and stack traces never
			// reach the extractor, only error signatures do.
			name := m.ToolName
			if name == "" {
				name = "tool"
			}
			body := m.ToolResult
			if body == "" {
				body = m.Content
			}
			status := "ok"
			lower := strings.ToLower(body)
			if strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "panic") {
				status = "error"
			}
			lines := strings.Count(body, "\n") + 1
			if body == "" {
				lines = 0
			}
			add("[tool:" + name + " " + status + " lines=" + strconv.Itoa(lines) + "]")
			if status == "error" {
				sig := strings.TrimSpace(strings.SplitN(body, "\n", 2)[0])
				if len(sig) > 160 {
					sig = sig[:160]
				}
				if sig != "" {
					add("tool-error: " + sig)
				}
			}
		case llm.RoleUser:
			text := strings.TrimSpace(StripRelatedMemory(m.Content))
			if text == "" || strings.HasPrefix(text, "[system note]") {
				continue
			}
			if len(text) > 480 {
				text = text[:480]
			}
			add("user: " + text)
		case llm.RoleAssistant:
			text := strings.TrimSpace(m.Content)
			if len(text) > 240 {
				text = text[:240]
			}
			if text != "" {
				add("assistant: " + text)
			}
			for _, call := range m.AllToolCalls() {
				add("tool: " + call.Name)
			}
		}
	}
	return b.String()
}

// EstimateExtractTokens is the pre-call cost estimate charged against
// budgets when the provider reports no usage: condensed input at four
// chars per token plus a fixed output reserve.
func EstimateExtractTokens(delta string) int {
	return len(delta)/4 + 600
}

// extractBudget is the daily extraction ledger, one file beside the usage
// ledger. It is the cost record for background learning: total and
// per-session estimated tokens for the current day.
type extractBudget struct {
	Date     string         `json:"date"`
	Total    int            `json:"total"`
	Sessions map[string]int `json:"sessions,omitempty"`
}

var extractBudgetMu sync.Mutex

func extractBudgetPath(dir string) string {
	return filepath.Join(usageStateDir(dir), ".extract-budget.json")
}

func loadExtractBudget(dir string, now time.Time) extractBudget {
	b := extractBudget{Date: now.Format(time.DateOnly), Sessions: map[string]int{}}
	data, err := os.ReadFile(extractBudgetPath(dir))
	if err != nil {
		return b
	}
	var stored extractBudget
	if json.Unmarshal(data, &stored) != nil || stored.Date != b.Date {
		return b
	}
	if stored.Sessions == nil {
		stored.Sessions = map[string]int{}
	}
	return stored
}

func saveExtractBudget(dir string, b extractBudget) {
	data, err := json.Marshal(b)
	if err != nil {
		return
	}
	if os.MkdirAll(usageStateDir(dir), 0o700) != nil {
		return
	}
	tmp := extractBudgetPath(dir) + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, extractBudgetPath(dir))
	}
}

var extractCorrectionWords = []string{
	"actually", "correction", "instead", "never", "always", "stop",
	"don't", "do not", "from now on", "remember", "wrong",
}

// deltaSignificance scores a delta for the volume gate: volume toward
// the target batch, plus correction cues, error-then-fix turns, and
// topic breadth. Corrections also return separately because they get
// the fast batch and the budget reserve.
func deltaSignificance(delta []sessionstore.Message, deltaTokens int) (corrections int, score float64) {
	score = float64(deltaTokens) / float64(defaultExtractTargetTokens)
	userTurns := 0
	sawToolError := false
	errFix := 0
	for _, m := range delta {
		if m.Role == llm.RoleUser {
			userTurns++
			text := strings.ToLower(StripRelatedMemory(m.Content))
			for _, w := range extractCorrectionWords {
				if strings.Contains(text, w) {
					corrections++
					break
				}
			}
		}
		body := strings.ToLower(m.ToolResult + m.Content)
		if m.Role == llm.RoleTool && (strings.Contains(body, "error") || strings.Contains(body, "failed")) {
			sawToolError = true
		}
		if sawToolError && m.Role == llm.RoleAssistant && strings.TrimSpace(m.Content) != "" {
			errFix++
			sawToolError = false
		}
	}
	score += 0.6 * float64(corrections)
	score += 0.25 * float64(errFix)
	if userTurns >= 6 {
		score += 0.2
	}
	return corrections, score
}

// ExtractSessionDelta runs one idle or session-end extraction pass over
// the delta since the session watermark. The watermark advances only on
// success or a prefilter skip; a budget pause or extractor failure leaves
// it untouched so the delta is retried, not lost. Claims pass the same
// gates as compaction claims and carry source "extractor" provenance.
func ExtractSessionDelta(ctx context.Context, dir string, sess *sessionstore.Session, extract ClaimExtractor, settings ExtractSettings) (ExtractResult, error) {
	settings = settings.withDefaults()
	if sess == nil || dir == "" {
		return ExtractResult{Skipped: "no-delta"}, nil
	}
	wm := loadExtractWatermark(dir, sess.ID)
	result := ExtractResult{Watermark: wm.Messages}
	if !settings.Enabled {
		result.Skipped = "disabled"
		return result, nil
	}
	delta := deltaMessages(sess, wm)
	if len(delta) == 0 {
		result.Skipped = "no-delta"
		return result, nil
	}
	advance := func() error {
		next := extractWatermark{
			Messages:    len(sess.Messages),
			Fingerprint: messageFingerprint(sess.Messages[len(sess.Messages)-1]),
			UpdatedAt:   settings.Now().UTC(),
		}
		if err := saveExtractWatermark(dir, sess.ID, next); err != nil {
			return err
		}
		result.Watermark = next.Messages
		return nil
	}
	if !deltaHasSignal(delta) {
		result.Skipped = "prefilter"
		return result, advance()
	}
	condensed := condenseDelta(delta)
	estimate := EstimateExtractTokens(condensed)
	result.TokensEstimated = estimate

	// Significance and volume gate. Heuristics accelerate extraction,
	// never drop it: a gated delta keeps its watermark and sweeps up
	// with the next batch, idle flush, or close.
	corrections, score := deltaSignificance(delta, len(condensed)/4)
	urgent := corrections >= 1
	extractBudgetMu.Lock()
	budget := loadExtractBudget(dir, settings.Now())
	extractBudgetMu.Unlock()
	usedFraction := 0.0
	if settings.DailyTokens > 0 {
		usedFraction = float64(budget.Total) / float64(settings.DailyTokens)
	}
	if settings.MinDeltaTokens > 0 {
		minTokens := settings.MinDeltaTokens
		if usedFraction >= extractDegradeRaiseFraction && !urgent {
			// Degradation tier 1: near the cap, batches get bigger
			// and rarer instead of stopping outright.
			minTokens = minTokens * 3 / 2
		}
		deltaTokens := len(condensed) / 4
		flush := settings.Trigger == "idle" || settings.Trigger == "close"
		fire := score >= 1.0 && deltaTokens >= minTokens
		if urgent && deltaTokens >= minTokens/2 {
			fire = true
		}
		if flush && settings.FlushMinTokens > 0 && deltaTokens >= settings.FlushMinTokens {
			fire = true
		}
		if deltaTokens >= extractDeltaMaxChars/4 {
			fire = true // chunk ceiling: never let the backlog grow unbounded
		}
		if !fire {
			result.Skipped = "gate"
			return result, nil
		}
		if settings.Cooldown > 0 && !urgent && !wm.UpdatedAt.IsZero() &&
			settings.Now().Sub(wm.UpdatedAt) < settings.Cooldown {
			result.Skipped = "cooldown"
			return result, nil
		}
	}

	// Budget envelope with a correction reserve: ordinary batches may
	// not spend the last fifth of the day, and past ninety percent
	// only correction batches run. A heavy morning cannot starve an
	// afternoon correction.
	dailyCap := settings.DailyTokens
	if !urgent {
		dailyCap = int(float64(settings.DailyTokens) * (1 - extractBudgetReserveFraction))
	}
	if usedFraction >= extractCorrectionsOnlyFraction && !urgent {
		result.Skipped = "budget"
		return result, nil
	}
	if budget.Total+estimate > dailyCap ||
		budget.Sessions[sess.ID]+estimate > settings.SessionTokens {
		result.Skipped = "budget"
		return result, nil
	}

	if extract == nil {
		result.Skipped = "no-extractor"
		return result, nil
	}
	proposals, used, err := extract(ctx, sess.ID, condensed)
	if err != nil {
		return result, err
	}
	charged := used
	if charged <= 0 {
		charged = estimate
	}
	result.TokensCharged = charged

	written := 0
	for _, pc := range proposals {
		if written >= settings.MaxClaimsPerRun {
			break
		}
		typ, ok := config.ClaimTypeFromName(pc.Type)
		if !ok {
			continue
		}
		conf := strings.ToLower(strings.TrimSpace(pc.Confidence))
		if conf != "high" && conf != "medium" {
			continue
		}
		_, isNew, err := config.AddClaim(settings.ClaimsFile, config.Claim{
			Type:       typ,
			Text:       pc.Text,
			Scope:      pc.Scope,
			Privacy:    sess.Scope,
			SessionID:  sess.ID,
			Source:     "extractor",
			Confidence: conf,
			Triggers:   pc.Triggers,
		})
		if err != nil {
			continue
		}
		if isNew {
			written++
		}
	}
	result.ClaimsWritten = written

	extractBudgetMu.Lock()
	budget = loadExtractBudget(dir, settings.Now())
	budget.Total += charged
	budget.Sessions[sess.ID] += charged
	saveExtractBudget(dir, budget)
	extractBudgetMu.Unlock()

	return result, advance()
}

// ExtractQueue serializes background extraction so idle sweeps never run
// model calls in parallel or block main work. Enqueue is non-blocking and
// dedups sessions already pending.
type ExtractQueue struct {
	run     func(sessionID string)
	mu      sync.Mutex
	pending map[string]bool
	ch      chan string
	done    chan struct{}
	once    sync.Once
}

func NewExtractQueue(run func(sessionID string)) *ExtractQueue {
	q := &ExtractQueue{
		run:     run,
		pending: map[string]bool{},
		ch:      make(chan string, 64),
		done:    make(chan struct{}),
	}
	go q.loop()
	return q
}

func (q *ExtractQueue) loop() {
	for {
		select {
		case <-q.done:
			return
		case id := <-q.ch:
			q.mu.Lock()
			delete(q.pending, id)
			q.mu.Unlock()
			if q.run != nil {
				q.run(id)
			}
		}
	}
}

// Enqueue schedules one session for extraction. It reports whether the
// session was accepted; a full or duplicate queue drops the request,
// because the next idle sweep will offer it again.
func (q *ExtractQueue) Enqueue(sessionID string) bool {
	if q == nil || sessionID == "" {
		return false
	}
	q.mu.Lock()
	if q.pending[sessionID] {
		q.mu.Unlock()
		return false
	}
	q.pending[sessionID] = true
	q.mu.Unlock()
	select {
	case q.ch <- sessionID:
		return true
	default:
		q.mu.Lock()
		delete(q.pending, sessionID)
		q.mu.Unlock()
		return false
	}
}

func (q *ExtractQueue) Stop() {
	if q == nil {
		return
	}
	q.once.Do(func() { close(q.done) })
}
