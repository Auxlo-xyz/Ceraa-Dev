package coordinator

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func writeTestImagePNG(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A session written before freezing existed stores raw paths to files that
// later turn over: /tmp is wiped, a read target is overwritten. The migration
// pass runs while the request is being assembled, copies each still-readable
// path into the media cache, records the missing marker for the ones that
// are not, and then leaves both alone on every later pass.
func TestFreezeSessionImagesMigratesLegacyPaths(t *testing.T) {
	live := writeTestImagePNG(t)
	gone := filepath.Join(t.TempDir(), "gone.png")

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "img1"}
	sess.Messages = []sessionstore.Message{
		{Role: llm.RoleTool, ToolCallID: "c1", ToolImages: []string{live, gone}},
	}
	sess.Operations = []sessionstore.Operation{
		{ID: "op1", Images: []string{live}},
	}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}

	r := &Runner{store: store}
	r.freezeSessionImages(sess)

	reloaded, err := store.Load("img1")
	if err != nil {
		t.Fatal(err)
	}
	mediaDir := filepath.Join(store.Dir(), "media")
	frozen := reloaded.Operations[0].Images[0]
	if filepath.Dir(frozen) != mediaDir {
		t.Errorf("operation image stored raw: %q", frozen)
	}
	if _, err := os.Stat(frozen); err != nil {
		t.Errorf("the frozen copy is not on disk: %v", err)
	}
	toolImages := reloaded.Messages[0].ToolImages
	if toolImages[0] != frozen {
		t.Errorf("the message image %q did not freeze to the same cache file", toolImages[0])
	}
	if !llm.IsMissingImage(toolImages[1]) || !strings.HasSuffix(toolImages[1], "gone.png") {
		t.Errorf("a vanished image stored %q, want the missing marker", toolImages[1])
	}

	// Idempotent: frozen paths and markers stay put on a second pass.
	r.freezeSessionImages(reloaded)
	again, err := store.Load("img1")
	if err != nil {
		t.Fatal(err)
	}
	if again.Operations[0].Images[0] != frozen || again.Messages[0].ToolImages[1] != toolImages[1] {
		t.Error("a second pass rewrote already-frozen paths")
	}
}
