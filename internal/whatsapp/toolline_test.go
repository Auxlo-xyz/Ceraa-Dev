//go:build !nowhatsapp

package whatsapp

import "testing"

func TestOcellusToolLineRendersTheInvocation(t *testing.T) {
	args := map[string]any{"args": `{"command":"ocellus open https://example.com"}`}
	if got, want := toolLine("bash", args), "*ocellus open* https://example.com"; got != want {
		t.Fatalf("ocellus line = %q, want %q", got, want)
	}
	plain := map[string]any{"args": `{"command":"ls -la"}`}
	if got, want := toolLine("bash", plain), "*bash* `ls -la`"; got != want {
		t.Fatalf("plain line = %q, want %q", got, want)
	}
	bare := map[string]any{"args": `{"command":"ocellus close"}`}
	if got, want := toolLine("bash", bare), "*ocellus close*"; got != want {
		t.Fatalf("bare line = %q, want %q", got, want)
	}
}
