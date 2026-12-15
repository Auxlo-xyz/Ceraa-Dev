package compaction

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

func extractTestSettings(dir string) ExtractSettings {
	return ExtractSettings{
		Enabled:         true,
		DailyTokens:     100000,
		SessionTokens:   20000,
		MaxClaimsPerRun: 4,
		ClaimsFile:      filepath.Join(dir, "claims.jsonl"),
	}
}

func TestExtractWatermarkAdvancesAndNeverRereads(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "ses-extract", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "I prefer dark themes, always"},
		{Role: llm.RoleAssistant, Content: "Noted."},
	}}
	calls := 0
	extract := func(_ context.Context, _, delta string) ([]ExtractedClaim, int, error) {
		calls++
		return []ExtractedClaim{{Type: "preference", Text: "Prefers dark themes.", Confidence: "high", Triggers: []string{"dark", "theme"}}}, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, extractTestSettings(dir))
	if err != nil || res.ClaimsWritten != 1 || res.Watermark != 2 {
		t.Fatalf("first pass = %+v, %v", res, err)
	}
	claims, err := config.ActiveClaims(filepath.Join(dir, "claims.jsonl"), "")
	if err != nil || len(claims) != 1 || claims[0].Source != "extractor" || claims[0].SessionID != "ses-extract" {
		t.Fatalf("claims = %+v, %v", claims, err)
	}
	// Same session again: watermark covers it, zero model calls.
	res, err = ExtractSessionDelta(context.Background(), dir, sess, extract, extractTestSettings(dir))
	if err != nil || res.Skipped != "no-delta" || calls != 1 {
		t.Fatalf("second pass = %+v calls=%d, %v", res, calls, err)
	}
	// New signal delta extracts only the new range.
	sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "We decided to use blue accents instead"})
	res, err = ExtractSessionDelta(context.Background(), dir, sess, extract, extractTestSettings(dir))
	if err != nil || calls != 2 || res.Watermark != 3 {
		t.Fatalf("third pass = %+v calls=%d, %v", res, calls, err)
	}
}

func TestExtractPrefilterSkipsModelAtZeroCost(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "ses-quiet", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "hello there"},
		{Role: llm.RoleAssistant, Content: "Hi."},
	}}
	calls := 0
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		calls++
		return nil, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, extractTestSettings(dir))
	if err != nil || res.Skipped != "prefilter" || calls != 0 || res.Watermark != 2 {
		t.Fatalf("prefilter pass = %+v calls=%d, %v", res, calls, err)
	}
}

func TestExtractBudgetExhaustionPausesWithoutAdvancing(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "ses-budget", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "I prefer compact replies, always"},
	}}
	settings := extractTestSettings(dir)
	settings.DailyTokens = 10
	calls := 0
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		calls++
		return nil, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, settings)
	if err != nil || res.Skipped != "budget" || calls != 0 || res.Watermark != 0 {
		t.Fatalf("budget pass = %+v calls=%d, %v", res, calls, err)
	}
	if wm := loadExtractWatermark(dir, sess.ID); wm.Messages != 0 {
		t.Fatalf("watermark advanced under budget pause: %+v", wm)
	}
}

func TestExtractKillSwitchAndFailureKeepWatermark(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "ses-kill", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "Remember I prefer blue"},
	}}
	settings := extractTestSettings(dir)
	settings.Enabled = false
	res, err := ExtractSessionDelta(context.Background(), dir, sess, nil, settings)
	if err != nil || res.Skipped != "disabled" || res.Watermark != 0 {
		t.Fatalf("disabled pass = %+v, %v", res, err)
	}
	settings.Enabled = true
	failing := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		return nil, 0, errors.New("provider down")
	}
	if _, err := ExtractSessionDelta(context.Background(), dir, sess, failing, settings); err == nil {
		t.Fatal("extractor failure must surface")
	}
	if wm := loadExtractWatermark(dir, sess.ID); wm.Messages != 0 {
		t.Fatalf("watermark advanced on failure: %+v", wm)
	}
}

func TestExtractGatesDropInventedAndLowConfidence(t *testing.T) {
	dir := t.TempDir()
	sess := &sessionstore.Session{ID: "ses-gates", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "We decided the deadline is Friday"},
	}}
	extract := func(_ context.Context, _, _ string) ([]ExtractedClaim, int, error) {
		return []ExtractedClaim{
			{Type: "vibe", Text: "Invented type.", Confidence: "high"},
			{Type: "goal", Text: "Low confidence guess.", Confidence: "low"},
			{Type: "goal", Text: "Deadline is Friday.", Confidence: "medium"},
		}, 0, nil
	}
	res, err := ExtractSessionDelta(context.Background(), dir, sess, extract, extractTestSettings(dir))
	if err != nil || res.ClaimsWritten != 1 {
		t.Fatalf("gated pass = %+v, %v", res, err)
	}
}
