package sessionstore

import (
	"strings"
	"testing"
)

func TestRedactForPersistenceScrubsRawArgsSummariesOutputs(t *testing.T) {
	const secret = "sk-ant-1234567890abcdefghij"
	sess := &Session{
		ID:    "s",
		Title: "key " + secret,
		Messages: []Message{{
			Content:   "use " + secret,
			ToolCalls: []ToolCallRef{{ID: "1", Name: "bash", Args: `{"command":"curl -H 'Authorization: Bearer abcdefghijklmnop'","summary":"send ` + secret + `","secret":"mykeyname"}`}},
		}},
		Operations: []Operation{{
			Tool:     "bash",
			Args:     map[string]any{"command": "export TOKEN=" + secret, "summary": secret},
			SpecArgs: map[string]any{"command": "curl x?token=" + secret, "content": secret},
			Output:   "printed " + secret,
			Error:    "failed " + secret,
		}},
		Attempts: []Attempt{{ID: "a", Kind: "k", Outcome: OutcomeFailed, Summary: "tried " + secret}},
	}
	redactForPersistence(sess)
	blob := sess.Title + sess.Messages[0].Content + sess.Messages[0].ToolCalls[0].Args +
		sess.Operations[0].Output + sess.Operations[0].Error + sess.Attempts[0].Summary
	for _, m := range []map[string]any{sess.Operations[0].Args, sess.Operations[0].SpecArgs} {
		for _, v := range m {
			if s, ok := v.(string); ok {
				blob += s
			}
		}
	}
	if strings.Contains(blob, secret) || strings.Contains(blob, "abcdefghijklmnop") {
		t.Fatalf("secret survived persistence redaction: %s", blob)
	}
	if !strings.Contains(sess.Messages[0].ToolCalls[0].Args, "mykeyname") {
		t.Fatalf("secret reference name was masked: %s", sess.Messages[0].ToolCalls[0].Args)
	}
}
