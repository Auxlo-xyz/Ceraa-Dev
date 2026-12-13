package tool

import "testing"

func TestYouTubeVideoPattern(t *testing.T) {
	cases := map[string]string{
		"https://www.youtube.com/watch?v=4vlpRAKqEZk":     "4vlpRAKqEZk",
		"https://youtube.com/watch?list=PLx&v=abc123XYZ_-": "abc123XYZ_-",
		"https://youtu.be/4vlpRAKqEZk?si=x":                "4vlpRAKqEZk",
		"https://www.youtube.com/shorts/abcDEF12345":       "abcDEF12345",
		"https://m.youtube.com/watch?v=zzz999":             "zzz999",
	}
	for url, want := range cases {
		m := youtubeVideoPattern.FindStringSubmatch(url)
		if m == nil || m[1] != want {
			t.Errorf("%s: got %v, want %s", url, m, want)
		}
	}
	if youtubeVideoPattern.MatchString("https://example.com/watch?v=x") {
		t.Error("non-YouTube URL matched")
	}
}
