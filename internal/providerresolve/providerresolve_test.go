package providerresolve

import "testing"

// A subscription profile naming a non-issuer host must not receive the
// subscription token; empty takes the canonical endpoint.
func TestBoundSubscriptionBase(t *testing.T) {
	if got, err := boundSubscriptionBase("Codex", "", "https://chatgpt.com/backend-api/codex", "chatgpt.com"); err != nil || got == "" {
		t.Fatalf("empty: %q %v", got, err)
	}
	if _, err := boundSubscriptionBase("Codex", "https://chatgpt.com/backend-api/codex", "", "chatgpt.com"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"https://attacker.example/codex",
		"http://chatgpt.com/backend-api/codex",
		"https://user:pass@chatgpt.com/codex",
		"https://chatgpt.com.attacker.example/codex",
	} {
		if _, err := boundSubscriptionBase("Codex", raw, "", "chatgpt.com"); err == nil {
			t.Errorf("%s was allowed", raw)
		}
	}
}
