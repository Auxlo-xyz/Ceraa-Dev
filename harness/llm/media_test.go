package llm

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/paths"
)

// imageBounds decodes far enough to read an image's dimensions.
func imageBounds(raw []byte) image.Rectangle {
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return image.Rectangle{}
	}
	return decoded.Bounds()
}

func writePNG(t *testing.T, dir, name string, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestMediaIsDownscaledBeforeSending is the caching and cost guarantee: a large
// screenshot is re-encoded small, so a turn does not carry megabytes of base64
// and the cached prefix does not grow.
func TestMediaIsDownscaledBeforeSending(t *testing.T) {
	dir := t.TempDir()
	big := writePNG(t, dir, "big.png", 3000, 2000)
	attachment, err := LoadMediaAttachment(big)
	if err != nil {
		t.Fatal(err)
	}
	if !attachment.Resized {
		t.Fatal("a 3000x2000 png should have been downscaled")
	}
	if attachment.MimeType != "image/jpeg" {
		t.Fatalf("mime = %q, want image/jpeg", attachment.MimeType)
	}
	// The pixel count is what providers price, so that is the invariant, not the
	// byte count: a noisy source can encode a few KB larger once downscaled.
	if !fitsWithin(imageBounds(attachment.Data), MaxMediaEdge) {
		t.Fatalf("downscaled image still exceeds the edge cap")
	}
	if !strings.Contains(attachment.Describe(), "downscaled") {
		t.Fatalf("describe should say it was prepared: %q", attachment.Describe())
	}
	if strings.Contains(attachment.Describe(), big) {
		t.Fatal("describe should not need the full path")
	}
}

// TestSmallImageIsLeftAlone pins that a small PNG is not needlessly re-encoded,
// so text stays lossless where that is cheap.
func TestSmallImageIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	small := writePNG(t, dir, "small.png", 200, 120)
	attachment, err := LoadMediaAttachment(small)
	if err != nil {
		t.Fatal(err)
	}
	if attachment.Resized {
		t.Fatal("a 200x120 png is already small enough")
	}
	if attachment.MimeType != "image/png" {
		t.Fatalf("mime = %q, want the original", attachment.MimeType)
	}
}

