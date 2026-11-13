package telegram

import (
	"os"
	"testing"
	"time"
)

// isolateSelfupdateNotice points the receipt at a temp file: a test must
// neither read the live install's receipt nor leave one behind for the next
// boot.
func isolateSelfupdateNotice(t *testing.T) {
	t.Helper()
	previous := selfupdateNoticeFile
	selfupdateNoticeFile = ""
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Cleanup(func() { selfupdateNoticeFile = previous })
}

// A receipt that survives would greet again on every later boot, so the take
// must consume it exactly once, garbage included.
func TestSelfupdateNoticeRoundTrip(t *testing.T) {
	isolateSelfupdateNotice(t)
	write := func(raw string) {
		if err := os.WriteFile(selfupdateNoticePath(), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"from":"v1.1.7","to":"v1.1.8","ok":true,"chat_id":12345}`)
	sendSelfupdateNotice("", 0) // token "" would fail the send; the chat path is what matters
	if _, err := os.Stat(selfupdateNoticePath()); !os.IsNotExist(err) {
		t.Fatal("receipt survived the take; it would repeat on the next boot")
	}
	// Garbage: consumed, nothing sent, no error surfaced.
	write("not json")
	sendSelfupdateNotice("", 0)
	if _, err := os.Stat(selfupdateNoticePath()); !os.IsNotExist(err) {
		t.Fatal("garbage receipt survived the take")
	}
	// Missing file: a no-op, not an error.
	sendSelfupdateNotice("", 0)
}

func TestSelfupdateNoticeText(t *testing.T) {
	ok := selfupdateNoticeText(selfupdateNotice{From: "v1.1.7", To: "v1.1.8", OK: true})
	if want := "Ceraa updated: v1.1.7 → v1.1.8. Sessions intact."; ok != want {
		t.Errorf("ok text = %q, want %q", ok, want)
	}
	bad := selfupdateNoticeText(selfupdateNotice{From: "v1.1.7", To: "v1.1.8", OK: false})
	if want := "Ceraa update to v1.1.8 failed. Still running v1.1.7."; bad != want {
		t.Errorf("fail text = %q, want %q", bad, want)
	}
}

func TestSelfupdateNoticeDropsWithoutChat(t *testing.T) {
	isolateSelfupdateNotice(t)
	if err := os.WriteFile(selfupdateNoticePath(), []byte(`{"from":"a","to":"b","ok":true,"chat_id":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// No fallback chat either: dropped with a warning, not an error.
	sendSelfupdateNotice("", 0)
	if _, err := os.Stat(selfupdateNoticePath()); !os.IsNotExist(err) {
		t.Fatal("receipt survived a chat-less take")
	}
	_ = time.Now // keep the import if the test grows
}
