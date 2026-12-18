package miniapp

import (
	"testing"
	"time"
)

func TestTunnelIdleTimeoutConfig(t *testing.T) {
	t.Setenv("CERAA_MINIAPP_TUNNEL_IDLE_MINUTES", "")
	if got := TunnelIdleTimeout(); got != 20*time.Minute {
		t.Errorf("default = %s, want 20m", got)
	}
	t.Setenv("CERAA_MINIAPP_TUNNEL_IDLE_MINUTES", "0")
	if got := TunnelIdleTimeout(); got != 0 {
		t.Errorf("zero = %s, want always on", got)
	}
	t.Setenv("CERAA_MINIAPP_TUNNEL_IDLE_MINUTES", "junk")
	if got := TunnelIdleTimeout(); got != 20*time.Minute {
		t.Errorf("junk = %s, want default", got)
	}
}

// Prewarm wakes a sleeping tunnel in the background, idle shutdown sleeps it
// after the keep-warm window, activity resets the window, and EnsureTunnel
// (the watchdog path) never resurrects a sleeping tunnel.
func TestOnDemandTunnelPrewarmIdleAndWatchdogRespect(t *testing.T) {
	isolateTunnel(t)
	client := fakeOpentunnel(t)
	previous := resolveTunnelClient
	resolveTunnelClient = func() (string, string) { return client, "" }
	t.Cleanup(func() { resolveTunnelClient = previous })
	t.Setenv("CERAA_MINIAPP_TUNNEL_IDLE_MINUTES", "20")

	srv, _, _ := newFixture(t, testUser)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	// Sleeping: watchdog path does nothing.
	if origin, err := srv.EnsureTunnel(); origin != "" || err != nil {
		t.Fatalf("EnsureTunnel while sleeping = (%q, %v), want empty", origin, err)
	}
	if srv.TunnelAddress() != "" {
		t.Fatal("tunnel up before any interaction")
	}

	// Prewarm wakes it.
	srv.PrewarmTunnel()
	deadline := time.Now().Add(10 * time.Second)
	for srv.TunnelAddress() == "" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if srv.TunnelAddress() != fakeOrigin {
		t.Fatalf("prewarm origin = %q, want %q", srv.TunnelAddress(), fakeOrigin)
	}
	if !srv.TunnelDesired() {
		t.Fatal("prewarmed tunnel not desired")
	}

	// Activity resets the window: 19 minutes after a fresh note, still up.
	srv.NoteTunnelActivity()
	if srv.IdleShutdownTunnel(time.Now().Add(19 * time.Minute)) {
		t.Fatal("idle shutdown inside the keep-warm window")
	}
	// Past the window it sleeps, and the watchdog leaves it asleep.
	if !srv.IdleShutdownTunnel(time.Now().Add(21 * time.Minute)) {
		t.Fatal("idle shutdown did not sleep the tunnel")
	}
	if srv.TunnelAddress() != "" || srv.TunnelDesired() {
		t.Fatal("tunnel still up or desired after idle shutdown")
	}
	if origin, err := srv.EnsureTunnel(); origin != "" || err != nil {
		t.Fatalf("watchdog resurrected sleeping tunnel: (%q, %v)", origin, err)
	}
}

// Tunnel off means prewarm does nothing at all.
func TestPrewarmRespectsTunnelOff(t *testing.T) {
	t.Setenv("CERAA_MINIAPP_TUNNEL", "0")
	srv, _, _ := newFixture(t, testUser)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()
	srv.PrewarmTunnel()
	if srv.TunnelDesired() || srv.TunnelAddress() != "" {
		t.Fatal("prewarm woke a disabled tunnel")
	}
}
