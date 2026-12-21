package config

import "testing"

// A forgotten claim re-added without the caller-side ClaimRetired check
// stays forgotten: the guard lives in AddClaim now.
func TestAddClaimDoesNotResurrectForgotten(t *testing.T) {
	path := claimPath(t)
	c, _, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Alex takes tea without sugar.", Source: "remember"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ForgetClaim(path, c.ID); err != nil {
		t.Fatal(err)
	}
	again, isNew, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Alex takes tea without sugar."})
	if err != nil {
		t.Fatal(err)
	}
	if isNew || again.Status == ClaimActive {
		t.Fatalf("forgotten claim resurrected: new=%v status=%q", isNew, again.Status)
	}
	active, err := ActiveClaims(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatalf("active claims after resurrection attempt: %+v", active)
	}
}