// TestUnknownExtensionIsRefused pins that a type is never guessed at, because a
// wrong declared type is rejected by the provider.
func TestUnknownExtensionIsRefused(t *testing.T) {
	dir := t.TempDir()
	odd := filepath.Join(dir, "notes.xyz")
	if err := os.WriteFile(odd, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMediaAttachment(odd); err == nil {
		t.Fatal("an unknown extension should be refused")
	}
	if _, _, ok := MimeTypeForFile("a.mp4"); !ok {
		t.Fatal("video should be recognised")
	}
}

// TestOversizedMediaIsRefused pins that a file too big to inline is a clear
// error rather than a request the provider will reject.
func TestOversizedMediaIsRefused(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(video, make([]byte, MaxMediaBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMediaAttachment(video); err == nil {
		t.Fatal("an oversized file should be refused")
	}
}

// TestMediaRefusalIsRemembered pins the behaviour the user asked for: a model
// that cannot see is not asked again, and the reason is kept.
func TestMediaRefusalIsRemembered(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	resetMediaSupportForTest()

	model := "some-text-only-model"
	if supported, _ := ModelSupportsMedia(model); !supported {
		t.Fatal("an unlisted model should be attempted once")
	}
	RecordMediaRefusal(model, "does not support image input")
	supported, reason := ModelSupportsMedia(model)
	if supported {
		t.Fatal("the refusal must be remembered")
	}
	if reason == "" {
		t.Fatal("the reason should be kept")
	}
	// It must survive a reload, which is the point of persisting it.
	resetMediaSupportForTest()
	if supported, _ := ModelSupportsMedia(model); supported {
		t.Fatal("a refusal must survive a restart")
	}
	if ForgetMediaRefusals() == 0 {
		t.Fatal("there was something to forget")
	}
	if supported, _ := ModelSupportsMedia(model); !supported {
		t.Fatal("after forgetting, the model should be tried again")
	}
}

// TestOnlyMediaRefusalsAreRemembered pins that a timeout does not permanently
// cost a model its vision.
func TestOnlyMediaRefusalsAreRemembered(t *testing.T) {
	if IsMediaRefusal("context deadline exceeded") {
		t.Fatal("a timeout is not a media refusal")
	}
	if IsMediaRefusal("429 too many requests") {
		t.Fatal("rate limiting is not a media refusal")
	}
	if !IsMediaRefusal("Invalid MIME type: image/webp is not supported") {
		t.Fatal("a mime rejection is a media refusal")
	}
	if !IsMediaRefusal("This model does not support image input") {
		t.Fatal("an explicit statement is a media refusal")
	}
}

// TestMediaSupportIsKeyedByHost pins that a refusal is remembered per provider,
// since the same model name behind two endpoints can accept different things.
func TestMediaSupportIsKeyedByHost(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	resetMediaSupportForTest()
	SetMediaSupportHostResolver(func(model string) string {
		if model == "shared-name" {
			return "generativelanguage.googleapis.com"
		}
		return "other.example.com"
	})
	RecordMediaRefusal("shared-name", "does not support image input")
	if supported, _ := ModelSupportsMedia("shared-name"); supported {
		t.Fatal("the refusal should apply to the host that refused")
	}
	// A different host for the same name is a different deployment.
	if supported, _ := ModelSupportsMedia("unrelated-name"); !supported {
		t.Fatal("an unrelated model should be unaffected")
	}
}

func TestDataDirIsUnderCeraaHome(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	if !strings.HasPrefix(mediaSupportFile(), paths.DataDir()) {
		t.Fatalf("media support file %q should live under %q", mediaSupportFile(), paths.DataDir())
	}
}

// Freezing turns a live path into an immutable cache copy: the bytes are what
// every later request sends, the name is content-addressed so identical
// images share one file, and a gone or unreadable source is refused here so
// the caller can record the missing marker.
func TestFreezeImagePinsAResizedCopy(t *testing.T) {
	source := writePNG(t, t.TempDir(), "shot.png", 40, 40)
	cache := t.TempDir()
	frozen, err := FreezeImage(source, cache)
	if err != nil {
		t.Fatalf("FreezeImage: %v", err)
	}
	if filepath.Dir(frozen) != cache {
		t.Fatalf("frozen path %q is not under the media cache", frozen)
	}
	if _, err := os.Stat(frozen); err != nil {
		t.Fatalf("the frozen copy is not on disk: %v", err)
	}
	again, err := FreezeImage(source, cache)
	if err != nil {
		t.Fatal(err)
	}
	if again != frozen {
		t.Errorf("the same bytes landed at %q and %q; the cache is not content-addressed", again, frozen)
	}
	other := writePNG(t, t.TempDir(), "other.png", 90, 90)
	if got, _ := FreezeImage(other, cache); got == frozen {
		t.Error("different images shared one cache file")
	}
}

func TestFreezeImageRefusesAMissingFile(t *testing.T) {
	if _, err := FreezeImage(filepath.Join(t.TempDir(), "gone.png"), t.TempDir()); err == nil {
		t.Error("freezing a file that does not exist succeeded")
	}
}

func TestMissingImageMarkerRoundTrips(t *testing.T) {
	marker := MissingImagePrefix + "shot.png"
	if !IsMissingImage(marker) {
		t.Error("the marker was not recognized")
	}
	if IsMissingImage("/tmp/shot.png") {
		t.Error("a plain path read as missing")
	}
	if got := MissingImageNote(marker); got != "[image no longer available: shot.png]" {
		t.Errorf("note = %q", got)
	}
	if got := MissingImageNote(MissingImagePrefix); got != "[image no longer available: unnamed image]" {
		t.Errorf("a bare marker note = %q", got)
	}
}

// A missing marker renders as a text note in every transport, so the history
// keeps saying what was attached instead of the image block dropping out.
func TestImageLoadersRenderTheMissingMarker(t *testing.T) {
	marker := MissingImagePrefix + "shot.png"
	blocks := anthropicImageBlocks(nil, []string{marker})
	if len(blocks) != 1 || blocks[0]["type"] != "text" {
		t.Fatalf("anthropic loader = %v, want one text block", blocks)
	}
	if blocks[0]["text"] != MissingImageNote(marker) {
		t.Errorf("anthropic note = %v", blocks[0]["text"])
	}
	parts := chatImageParts(nil, []string{marker})
	if len(parts) != 1 {
		t.Fatalf("chat loader = %v, want one part", parts)
	}
	part, ok := parts[0].(map[string]any)
	if !ok || part["type"] != "text" {
		t.Fatalf("chat loader part = %v, want a text part", parts[0])
	}
	gemini := geminiInlineImageParts(nil, []string{marker})
	if len(gemini) != 1 || gemini[0].Text == "" || gemini[0].InlineData != nil {
		t.Fatalf("gemini loader = %+v, want one text part", gemini)
	}
}

// A frozen path is prepared once and then served from cache; a replaced
// file (size or mtime moved) and a plain mutable path are never served
// from it.
func TestFrozenMediaIsCachedByPath(t *testing.T) {
	source := writePNG(t, t.TempDir(), "shot.png", 40, 40)
	frozen, err := FreezeImage(source, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, err := LoadMediaAttachment(frozen)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadMediaAttachment(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("frozen media was prepared again instead of served from cache")
	}
	plain1, err := LoadMediaAttachment(source)
	if err != nil {
		t.Fatal(err)
	}
	plain2, err := LoadMediaAttachment(source)
	if err != nil {
		t.Fatal(err)
	}
	if plain1 == plain2 {
		t.Fatal("a mutable path was served from the frozen-media cache")
	}
	// Replace the frozen file: the stale entry must not be served.
	replacement := writePNG(t, t.TempDir(), "new.png", 90, 90)
	raw, err := os.ReadFile(replacement)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frozen, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	third, err := LoadMediaAttachment(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if third == first || len(third.Data) != len(raw) {
		t.Fatal("a replaced frozen file was served stale from cache")
	}
}
