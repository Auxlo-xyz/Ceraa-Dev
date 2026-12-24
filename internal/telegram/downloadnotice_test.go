package telegram

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestIsImageUpload(t *testing.T) {
	cases := []struct {
		kind, mime, name string
		want             bool
	}{
		{"photo", "", "", true},
		{"document", "image/png", "shot", true},
		{"document", "IMAGE/JPEG", "shot", true},
		{"document", "", "shot.JPG", true},
		{"document", "application/octet-stream", "pic.webp", true},
		{"document", "application/pdf", "report.pdf", false},
		{"document", "", "notes.txt", false},
		{"voice", "audio/ogg", "", false},
		{"video", "video/mp4", "clip.mp4", false},
	}
	for _, tc := range cases {
		if got := isImageUpload(tc.kind, tc.mime, tc.name); got != tc.want {
			t.Errorf("isImageUpload(%q, %q, %q) = %v, want %v", tc.kind, tc.mime, tc.name, got, tc.want)
		}
	}
}

type noticeCall struct {
	method string
	text   string
}

func recordNoticeCalls(t *testing.T) (*[]noticeCall, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	calls := &[]noticeCall{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		text, _ := body["text"].(string)
		mu.Lock()
		*calls = append(*calls, noticeCall{method: r.URL.Path, text: text})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":7}}`))
	}))
	t.Cleanup(server.Close)
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	t.Cleanup(func() { telegramAPIBase = oldBase })
	return calls, &mu
}

// An image download shows no confirmation at all: no Downloading line,
// no "Got it" line. The run reply is the feedback.
func TestImageDownloadNoticeIsSilentOnSuccess(t *testing.T) {
	calls, mu := recordNoticeCalls(t)
	noticeID := downloadNoticeStartFor("token", 42, -1, true)
	if noticeID != 0 {
		t.Fatalf("quiet notice id = %d, want 0", noticeID)
	}
	downloadNoticeDoneFor("token", 42, noticeID, true, true)
	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 0 {
		t.Fatalf("image success made API calls: %#v", *calls)
	}
}

// A quiet success that somehow already posted a notice deletes it
// instead of editing it into a confirmation.
func TestImageDownloadNoticeDeletesStrayNotice(t *testing.T) {
	calls, mu := recordNoticeCalls(t)
	downloadNoticeDoneFor("token", 42, 7, true, true)
	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 || !strings.HasSuffix((*calls)[0].method, "/deleteMessage") {
		t.Fatalf("calls = %#v, want one deleteMessage", *calls)
	}
}

// Silence is for success only: a failed image download still tells the
// sender, as a fresh line since no notice was posted.
func TestImageDownloadNoticeStillReportsFailure(t *testing.T) {
	calls, mu := recordNoticeCalls(t)
	noticeID := downloadNoticeStartFor("token", 42, -1, true)
	downloadNoticeDoneFor("token", 42, noticeID, false, true)
	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 || !strings.HasSuffix((*calls)[0].method, "/sendMessage") {
		t.Fatalf("calls = %#v, want one sendMessage", *calls)
	}
	if !strings.Contains((*calls)[0].text, "did not come through") {
		t.Fatalf("failure text = %q", (*calls)[0].text)
	}
}

// Non-image files keep the unified notice and its confirmation.
func TestFileDownloadNoticeKeepsConfirmation(t *testing.T) {
	calls, mu := recordNoticeCalls(t)
	noticeID := downloadNoticeStartFor("token", 42, -1, false)
	if noticeID != 7 {
		t.Fatalf("notice id = %d, want 7", noticeID)
	}
	downloadNoticeDoneFor("token", 42, noticeID, true, false)
	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 2 {
		t.Fatalf("calls = %#v, want send then edit", *calls)
	}
	if !strings.Contains((*calls)[0].text, "Downloading") {
		t.Fatalf("start text = %q", (*calls)[0].text)
	}
	if !strings.HasSuffix((*calls)[1].method, "/editMessageText") ||
		!strings.Contains((*calls)[1].text, "Got it. Send a message when you are ready.") {
		t.Fatalf("done call = %#v", (*calls)[1])
	}
}
