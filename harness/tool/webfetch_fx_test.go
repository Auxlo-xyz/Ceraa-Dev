package tool

import "testing"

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
