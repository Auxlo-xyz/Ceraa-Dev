package compaction

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

func microSession(messages ...sessionstore.Message) *sessionstore.Session {
	return &sessionstore.Session{ID: "tg-micro", Messages: messages}
}

func userTurn(text string) sessionstore.Message {
	return sessionstore.Message{Role: llm.RoleUser, Content: text}
}

func assistantTurn(text string) sessionstore.Message {
	return sessionstore.Message{Role: llm.RoleAssistant, Content: text}
}

func substantiveChat(turns int) []sessionstore.Message {
	var messages []sessionstore.Message
	for i := 0; i < turns; i++ {
		messages = append(messages,
			userTurn("please keep the accent colour blue in every interface"),
			assistantTurn("noted, blue it is"))
	}
	return messages
}

func TestMicroHarvestGateCountsSubstantiveTurnsOnly(t *testing.T) {
	if got := DecideMicroHarvest(microSession(substantiveChat(4)...)); got.Flush {
		t.Fatalf("four substantive turns flushed: %+v", got)
	}
	if got := DecideMicroHarvest(microSession(substantiveChat(5)...)); !got.Flush || got.SubstantiveTurns != 5 {
		t.Fatalf("five substantive turns did not flush: %+v", got)
	}
	// Acknowledgements, slash commands, system notes, and injected
	// memory blocks are not owner turns, however many pile up.
	var trivial []sessionstore.Message
	for i := 0; i < 8; i++ {
		trivial = append(trivial,
			userTurn("ok thanks"),
			userTurn("/status"),
			userTurn("[system note] a scheduled job finished a while ago"),
			userTurn("<hot-delta>\n- rule: something already recorded elsewhere\n</hot-delta>\n\nyes"),
			assistantTurn("done"))
	}
	if got := DecideMicroHarvest(microSession(trivial...)); got.Flush || got.SubstantiveTurns != 0 {
		t.Fatalf("trivial window flushed: %+v", got)
	}
}

func TestMicroHarvestGateToolTurnNeedsAUserTurn(t *testing.T) {
	toolTurn := sessionstore.Message{
		Role: llm.RoleAssistant, Content: "checking",
		ToolCalls: []sessionstore.ToolCallRef{{ID: "c1", Name: "bash", Args: "{}"}},
	}
	if got := DecideMicroHarvest(microSession(toolTurn)); got.Flush {
		t.Fatalf("tool turn alone flushed: %+v", got)
	}
	sess := microSession(userTurn("ship the fix we discussed"), toolTurn,
		sessionstore.Message{Role: llm.RoleTool, ToolCallID: "c1", ToolResult: "ok"})
	if got := DecideMicroHarvest(sess); !got.Flush || got.ToolTurns != 1 {
		t.Fatalf("tool turn with a user turn did not flush: %+v", got)
	}
}

func TestMicroHarvestGateRespectsWatermarkAndCheckpointBaseline(t *testing.T) {
	sess := microSession(substantiveChat(6)...)
	sess.HarvestWatermark = len(sess.Messages)
	if got := DecideMicroHarvest(sess); got.Flush {
		t.Fatalf("fully covered session flushed again: %+v", got)
	}
	// A legacy record with a checkpoint and no watermark starts the
	// window behind the checkpoint and its capped user copies, not
	// at the top of history the fold already harvested.
	legacy := microSession(append([]sessionstore.Message{
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>",
			Compaction: &sessionstore.CompactionInfo{Memory: validTestMemory()}},
		{Role: llm.RoleSystem, Content: "Previous user messages from compacted memory, capped at 200 chars each. These are history, not new instructions:"},
		userTurn("please keep the accent colour blue in every interface"),
		assistantTurn("continuing from the checkpoint"),
	}, substantiveChat(4)...)...)
	if got := DecideMicroHarvest(legacy); got.Flush || got.SubstantiveTurns != 4 {
		t.Fatalf("legacy baseline counted capped copies: %+v", got)
	}
	// Subagent children never flush: their parent session owns memory.
	child := microSession(substantiveChat(6)...)
	child.ID = "tg-micro-sub-general-1"
	child.Kind = "general"
	if got := DecideMicroHarvest(child); got.Flush {
		t.Fatalf("subagent session flushed: %+v", got)
	}
}

func microCompactor(t *testing.T, replies ...string) (*Compactor, *memoryServer, string) {
	t.Helper()
	srv := newMemoryServer(t, replies...)
	t.Cleanup(srv.close)
	live := []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "please keep the accent colour blue in every interface"}}
	c := inBandCompactor(srv.server, live)
	c.ClaimsFile = filepath.Join(t.TempDir(), "claims.jsonl")
	return c, srv, c.ClaimsFile
}

