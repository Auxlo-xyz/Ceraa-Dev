package compaction

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"ceraa/harness/llm"
)

// interruptedFold must see a cancel through every wrapper the fold path can
// carry, and must never mistake a real memory failure for one.
func TestInterruptedFoldClassification(t *testing.T) {
	if !interruptedFold(context.Canceled, context.Background()) {
		t.Fatal("a bare context.Canceled must read as interrupted")
	}
	wrapped := &llm.StreamError{Err: fmt.Errorf("read provider stream: %w", context.Canceled)}
	if !interruptedFold(wrapped, context.Background()) {
		t.Fatal("a canceled provider stream must read as interrupted through its wrapper")
	}
	realErr := errors.New("faze put: disk full")
	if interruptedFold(realErr, context.Background()) {
		t.Fatal("a real memory failure must not read as interrupted")
	}
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	if !interruptedFold(errors.New("something else"), ctxCanceled) {
		t.Fatal("a canceled fold context must read as interrupted even under another error shape")
	}
	if FoldInterrupted == FoldCooldown || FoldInterrupted == FoldFailed {
		t.Fatal("FoldInterrupted must be its own outcome value")
	}
}

// The 2026-12-03 box log: an idle fold armed cooldown_after_failure on "read
// provider stream: context canceled" while the session kept writing, so the
// next five minutes of compaction sat out exactly the busy stretch that
// needed them. A canceled fold must record FoldInterrupted and leave the
// cooldown unarmed, and the same compactor must fold again immediately.
func TestCanceledFoldDoesNotArmCooldown(t *testing.T) {
	srv := newMemoryServer(t, validTestMemory())
	defer srv.close()
	sess := compactionTestSession()
	live := []llm.Item{
		{Kind: "text", Role: llm.RoleUser, Text: "fix the index"},
		{Kind: "text", Role: llm.RoleAssistant, Text: "on it"},
	}
	c := inBandCompactor(srv.server, live)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok, err := c.Compact(ctx, sess)
	if err == nil {
		t.Fatal("a canceled compact must return an error")
	}
	if ok {
		t.Fatal("nothing should have folded under a canceled context")
	}
	if c.LastOutcome != FoldInterrupted {
		t.Fatalf("outcome = %q, want FoldInterrupted", c.LastOutcome)
	}
	if !c.attemptAllowed() {
		t.Fatal("an interrupted fold must not arm the cooldown")
	}
	ok, err = c.Compact(context.Background(), sess)
	if err != nil {
		t.Fatalf("the next attempt should run and fold: %v", err)
	}
	if !ok {
		t.Fatal("the next attempt should fold")
	}
}
