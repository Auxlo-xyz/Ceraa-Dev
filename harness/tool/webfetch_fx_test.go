package tool

import (
	"context"
	"net/http"
	"testing"
)

// TestFxAPIPathFor pins the URL mapping: every shape a post link arrives in
// yields the right API path, and anything that is not a post or a profile
// yields none.
func TestFxAPIPathFor(t *testing.T) {
	statuses := map[string]string{
		"https://x.com/jack/status/20":                   "/2/status/20",
		"https://twitter.com/jack/status/20":             "/2/status/20",
		"https://x.com/jack/status/20/photo/1":           "/2/status/20",
		"https://x.com/i/web/status/1792409083538754508": "/2/status/1792409083538754508",
		"https://mobile.twitter.com/a/statuses/77":       "/2/status/77",
		"https://x.com/jack/status/20?ok=1":              "/2/status/20",
	}
	for in, want := range statuses {
		if got := fxAPIPathFor(in); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
	notStatuses := []string{
		"https://example.com/x/status/1",
		"https://x.com/elonmusk",
		"https://x.com/",
	}
	for _, in := range notStatuses {
		if got := fxAPIPathFor(in); got != "" && got != "/2/profile/elonmusk" {
			t.Errorf("%s: unexpected %q", in, got)
		}
	}
	profiles := map[string]string{
		"https://x.com/elonmusk":       "/2/profile/elonmusk",
		"https://twitter.com/elonmusk": "/2/profile/elonmusk",
	}
	for in, want := range profiles {
		if got := fxAPIPathFor(in); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
	reserved := []string{"https://x.com/home", "https://x.com/i", "https://x.com/search", "https://x.com/settings"}
	for _, in := range reserved {
		if got := fxAPIPathFor(in); got != "" {
			t.Errorf("%s: reserved path leaked as %q", in, got)
		}
	}
}

// TestFxAPIPathForSearchAndTabs pins the two new mappings: a search page with
// its feed flag and a profile tab onto the timeline endpoint.
func TestFxAPIPathForSearchAndTabs(t *testing.T) {
	cases := map[string]string{
		"https://x.com/search?q=golang&f=live":          "/2/search?q=golang&feed=latest&count=100",
		"https://x.com/search?f=live&q=golang":          "/2/search?q=golang&feed=latest&count=100",
		"https://x.com/search?q=golang":                 "/2/search?q=golang&feed=top&count=100",
		"https://twitter.com/search?q=a%20b":            "/2/search?q=a+b&feed=top&count=100",
		"https://x.com/elonmusk/with_replies":           "/2/profile/elonmusk/statuses?count=100",
		"https://x.com/elonmusk/media":                  "/2/profile/elonmusk/statuses?count=100",
		"https://x.com/elonmusk/highlights":             "/2/profile/elonmusk/statuses?count=100",
		"https://x.com/search":                          "",
		"https://x.com/search?q=":                       "",
		"https://x.com/i/media":                         "",
		"https://x.com/elonmusk/status/20/with_replies": "/2/status/20",
	}
	for in, want := range cases {
		if got := fxAPIPathFor(in); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
}

// TestRedditThreadID pins the reddit shapes the Arctic Shift block covers.
func TestRedditThreadID(t *testing.T) {
	cases := map[string]string{
		"https://www.reddit.com/r/golang/comments/1abcde/some_title/":                   "1abcde",
		"https://www.reddit.com/r/golang/comments/1abcde/some_title/zyxwv/top_comment/": "1abcde",
		"https://old.reddit.com/r/golang/comments/1abcde":                               "1abcde",
		"https://reddit.com/comments/1abcde/":                                           "1abcde",
		"https://www.reddit.com/r/golang/comments/1abcde.json":                          "1abcde",
		"https://redd.it/1abcde":                                                        "1abcde",
		"https://www.reddit.com/u/someone/comments/1abcde/x/":                           "1abcde",
	}
	for in, want := range cases {
		if got := redditThreadID(in); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
	for _, in := range []string{
		"https://www.reddit.com/r/golang/",
		"https://www.reddit.com/r/golang/wiki/x",
		"https://redd.it/",
	} {
		if got := redditThreadID(in); got != "" {
			t.Errorf("%s: unexpected %q", in, got)
		}
	}
}

// TestAuxiliaryPatterns pins the HN and App Store matchers.
func TestAuxiliaryPatterns(t *testing.T) {
	if m := hnItemPattern.FindStringSubmatch("https://news.ycombinator.com/item?id=42919511"); m == nil || m[1] != "42919511" {
		t.Errorf("hn item: got %v", m)
	}
	for _, in := range []string{"https://news.ycombinator.com/item", "https://news.ycombinator.com/item?id=abc"} {
		if hnItemPattern.MatchString(in) {
			t.Errorf("hn item: unexpectedly matched %s", in)
		}
	}
	if m := appstoreAppPattern.FindStringSubmatch("https://apps.apple.com/us/app/example/id1234567890"); m == nil || m[1] != "us" || m[2] != "1234567890" {
		t.Errorf("appstore: got %v", m)
	}
	if m := appstoreAppPattern.FindStringSubmatch("https://itunes.apple.com/gb/app/thing/id99?foo=1"); m == nil || m[1] != "gb" || m[2] != "99" {
		t.Errorf("appstore itunes host: got %v", m)
	}
}

// TestFetchAuxiliaryNoMatch pins that an unrelated URL costs no network call.
func TestFetchAuxiliaryNoMatch(t *testing.T) {
	if got := fetchAuxiliary(context.Background(), &http.Client{}, "https://example.com/foo"); got != "" {
		t.Errorf("unexpected block %q", got)
	}
}
