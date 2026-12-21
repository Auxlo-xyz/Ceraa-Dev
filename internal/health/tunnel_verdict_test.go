package health

import "testing"

// A dead desired tunnel is degraded even with a recorded address: the
// address alone used to count as connected, so daemon health reported
// healthy while doctor warned.
func TestTunnelVerdictDeadDesiredIsDegraded(t *testing.T) {
	desired := true
	status, _ := TunnelVerdict(TunnelInput{
		Enabled: true, Desired: &desired,
		Address: "https://example.opentunnel.xyz", Service: "stopped",
		BinaryPresent: true,
	})
	if status != StatusDegraded {
		t.Fatalf("dead desired tunnel = %q, want degraded", status)
	}
	status, _ = TunnelVerdict(TunnelInput{
		Enabled: true, Desired: &desired,
		Address: "https://example.opentunnel.xyz", Service: "connected",
		BinaryPresent: true,
	})
	if status != StatusHealthy {
		t.Fatalf("connected desired tunnel = %q, want healthy", status)
	}
	sleeping := false
	status, _ = TunnelVerdict(TunnelInput{
		Enabled: true, Desired: &sleeping, Service: "stopped", BinaryPresent: true,
	})
	if status != StatusHealthy {
		t.Fatalf("sleeping tunnel = %q, want healthy", status)
	}
	// Doctor view: desired unknown, stopped service is idle sleep.
	status, _ = TunnelVerdict(TunnelInput{
		Enabled: true, Service: "stopped", BinaryPresent: true,
	})
	if status != StatusHealthy {
		t.Fatalf("doctor stopped tunnel = %q, want healthy", status)
	}
}
