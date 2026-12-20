package telegram

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ceraa/internal/memrie"
)

// Capture stamps scope from the chat, never the sender: the
// owner's file in a group is group memory, a member's file is
// group memory too, and only the private chat is owner scope.
func TestCaptureIncomingMediaScopesByChat(t *testing.T) {
	var got []memrie.MediaCapture
	previous := mediaCaptureFn
	mediaCaptureFn = func(bin string, capture memrie.MediaCapture) bool {
		got = append(got, capture)
		return true
	}
	t.Cleanup(func() { mediaCaptureFn = previous })
	t.Setenv("CERAA_MEMRIE_BIN", "/bin/memrie")

	captureIncomingMedia(incomingMedia{
		chatID: 4242, userID: 4242, kind: "photo",
		path: "/files/a.jpg", fileID: "A", caption: "private",
	})
	captureIncomingMedia(incomingMedia{
		chatID: -1001, userID: 4242, kind: "document",
		path: "/files/b.pdf", fileID: "B", filename: "b.pdf",
	})
	captureIncomingMedia(incomingMedia{
		chatID: -1001, userID: 777, threadID: 5, kind: "voice",
		path: "/files/c.ogg", fileID: "C", durationMs: 3000,
	})
	if len(got) != 3 {
		t.Fatalf("captures = %d, want 3", len(got))
	}
	if got[0].Scope != "owner" || got[0].AuthorID != "4242" || got[0].Source != "telegram" {
		t.Errorf("private capture = %+v", got[0])
	}
	if got[1].Scope != "telegram-group:-1001" || got[1].AuthorID != "4242" {
		t.Errorf("owner in group capture = %+v, want group scope", got[1])
	}
	if got[2].Scope != "telegram-group:-1001" || got[2].AuthorID != "777" || got[2].DurationMs != 3000 {
		t.Errorf("member capture = %+v, want group scope with member author", got[2])
	}
	// No path and no file id is nothing to remember.
	captureIncomingMedia(incomingMedia{chatID: 4242, userID: 4242, kind: "photo"})
	if len(got) != 3 {
		t.Errorf("empty capture recorded: %+v", got)
	}
}

// Album photos capture one claim each under one album id, with
// the shared caption, when the album flushes.
func TestAlbumFlushCapturesEachPhoto(t *testing.T) {
	var got []memrie.MediaCapture
	previous := mediaCaptureFn
	mediaCaptureFn = func(bin string, capture memrie.MediaCapture) bool {
		got = append(got, capture)
		return true
	}
	t.Cleanup(func() { mediaCaptureFn = previous })
	t.Setenv("CERAA_MEMRIE_BIN", "/bin/memrie")
	t.Setenv("CERAA_FILES_DIR", t.TempDir())

	body := "fake jpeg"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "getFile") {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/file_1.jpg","file_size":9}}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	stubTelegramBases(t, server.URL)

	ab := &photoAlbum{
		chatID: 4242, key: uploadKey{chatID: 4242, userID: 4242},
		groupID: "album-9", caption: "trip photos",
		fileIDs: []string{"P1", "P2"},
		dims:    [][2]int64{{800, 600}, {1024, 768}},
		submit:  func(string, bool) {},
	}
	flushAlbum("tok", ab)
	if len(got) != 2 {
		t.Fatalf("album captures = %d, want 2: %+v", len(got), got)
	}
	for i, capture := range got {
		if capture.AlbumID != "album-9" || capture.Caption != "trip photos" ||
			capture.MediaKind != "photo" || capture.Scope != "owner" {
			t.Errorf("album capture %d = %+v", i, capture)
		}
	}
	if got[0].FileID != "P1" || got[1].FileID != "P2" ||
		got[0].Width != 800 || got[1].Height != 768 {
		t.Errorf("album capture ids/dims = %+v", got)
	}
}
