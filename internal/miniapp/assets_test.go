package miniapp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
	gz, err := fs.ReadFile(embeddedGz, "assets/mascot.svg.gz")
	if err != nil {
		t.Fatalf("read embedded assets/mascot.svg.gz: %v", err)
	}
	want, err := os.ReadFile("assets/mascot.svg")
	if err != nil {
		t.Fatalf("read assets/mascot.svg: %v", err)
	}
	if got := gzembed.Decompress(gz); !bytes.Equal(got, want) {
		t.Errorf("assets/mascot.svg.gz is stale: run scripts/miniapp-assets.sh")
	}

	// index.html is not served as written: the script inlines React and
	// compiles the JSX, so the served copy cannot equal the source. It names
	// the source's hash instead, and that is what has to match.
	gz, err = fs.ReadFile(embeddedGz, "assets/index.html.gz")
	if err != nil {
		t.Fatalf("read embedded assets/index.html.gz: %v", err)
	}
	served := gzembed.Decompress(gz)
	src, err := os.ReadFile("assets/index.html")
	if err != nil {
		t.Fatalf("read assets/index.html: %v", err)
	}
	sum := sha256.Sum256(src)
	if !bytes.Contains(served, []byte("sha256="+hex.EncodeToString(sum[:]))) {
		t.Errorf("assets/index.html.gz is stale: run scripts/miniapp-assets.sh")
	}
	if bytes.Contains(served, []byte("unpkg.com")) || bytes.Contains(served, []byte("text/babel")) {
		t.Errorf("the served dashboard still depends on the CDN or in-browser Babel")
	}
}

// When full-screen does not engage, Telegram paints its own header bar in
// the client theme color, black in dark mode, above the blue page. The init
// script must paint the chrome to match the gradient ends and retry a
// launch-time full-screen failure three times with backoff, except on
// clients that report full-screen as unsupported.
func TestServedPagePaintsTelegramChrome(t *testing.T) {
	gz, err := fs.ReadFile(embeddedGz, "assets/index.html.gz")
	if err != nil {
		t.Fatalf("read embedded assets/index.html.gz: %v", err)
	}
	served := string(gzembed.Decompress(gz))
	for _, want := range []string{
		"setHeaderColor('#0062FF')",
		"setBackgroundColor('#0062FF')",
		"setBottomBarColor('#000000')",
		"fullscreenFailed",
		"fullscreenRetries >= 3",
		"e.error === 'UNSUPPORTED'",
		"600 * Math.pow(2, fullscreenRetries - 1)",
		"web_app_set_header_color",
		"ALREADY_FULLSCREEN",
	} {
		if !strings.Contains(served, want) {
			t.Errorf("served page missing %q", want)
		}
	}
}
