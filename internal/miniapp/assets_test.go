package miniapp

import (
	"bytes"
	"io/fs"
	"os"
	"strings"
	"testing"

	"ceraa/internal/gzembed"
)

// The dashboard must be recoverable from the binary alone: a run that never
// staged the page used to 404 behind a healthy tunnel. Pin the floor.
func TestEmbeddedAssetsCarryTheDashboard(t *testing.T) {
	html, contentType, ok := embeddedAsset("index.html")
	if !ok {
		t.Fatal("index.html not embedded")
	}
	if !strings.Contains(contentType, "text/html") {
		t.Errorf("index.html content type = %q", contentType)
	}
	if len(html) < 1000 || !strings.Contains(string(html), "<html") {
		t.Errorf("index.html payload looks wrong (%d bytes)", len(html))
	}
	svg, contentType, ok := embeddedAsset("mascot.svg")
	if !ok {
		t.Fatal("mascot.svg not embedded")
	}
	if contentType != "image/svg+xml" || !strings.Contains(string(svg), "<svg") {
		t.Errorf("mascot.svg = (%d bytes, %q)", len(svg), contentType)
	}
}

func TestEmbeddedAssetRejectsStrangers(t *testing.T) {
	for _, name := range []string{"../AGENTS.md", "assets/../../main.go", "secrets.json"} {
		if _, _, ok := embeddedAsset(name); ok {
			t.Errorf("%q served from the embed", name)
		}
	}
}

// The binary embeds the .gz copies, so editing a source asset without
// regenerating its gzip is silently invisible in the served page: the rebuild
// succeeds and the old page keeps shipping. This turns that silence into a
// failing test; scripts/miniapp-assets.sh regenerates the pair.
func TestEmbeddedAssetsMatchTheirSources(t *testing.T) {
	for _, name := range []string{"index.html", "mascot.svg"} {
		gz, err := fs.ReadFile(embeddedGz, "assets/"+name+".gz")
		if err != nil {
			t.Fatalf("read embedded assets/%s.gz: %v", name, err)
		}
		want, err := os.ReadFile("assets/" + name)
		if err != nil {
			t.Fatalf("read assets/%s: %v", name, err)
		}
		if got := gzembed.Decompress(gz); !bytes.Equal(got, want) {
			t.Errorf("assets/%s.gz is stale: run scripts/miniapp-assets.sh", name)
		}
	}
}
