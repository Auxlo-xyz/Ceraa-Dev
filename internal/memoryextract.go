package internal

import (
	"context"
	"strings"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/llm"
)

const memoryExtractPrompt = `You extract durable facts about the person and settled decisions from a condensed conversation delta.
One fact per claim, one sentence, only what the delta supports. Type is one of profile, preference, constraint, goal, decision, person. Confidence is high when the user stated it plainly, medium when strongly implied, low when guessing. Never invent a claim the delta does not support. Ignore transient task status.
Reply ONLY with one JSON object:
{"claims":[{"type":"preference","text":"one durable fact","confidence":"high","triggers":["word"],"key":"stable.fact_key","entities":["Exact Name"]}]}
If nothing durable was stated, return {"claims":[]}.`

// MemoryExtractor returns the idle and backfill claim extractor, riding
// the same lightweight model configuration as the note learner
// (CERAA_NOTE_LEARNER_* or CERAA_PROPOSER_*): extraction is background
// learning and must never spend the main model by default. ok is false
// when no lightweight model is configured, and callers then skip model
// extraction while indexing and watermarks still work.
func MemoryExtractor(main llm.ProviderConfig) (compaction.ClaimExtractor, bool) {
	cfg, ok := noteLearnConfigFromENV(main)
	if !ok {
		return nil, false
	}
	return func(ctx context.Context, sessionID, delta string) ([]compaction.ExtractedClaim, int, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		client := llm.New(cfg)
		var out strings.Builder
		err := client.Stream(ctx, llm.StreamRequest{
			Messages: []llm.Item{
				{Kind: "text", Role: llm.RoleSystem, Text: memoryExtractPrompt},
				{Kind: "text", Role: llm.RoleUser, Text: "DELTA:\n" + delta},
			},
			MaxTokens: 1024,
		}, func(resp llm.ProviderResponse) {
			out.WriteString(resp.Content)
		})
		if err != nil {
			return nil, 0, err
		}
		parsed, ok := parseLearnedNotes(out.String())
		if !ok {
			return nil, 0, nil
		}
		claims := make([]compaction.ExtractedClaim, 0, len(parsed.Claims))
		for _, pc := range parsed.Claims {
			claims = append(claims, compaction.ExtractedClaim{
				Type:       pc.Type,
				Text:       pc.Text,
				Confidence: pc.Confidence,
				Scope:      pc.Scope,
				Triggers:   pc.Triggers,
				Key:        pc.Key,
				Entities:   pc.Entities,
			})
		}
		return claims, 0, nil
	}, true
}