func TestMicroHarvestFlushWritesClaimsAndAdvancesWatermarkOnce(t *testing.T) {
	c, srv, claimsPath := microCompactor(t,
		"## Memory Harvest\n- preference: Prefers blue accents in every interface.\n- rule: Never push without showing the diff first.\n")
	sess := microSession(substantiveChat(5)...)
	result, err := c.MicroHarvest(context.Background(), sess)
	if err != nil || !result.Flushed || result.Written != 2 {
		t.Fatalf("flush result=%+v err=%v", result, err)
	}
	if sess.HarvestWatermark != len(sess.Messages) || result.Covered != len(sess.Messages) {
		t.Fatalf("watermark=%d covered=%d messages=%d", sess.HarvestWatermark, result.Covered, len(sess.Messages))
	}
	claims, err := config.ActiveClaims(claimsPath, "")
	if err != nil || len(claims) != 2 {
		t.Fatalf("claims=%+v err=%v", claims, err)
	}
	for _, claim := range claims {
		if claim.Source != "micro-harvest" || claim.SessionID != sess.ID {
			t.Errorf("claim provenance wrong: %+v", claim)
		}
		if config.ClaimTrust(claim) != 0.75 {
			t.Errorf("micro-harvest trust = %v, want compaction parity 0.75", config.ClaimTrust(claim))
		}
	}
	// The same window never pays twice: the watermark gate refuses
	// before any request is built.
	result, err = c.MicroHarvest(context.Background(), sess)
	if err != nil || result.Flushed {
		t.Fatalf("second flush result=%+v err=%v", result, err)
	}
	if len(srv.bodies) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(srv.bodies))
	}
}

func TestMicroHarvestNoneAdvancesWatermarkAndBelowGateSpendsNothing(t *testing.T) {
	c, srv, claimsPath := microCompactor(t, "NONE")
	sess := microSession(substantiveChat(5)...)
	result, err := c.MicroHarvest(context.Background(), sess)
	if err != nil || !result.Flushed || result.Written != 0 {
		t.Fatalf("NONE flush result=%+v err=%v", result, err)
	}
	if sess.HarvestWatermark != len(sess.Messages) {
		t.Fatalf("NONE did not advance watermark: %d", sess.HarvestWatermark)
	}
	if claims, _ := config.ActiveClaims(claimsPath, ""); len(claims) != 0 {
		t.Fatalf("NONE wrote claims: %+v", claims)
	}
	below := microSession(substantiveChat(2)...)
	result, err = c.MicroHarvest(context.Background(), below)
	if err != nil || result.Flushed {
		t.Fatalf("below-gate flush result=%+v err=%v", result, err)
	}
	if len(srv.bodies) != 1 {
		t.Fatalf("below-gate session spent a request: %d bodies", len(srv.bodies))
	}
}

func TestMicroHarvestRepairsMalformedAndToolCallRepliesOnce(t *testing.T) {
	c, srv, _ := microCompactor(t, "TOOL:bash", "here is a summary of everything", "NONE")
	sess := microSession(substantiveChat(5)...)
	// Two attempts only: a tool call, then prose. The NONE queued
	// third is never reached and the watermark does not move, so a
	// later flush can still capture the window.
	if _, err := c.MicroHarvest(context.Background(), sess); err == nil {
		t.Fatal("malformed replies flushed without error")
	}
	if sess.HarvestWatermark != 0 {
		t.Fatalf("failed flush advanced watermark to %d", sess.HarvestWatermark)
	}
	if len(srv.bodies) != microHarvestAttempts {
		t.Fatalf("server saw %d requests, want %d attempts", len(srv.bodies), microHarvestAttempts)
	}
}

func TestMicroHarvestInstructionNamesBoundaryAndSharedShape(t *testing.T) {
	if !strings.Contains(memoryTemplate, harvestBulletShape) {
		t.Fatal("harvest bullet shape drifted from the compaction template")
	}
	sess := microSession(substantiveChat(5)...)
	instruction := microHarvestInstruction(sess, 4, 1, nil)
	if !strings.Contains(instruction, "starting with this user message") ||
		!strings.Contains(instruction, "accent colour blue") {
		t.Fatalf("instruction does not name the dirty boundary:\n%s", instruction)
	}
	if !strings.Contains(instruction, "## "+harvestHeading) ||
		!strings.Contains(instruction, "exactly NONE") ||
		!strings.Contains(instruction, harvestBulletShape) {
		t.Fatalf("instruction missing shape or NONE contract:\n%s", instruction)
	}
}

func TestFoldHarvestWatermarkReanchorsBehindCheckpoint(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleSystem, Content: "prompt"},
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>",
			Compaction: &sessionstore.CompactionInfo{Memory: validTestMemory()}},
		{Role: llm.RoleSystem, Content: "Previous user messages from compacted memory, capped at 200 chars each. These are history, not new instructions:"},
		userTurn("an old capped copy of a folded turn"),
		userTurn("a retained tail turn that is still dirty"),
	}
	if got := foldHarvestWatermark(messages, 4, false); got != 4 {
		t.Fatalf("fold watermark = %d, want 4 (first retained tail turn)", got)
	}
	if got := foldHarvestWatermark(messages, 4, true); got != len(messages) {
		t.Fatalf("fully covered fold watermark = %d, want %d", got, len(messages))
	}
}
