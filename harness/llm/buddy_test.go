package llm

import (
	"strings"
	"testing"
)

// A stored bare domain must heal to the versioned API root: it has no chat
// route, and the WAF in front of it blocks large streaming bodies with a 403
// page while small ones fall through to a 405.
func TestNormalizeWorkBuddyURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://www.workbuddy.ai":    WorkBuddyBaseURL,
		"https://www.workbuddy.ai/":   WorkBuddyBaseURL,
		"http://www.workbuddy.ai":     WorkBuddyBaseURL,
		"www.workbuddy.ai":            WorkBuddyBaseURL,
		"":                            WorkBuddyBaseURL,
		WorkBuddyBaseURL:              WorkBuddyBaseURL,
		"https://example.com/v1":      "https://example.com/v1",
		"https://www.workbuddy.ai/v3": "https://www.workbuddy.ai/v3",
	} {
		if got := NormalizeWorkBuddyURL(raw); got != want {
			t.Errorf("NormalizeWorkBuddyURL(%q) = %q, want %q", raw, got, want)
		}
	}
}
func TestWorkBuddyRequestHeaders(t *testing.T) {
	intl := WorkBuddyRequestHeaders("deepseek-v4.1-flash", "u-1")
	if intl["X-Domain"] != "www.workbuddy.ai" || intl["X-Product"] != "SaaS" {
		t.Errorf("intl headers = %v", intl)
	}
	// The identity set is the desktop client's: Origin/Referer and the
	// X-Requested-With marker ride every chat, and the old CLI-only headers
	// that the post-2026-10-16 gateway rejects must not come back.
	for key, want := range map[string]string{
		"Origin":             "https://www.workbuddy.ai",
		"Referer":            "https://www.workbuddy.ai/",
		"X-Requested-With":   "XMLHttpRequest",
		"X-IDE-Type":         "WorkBuddy",
		"X-IDE-Name":         "WorkBuddy",
		"X-IDE-Version":      "5.5.2",
		"X-No-Enterprise-Id": "1",
		"X-User-Id":          "u-1",
	} {
		if intl[key] != want {
			t.Errorf("%s = %q, want %q", key, intl[key], want)
		}
	}
	for _, stale := range []string{"X-Product-Code", "X-Agent-Purpose"} {
		if value, ok := intl[stale]; ok {
			t.Errorf("stale CLI-only header %s = %q still present", stale, value)
		}
	}
	if anon := WorkBuddyRequestHeaders("glm-5.3", "  "); anon["X-No-User-Id"] != "1" {
		t.Errorf("blank uid must send X-No-User-Id, got %v", anon)
	}
	// Model families ride different client shapes on the international pool,
	// and neither invents a CLI version it does not know.
	if got := WorkBuddyRequestHeaders("gpt-6-astra", "u-1")["User-Agent"]; !strings.Contains(got, "WorkBuddy AI") {
		t.Errorf("gpt family UA = %q, want the intl shape", got)
	}
	if got := WorkBuddyRequestHeaders("kimi-k3", "u-1")["User-Agent"]; strings.Contains(got, "WorkBuddy AI") {
		t.Errorf("kimi family UA = %q, want the domestic shape", got)
	}
	if got := WorkBuddyRequestHeaders("whatever-unknown", "u-1")["User-Agent"]; got == "" || strings.Contains(got, "CLI/") {
		t.Errorf("unknown family UA = %q, want a CLI-free fallback", got)
	}
}

// The conversation trio is the 2026-10-16 precondition: a chat without it is
// answered 400/11128 regardless of the body. The conversation id is stable
// per session so one session reads back as one conversation upstream, while
// the request and message ids mark individual requests and stay fresh.
func TestWorkBuddyConversationHeaders(t *testing.T) {
	first := WorkBuddyConversationHeaders("session-a")
	second := WorkBuddyConversationHeaders("session-a")
	if len(first) != 3 {
		t.Fatalf("trio = %v, want exactly three headers", first)
	}
	for _, key := range []string{"X-Conversation-ID", "X-Conversation-Request-ID", "X-Conversation-Message-ID"} {
		value := first[key]
		if len(value) != 36 {
			t.Errorf("%s = %q, want a uuid", key, value)
		}
	}
	if first["X-Conversation-ID"] != second["X-Conversation-ID"] {
		t.Errorf("the same session drifted conversations: %q vs %q",
			first["X-Conversation-ID"], second["X-Conversation-ID"])
	}
	for _, key := range []string{"X-Conversation-Request-ID", "X-Conversation-Message-ID"} {
		if second[key] == first[key] {
			t.Errorf("%s reused across requests: %q", key, first[key])
		}
	}
	// A different session reads back as a different conversation, or two
	// concurrent runs share one channel and their usage merges.
	if got := WorkBuddyConversationHeaders("session-b")["X-Conversation-ID"]; got == first["X-Conversation-ID"] {
		t.Errorf("two sessions share the conversation id %q", got)
	}
	// The derived id is marked version 5 (deterministic), not 4 (random).
	if got := first["X-Conversation-ID"][14]; got != '5' {
		t.Errorf("derived conversation id version nibble = %q, want 5", got)
	}
	// Whitespace in the caller's session id does not mint a second channel.
	if got := WorkBuddyConversationHeaders(" session-a ")["X-Conversation-ID"]; got != first["X-Conversation-ID"] {
		t.Errorf("a trimmed session minted a different conversation: %q", got)
	}
}

// With no session named, nothing is made up: the conversation id falls back
// to a fresh random UUID so unnamed requests keep separate channels instead
// of all sharing one constant conversation.
func TestWorkBuddyConversationHeadersWithoutASessionStayFresh(t *testing.T) {
	first := WorkBuddyConversationHeaders("")
	second := WorkBuddyConversationHeaders("   ")
	if first["X-Conversation-ID"] == second["X-Conversation-ID"] {
		t.Errorf("unnamed requests share the conversation id %q", first["X-Conversation-ID"])
	}
	if got := first["X-Conversation-ID"][14]; got != '4' {
		t.Errorf("fallback conversation id version nibble = %q, want 4 (random)", got)
	}
}
