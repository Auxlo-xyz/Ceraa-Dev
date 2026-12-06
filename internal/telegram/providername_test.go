package telegram

import (
	"testing"

	"ceraa/internal/config"
)

func TestProviderIDFromURL(t *testing.T) {
	cases := map[string]string{
		"https://api.openai.com/v1":                        "openai",
		"https://openrouter.ai/api/v1":                     "openrouter",
		"https://api.groq.com/openai/v1":                   "groq",
		"https://generativelanguage.googleapis.com/v1beta": "googleapis",
		"https://api.example.xyz":                          "example",
		"https://api.example.technology":                   "example",
		"http://127.0.0.1:8080/v1":                         "local",
		"http://localhost:11434/v1":                        "localhost",
		"https://192.168.1.20/v1":                          "host-192-168-1-20",
		"https://myserver:8080/v1":                         "myserver",
		"not a url":                                        "custom",
	}
	for in, want := range cases {
		if got := providerIDFromURL(in); got != want {
			t.Errorf("providerIDFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUniqueProviderID(t *testing.T) {
	profiles := map[string]config.ProviderProfile{}
	if got := uniqueProviderID("openai", "https://api.openai.com/v1", profiles); got != "openai" {
		t.Fatalf("first add = %q", got)
	}
	profiles["openai"] = config.ProviderProfile{URL: "https://api.openai.com/v1"}
	// Same endpoint: reuse, a re-add updates the existing profile.
	if got := uniqueProviderID("openai", "https://api.openai.com/v2", profiles); got != "openai" {
		t.Fatalf("re-add same host = %q", got)
	}
	// Different endpoint under the same name: keep both.
	if got := uniqueProviderID("openai", "https://my-proxy.example.com/v1", profiles); got != "openai-2" {
		t.Fatalf("second add = %q", got)
	}
	profiles["openai-2"] = config.ProviderProfile{URL: "https://my-proxy.example.com/v1"}
	if got := uniqueProviderID("openai", "https://another.example.com/v1", profiles); got != "openai-3" {
		t.Fatalf("third add = %q", got)
	}
}
