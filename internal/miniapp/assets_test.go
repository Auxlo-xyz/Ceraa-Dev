package miniapp

import (
	"bytes"
	"io/fs"
	"os"
	"testing"

	"ceraa/internal/gzembed"
)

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
