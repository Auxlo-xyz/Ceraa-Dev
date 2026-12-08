package llm

// Provider token accounting is the only token account these decisions read.
//
// UsageTrust records that provider-reported usage is taken as stated for a
// run. No local prompt count is made or compared against it: local token
// estimation was removed after it corrupted compaction sizing on a live
// session (the same request read 905,623 locally against 157,174
// provider-reported tokens).

// UsageTrust records whether provider-reported usage can be believed, and why not.
type UsageTrust struct {
	Trusted bool   `json:"trusted"`
	Note    string `json:"note,omitempty"`
	// LocalInput was the local prompt count under the old estimation
	// policy. It is no longer measured and stays zero in new records; the
	// field is retained so older session records still decode.
	LocalInput int `json:"local_input,omitempty"`
	Reported   int `json:"reported,omitempty"`
}

// ReconcileUsage records the provider-reported usage as the run's figures.
//
// No local prompt count is compared against it, because no local prompt
// count is made. The reported figure is trusted as stated.
func ReconcileUsage(usage UsageInfo) UsageTrust {
	return UsageTrust{Trusted: true, Reported: usage.InputTokens}
}

// CacheReadRatioFor returns the cache hit ratio only when the usage behind it is trustworthy.
//
// Dividing a possibly-cumulative cached count by a possibly-cumulative input
// count yields a ratio that drifts toward 1 on its own, so an untrusted figure
// does not merely add error, it manufactures a healthy-looking number. Callers
// get 0 and are expected to say so rather than print a percentage.
func (u UsageInfo) CacheReadRatioFor(trust UsageTrust) float64 {
	if !trust.Trusted {
		return 0
	}
	return u.CacheReadRatio()
}
