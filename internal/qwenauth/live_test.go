//go:build live

// A live smoke test for the Qwen device flow: mints a real device code
// against chat.qwen.ai. Run with -tags live; it starts a login nobody
// approves, so the code simply expires.
package qwenauth

import (
	"context"
	"testing"
	"time"
)

func TestLiveStartMintsADeviceCode(t *testing.T) {
	mgr := NewManager()
	start := time.Now()
	flow, err := mgr.Start()
	if err != nil {
		t.Fatalf("Start after %s: %v", time.Since(start), err)
	}
	snap := flow.Snapshot()
	t.Logf("device flow started in %s: user_code=%s url=%s", time.Since(start), snap.UserCode, snap.AuthURL)
	// One poll cycle to prove the token endpoint answers too (pending here).
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pollErr := mgr.Poll(ctx, flow)
	t.Logf("poll returned: %v (status=%s)", pollErr, flow.Snapshot().Status)
}
